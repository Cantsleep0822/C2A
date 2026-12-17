package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/internal/service"
	"claude2api/internal/utils"
	"github.com/gin-gonic/gin"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

var runNative = func(ctx context.Context, r service.NativeRequest, emit func(service.NativeEvent)) (service.NativeTurn, error) {
	return service.DefaultNativeManager().Run(ctx, r, emit)
}

var pauseRejectedNativeResults = func(r service.NativeRequest, cause *service.NativeError) (service.NativeTurn, *service.NativeError) {
	return service.DefaultNativeManager().PauseRejectedResults(r, cause)
}

func nativeHTTPStatus(ne *service.NativeError) int {
	// Official SDKs retry 409 automatically, and gateways can drop the
	// advisory retry header. An irrecoverable continuation is unprocessable.
	if ne.Status == http.StatusConflict && (ne.Code == "native_session_failed" || ne.Code == "native_session_lost" || ne.Code == "native_result_replayed") {
		return http.StatusUnprocessableEntity
	}
	return ne.Status
}

func nativePermanentError(ne *service.NativeError) bool {
	return ne.NoRetry || (ne.Status == 409 && ne.Code != "native_session_busy") || ne.Code == "native_protocol_error" ||
		ne.Code == "native_empty_response" || ne.Code == "native_turn_timeout" || ne.Code == "native_structured_output_invalid"
}

func nativeAPIError(c *gin.Context, err error) {
	status, code, message := 502, "native_upstream_error", "Native upstream request failed; no prompt fallback was used"
	typ, retryAfter := "api_error", 0
	var details map[string]int
	var ne *service.NativeError
	if errors.As(err, &ne) {
		if ne.PreviousFailure && ne.OriginalRequestID != "" {
			c.Set("native_original_request_id", ne.OriginalRequestID)
			c.Header("X-Native-Original-Request-ID", ne.OriginalRequestID)
		}
		status, code, message = nativeHTTPStatus(ne), ne.Code, ne.Message
		typ, retryAfter, details = ne.APIType(), ne.RetryAfter, ne.Details
	}
	if retryAfter == 0 && (status == 429 || status == 529) {
		retryAfter = 2
	}
	c.Header("X-Native-Error", code)
	// Both official SDKs retry HTTP 409 by default. A lost session or schema
	// conflict cannot heal through replay; only concurrent consumption can.
	if ne != nil && nativePermanentError(ne) {
		c.Header("x-should-retry", "false")
	} else if retryAfter > 0 {
		c.Header("Retry-After", strconv.Itoa(retryAfter))
	}
	payload := gin.H{"type": typ, "code": code, "message": message}
	if ne != nil {
		if nativePermanentError(ne) {
			payload["retryable"] = false
		}
		addNativeErrorContext(payload, ne)
	}
	if len(details) > 0 {
		payload["details"] = details
	}
	if original := c.GetString("native_original_request_id"); original != "" {
		payload["original_request_id"] = original
	}
	if id := c.Writer.Header().Get("X-Native-Session-ID"); id != "" {
		payload["native_session_id"] = id
	}
	c.JSON(status, gin.H{"type": "error", "error": payload, "request_id": c.GetString("request_id")})
}

func addNativeErrorContext(payload gin.H, ne *service.NativeError) {
	kind, source := ne.LimitDetails()
	if kind != "" {
		payload["throttle_kind"] = kind
	}
	if source != "" {
		payload["cooldown_source"] = source
	}
	if stage, label := ne.SetupDenial(); stage != "" {
		payload["upstream_stage"] = stage
		payload["upstream_error"] = label
		payload["error_source"] = "upstream_setup"
		payload["message"] = ne.Message + ". Upstream setup failed before the requested generation. Check the gateway's upstream permissions. This error does not establish a local CLI login failure."
	}
	if ne.RecoveryBlockedReason != "" {
		payload["recovery_blocked_reason"] = ne.RecoveryBlockedReason
	}
	if ne.PreviousFailure {
		payload["previous_failure"] = true
		if ne.OriginalRequestID != "" {
			payload["original_request_id"] = ne.OriginalRequestID
		}
	}
	if ne.IsPaused() {
		payload["continuation_status"] = "paused"
	}
	if ne.CauseCode != "" {
		payload["cause"] = gin.H{"code": ne.CauseCode, "status": ne.CauseStatus}
	}
	if ne.QuotaPhase != "" {
		payload["quota_phase"] = ne.QuotaPhase
	}
	if ne.ContinuationPhase != "" {
		payload["continuation_phase"] = ne.ContinuationPhase
	}
	if !ne.QuotaRetryAt.IsZero() {
		payload["quota_retry_at"] = ne.QuotaRetryAt.UTC().Format(time.RFC3339)
	}
}

func DeleteNativeSession(c *gin.Context) {
	if err := service.DefaultNativeManager().Cancel(nativeOwner(c), c.Param("id")); err != nil {
		nativeAPIError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func serveNative(c *gin.Context, raw json.RawMessage, options *nativeOptions, endpoint, requestedModel string, stream, includeUsage bool, input any) {
	started := time.Now()
	model := modelOrDefault(requestedModel)
	body := options.fields(requestedModel)
	key, digest, err := nativeAdmissionKey(c, raw, endpoint, input)
	if err != nil {
		c.Set("native_admission_audit", admissionAudit(body, endpoint, model, stream, input))
		nativeAPIError(c, err)
		return
	}
	// Non-streaming Claude Code requests can be a fallback of an admitted
	// stream. Only streams and explicit idempotency keys create entries.
	lookupOnly := !stream && key.explicitID == ""
	admission, original, err := nativeRequests.admit(key, digest, c.GetString("request_id"), started, lookupOnly)
	var admissionFailure *service.NativeError
	if errors.As(err, &admissionFailure) && admissionFailure.Code == "native_request_in_progress" && original.done != nil {
		if lookupOnly && (endpoint == "messages" || endpoint == "chat/completions") {
			leave := nativeRequests.joinFallback(key, original.requestID)
			defer leave()
		}
		// A proxy can retry a broken socket before the original response has
		// finished. Join its outcome briefly; never open a second generation.
		timer := time.NewTimer(30 * time.Second)
		select {
		case <-original.done:
			_, finished, joinedErr := nativeRequests.admit(key, digest, c.GetString("request_id"), time.Now(), true)
			if joinedErr == nil || finished.requestID != original.requestID {
				err = admissionFailure
			} else {
				original, err = finished, joinedErr
			}
		case <-c.Request.Context().Done():
			err = cancelledNativeStream()
		case <-timer.C:
		}
		timer.Stop()
	}
	if err != nil {
		c.Set("native_admission_audit", admissionAudit(body, endpoint, model, stream, input))
		if original.requestID != "" {
			c.Set("native_original_request_id", original.requestID)
			c.Header("X-Native-Original-Request-ID", original.requestID)
		}
		if original.sessionID != "" {
			c.Header("X-Native-Session-ID", original.sessionID)
		}
		var priorFailure *service.NativeError
		if errors.As(err, &priorFailure) && priorFailure.Code == "native_request_already_processed" &&
			serveNativeReplay(c, raw, endpoint, model, stream, includeUsage, key, original, started) {
			return
		}
		nativeAPIError(c, err)
		return
	}

	var out service.NativeTurn
	timing := nativeStreamTiming{started: started, trace: &nativeCallTrace{started: started}}
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()
	var ran bool
	var ready, toolID string
	var deferredTool []service.NativeEvent
	var wire *nativeOutput
	var heartbeat *sseWriter
	var usage repository.TextUsage
	usageComputed := false
	var pendingEstimate <-chan int
	r, err := prepareNative(c, raw, body, endpoint, model, input)
	model = r.Model // Stream, response, accounting and logs use the same effective model.
	timing.trace.details.Effort = r.Thinking.Effort
	r.RequestID = c.GetString("request_id")
	r.Observe = timing.trace.observe
	var outputSchema *jsonschema.Schema
	if err == nil {
		outputSchema, err = prepareNativeJSONOutput(body, endpoint, &r)
	}
	defer func() {
		if timing.progress != nil {
			defer liveNativeStreams.Delete(timing.progress.requestID)
		}
		writeFailed := (wire != nil && wire.sseWriter.err != nil) || (heartbeat != nil && heartbeat.err != nil)
		if wire != nil {
			timing.delivery = wire.sseWriter.delivery(started)
		} else if heartbeat != nil {
			timing.delivery = heartbeat.delivery(started)
		}
		disconnected := stream && ran && (writeFailed || c.Request.Context().Err() != nil)
		if disconnected && toolID != "" {
			service.DefaultNativeManager().CancelUndeliveredTool(r.Owner, ready, toolID)
		}
		if disconnected && err == nil {
			err = cancelledNativeStream()
		}
		if admission != nil {
			var failure *service.NativeError
			if err != nil && !errors.As(err, &failure) {
				failure = &service.NativeError{Status: 502, Code: "native_upstream_error"}
			}
			admission.finish(out, failure, ran, time.Now())
		}
		c.Set("api_logged", true)
		// Selecting an account alone does not submit input to the model.
		if !usageComputed && (err == nil || out.Account != "" && !out.NoModelUsage) {
			usage = nativeUsage(r, out, pendingEstimate)
		}
		logNative(c, raw, endpoint, model, stream, r, out, err, timing, usage)
	}()
	if err != nil {
		failure := &service.NativeError{Status: 400, Code: "invalid_request_error", Message: err.Error()}
		var validation *nativeResultValidationError
		if errors.As(err, &validation) {
			if paused, terminal := pauseRejectedNativeResults(r, failure); terminal != nil {
				out, failure, ran = paused, terminal, true
				c.Header("X-Native-Session-ID", out.SessionID)
				if admission != nil {
					admission.finish(out, failure, ran, time.Now())
					admission = nil
				}
			}
		}
		err = failure
		nativeAPIError(c, err)
		return
	}
	pendingEstimate = startInputEstimate(r)
	c.Header("X-Tool-Protocol", "native-web")
	c.Header("X-Usage-Source", "estimated")
	if len(r.Freeform) > 0 || len(r.Managed) > 0 || r.HasResultContext() {
		c.Header("X-Tool-Compatibility", "gateway-bridge")
	}
	if outputSchema != nil {
		c.Header("X-Structured-Output", "validated-tool")
	}
	var metadata map[string]json.RawMessage
	var emit func(service.NativeEvent)
	startOutput := func() {
		wire = newNativeOutput(c, endpoint, model, r.ResponseID, r.PreviousResponseID, metadata)
		// Messages and Responses may have sent keepalives before the
		// output object existed. Count these without changing dispatch.
		if heartbeat != nil && heartbeat != wire.sseWriter {
			wire.frames += heartbeat.frames
			wire.bytesSent += heartbeat.bytesSent
			if wire.lastFlush.IsZero() {
				wire.lastFlush = heartbeat.lastFlush
			}
		}
		wire.timing = &timing
	}
	if stream {
		timing.progress = trackNativeStream(c.GetString("request_id"), endpoint, model, started, timing.trace)
		// Start lazily so early validation/upstream failures retain HTTP status.
		internalBlocks := map[int]bool{}
		continuationComment := func(info gin.H) {
			if !c.Writer.Written() {
				return
			}
			writer := heartbeat
			if wire != nil {
				writer = wire.sseWriter
			}
			if writer != nil {
				data, _ := json.Marshal(info)
				writer.frame(append(append([]byte(": native_continuation "), data...), '\n', '\n'))
				if writer.err != nil {
					cancel()
				}
			}
		}
		var previewChat bool
		emit = func(e service.NativeEvent) {
			if e.Type == "handoff_summary" || e.Type == "verified_summary" || e.Type == "summary_end" {
				timing.mark(&timing.firstUpstream)
				timing.progress.observe(e)
				// Only Chat supports provisional display without opening a signed
				// block or committing a Responses output item. Withhold previews
				// while a text overlap is pending or a JSON schema is in force.
				if outputSchema != nil || endpoint == "messages" || e.WaitForVerification {
					return
				}
				if e.Type == "handoff_summary" {
					if endpoint != "chat/completions" {
						return
					}
					previewChat = true
					if !c.Writer.Written() && e.SessionID != "" {
						c.Header("X-Native-Session-ID", e.SessionID)
					}
				}
				if e.Type == "verified_summary" && previewChat && e.Previewed {
					return
				}
				if wire == nil {
					startOutput()
				}
				wire.handoffSummary(e)
				if wire.sseWriter.err != nil {
					cancel()
				}
				return
			}
			if e.Type == "handoff_progress" {
				if e.Handoff.Stage == "opening" {
					previewChat = false
				}
				timing.progress.observe(e)
				continuationComment(gin.H{"mode": e.ContinuationMode, "status": "checking", "stage": e.Handoff.Stage, "attempt": e.Handoff.Attempt})
				return
			}
			if e.Type == "ready" {
				ready = e.SessionID
				if admission != nil {
					admission.ready(ready)
				}
				if e.ContinuationMode != "" {
					if !c.Writer.Written() {
						c.Header("X-Native-Continuation-Mode", e.ContinuationMode)
					} else {
						continuationComment(gin.H{"mode": e.ContinuationMode, "status": "resumed",
							"native_session_id": ready, "omitted_tools": e.OmittedTools})
					}
				}
				if outputSchema != nil {
					return
				}
				if !c.Writer.Written() {
					c.Header("X-Native-Session-ID", e.SessionID)
					nativeToolHeaders(c, e.OmittedTools, e.WebSearchLimits)
				}
				return
			}
			timing.mark(&timing.firstUpstream)
			timing.progress.observe(e)
			if outputSchema != nil {
				return // Publish this response only after validating the whole JSON object.
			}
			if e.Type == "metadata" {
				metadata = e.Metadata
				return
			}
			// Hidden web search/sandbox progress is not a public API event.
			if e.Type == "start" {
				internalBlocks[e.Index] = e.Block.WebInternal
				if !e.Block.WebInternal && e.Block.Type == "tool_use" {
					toolID = e.Block.ID
					if (endpoint == "messages" || endpoint == "chat/completions") && admission != nil && key.explicitID == "" &&
						!e.Block.Freeform && admission.hasFallbackWaiter() {
						deferredTool = append(deferredTool, e)
						return
					}
				}
			}
			if len(deferredTool) > 0 && deferredTool[0].Index == e.Index {
				deferredTool = append(deferredTool, e)
				return
			}
			if internalBlocks[e.Index] {
				return
			}
			if wire == nil {
				startOutput()
			}
			wire.event(e)
			if wire.sseWriter.err != nil {
				cancel()
			}
		}
	}
	// Parsing and validating a large receipt can outlast the client.
	// Release the unstarted admission without opening another generation.
	if ctx.Err() != nil {
		err = &service.NativeError{Status: 499, Code: "request_cancelled", Message: "Request cancelled before native dispatch"}
		nativeAPIError(c, err)
		return
	}
	ran = true
	if stream {
		out, err = runNativeWithHeartbeat(ctx, r, emit, func() {
			if wire == nil && endpoint == "chat/completions" {
				startOutput()
			}
			if wire != nil {
				heartbeat = wire.sseWriter
			} else if heartbeat == nil {
				heartbeat = newSSE(c)
				heartbeat.writeTimeout = nativeStreamWriteTimeout
			}
			switch endpoint {
			case "messages":
				heartbeat.event("ping", gin.H{"type": "ping"})
			case "chat/completions":
				wire.chat.send(gin.H{}, nil)
			default:
				heartbeat.frame([]byte(": ping\n\n"))
			}
			if heartbeat.err != nil {
				cancel()
			}
		})
		timing.progress.finish()
	} else {
		if admission != nil {
			emit = func(e service.NativeEvent) {
				if e.Type == "ready" {
					admission.ready(e.SessionID)
				}
			}
		}
		out, err = runNative(ctx, r, emit)
	}
	if wire == nil && outputSchema == nil && out.SessionID != "" {
		c.Header("X-Native-Session-ID", out.SessionID)
		nativeToolHeaders(c, out.OmittedTools, out.WebSearchLimits)
	}
	if out.ContinuationMode != "" && !c.Writer.Written() {
		c.Header("X-Native-Continuation-Mode", out.ContinuationMode)
	}
	if err == nil && (!stream || endpoint != "chat/completions" || includeUsage || outputSchema != nil || len(deferredTool) != 0) {
		usage = nativeUsage(r, out, pendingEstimate)
		usageComputed = true
	}
	if err == nil && outputSchema != nil {
		var answer string
		answer, err = validatedNativeJSONOutput(outputSchema, out)
		if err == nil {
			out.StopReason, out.StopSequence, out.Metadata = "end_turn", nil, nil
			out.Blocks = []service.NativeBlock{{Type: "text", Text: answer}}
		}
	}
	if err != nil {
		var failure *service.NativeError
		if errors.As(err, &failure) && failure.Status == http.StatusConflict && failure.Code == "native_session_lost" &&
			(isClaudeCodeClient(c) || service.IsClaudeCodeInstructions(r.System)) {
			// Claude Code retries 422 without thinking.display. That cannot restore
			// a missing conversation, and resends the entire tool history.
			lost := *failure
			lost.Status, lost.NoRetry = http.StatusFailedDependency, true
			err = &lost
		} else if failure != nil && (failure.IsUpstreamQuota() || failure.IsPaused()) {
			if stream && timing.firstUpstream != 0 && !failure.NoRetry {
				terminal := *failure
				terminal.NoRetry = true
				failure, err = &terminal, &terminal
			}
			// A client can retry as soon as the error reaches it. Publish the
			// terminal quota outcome before writing HTTP or SSE errors.
			if failure.NoRetry && admission != nil {
				admission.finish(out, failure, ran, time.Now())
				admission = nil
			}
		}
		if stream && ctx.Err() != nil {
			return
		}
		if wire == nil && !c.Writer.Written() {
			nativeAPIError(c, err)
		} else {
			if wire == nil {
				startOutput()
			}
			wire.fail(err, out.SessionID)
		}
		return
	}
	if stream {
		if len(deferredTool) > 0 && admission.transferToolResponse(out, usage) {
			// A waiting automatic JSON fallback gets the only executable
			// delivery. Finish admission before signaling the old stream.
			toolID = ""
			timing.trace.observe(service.NativeObservation{Stage: "pending_tool_response_transferred"})
			c.Set("native_response_transferred", true)
			admission.finish(out, nil, ran, time.Now())
			admission = nil
			failure := &service.NativeError{Status: http.StatusFailedDependency, NoRetry: true,
				Code: "native_response_transferred", Message: "This tool response is reserved for the matching non-streaming fallback request."}
			if wire == nil && !c.Writer.Written() {
				nativeAPIError(c, failure)
			} else {
				if wire == nil {
					startOutput()
				}
				wire.fail(failure, out.SessionID)
			}
			return
		}
		if wire == nil {
			startOutput()
		}
		for _, event := range deferredTool {
			wire.event(event)
		}
		if outputSchema != nil {
			wire.completeText(out.Blocks[0])
		}
		wire.finish(out, usage, includeUsage)
		return
	}
	beforeWrite := len(c.Errors)
	c.JSON(200, nativeObject(endpoint, model, out, usage, time.Now().Unix()))
	if len(c.Errors) > beforeWrite || c.Request.Context().Err() != nil {
		cancelUndeliveredJSONTool(r.Owner, out)
		err = &service.NativeError{Status: 499, Code: "request_cancelled", Message: "Native JSON response delivery could not be confirmed"}
	}
}

// JSON writes can fail after the manager yielded a client call, just like
// SSE writes. Never stop a different pending call or a completed response.
func cancelUndeliveredJSONTool(owner string, out service.NativeTurn) {
	if out.StopReason != "tool_use" || out.SessionID == "" {
		return
	}
	for i := len(out.Blocks) - 1; i >= 0; i-- {
		b := &out.Blocks[i]
		if b.Type == "tool_use" && !b.WebInternal && !b.ToolBlocked && b.ID != "" {
			service.DefaultNativeManager().CancelUndeliveredTool(owner, out.SessionID, b.ID)
			return
		}
	}
}

var nativeHeartbeatInterval = 10 * time.Second

const nativeStreamWriteTimeout = 10 * time.Second

func nativeToolHeaders(c *gin.Context, omitted []string, searchLimits bool) {
	if len(omitted) > 0 {
		c.Header("X-Native-Tools-Omitted", strings.Join(omitted, ", "))
	}
	if searchLimits {
		c.Header("X-Native-Web-Search-Limits", "gateway")
	}
}

func cancelledNativeStream() *service.NativeError {
	return &service.NativeError{Status: 499, Code: "request_cancelled", Message: "Client disconnected while receiving the native stream"}
}

// Only the HTTP handler goroutine writes to Gin. Slow initialization and long
// thinking phases still send heartbeats; fast failures keep their HTTP status.
func runNativeWithHeartbeat(ctx context.Context, r service.NativeRequest, emit func(service.NativeEvent), heartbeat func()) (service.NativeTurn, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	events := make(chan service.NativeEvent)
	consumed := make(chan struct{})
	type result struct {
		out service.NativeTurn
		err error
	}
	done := make(chan result, 1)
	run := runNative
	go func() {
		out, err := run(ctx, r, func(e service.NativeEvent) {
			select {
			case events <- e:
				<-consumed // Event maps may be reused by the producer after delivery.
			case <-ctx.Done():
			}
		})
		done <- result{out, err}
	}()
	ticker := time.NewTicker(nativeHeartbeatInterval)
	defer ticker.Stop()
	correlation := service.NativeTurn{SessionID: r.ResumeID}
	deliver := func(e service.NativeEvent) {
		defer func() { consumed <- struct{}{} }()
		if e.Type == "ready" {
			correlation.SessionID, correlation.Account, correlation.ConversationID = e.SessionID, e.Account, e.ConversationID
		}
		emit(e)
	}
	for {
		select {
		case e := <-events:
			deliver(e)
		case v := <-done:
			if ctx.Err() != nil && (v.err == nil || errors.Is(v.err, context.Canceled)) {
				return v.out, cancelledNativeStream()
			}
			return v.out, v.err
		case <-ticker.C:
			heartbeat()
		case <-ctx.Done():
			return correlation, cancelledNativeStream()
		}
	}
}

type nativeStreamTiming struct {
	started                                             time.Time
	firstUpstream, firstReasoning, firstText, firstTool int64
	firstClient                                         int64
	trace                                               *nativeCallTrace
	progress                                            *nativeStreamProgress
	delivery                                            *repository.StreamDelivery
}

func (t *nativeStreamTiming) mark(value *int64) {
	if *value == 0 {
		*value = max(1, time.Since(t.started).Milliseconds())
	}
}

func (t nativeStreamTiming) firstVisible() int64 {
	var first int64
	for _, value := range []int64{t.firstReasoning, t.firstText, t.firstTool} {
		if value != 0 && (first == 0 || value < first) {
			first = value
		}
	}
	return first
}

func logNative(c *gin.Context, raw json.RawMessage, endpoint, model string, stream bool, r service.NativeRequest, out service.NativeTurn, err error, timing nativeStreamTiming, u repository.TextUsage) {
	requestID := c.GetString("request_id")
	firstTokenMs := timing.firstVisible()
	finished := time.Now()
	entry := repository.APILog{
		CreatedAt: finished.UTC().Format(time.RFC3339),
		Endpoint:  endpoint, Model: model, Account: out.Account, Stream: stream, Success: err == nil, StatusCode: 200,
		DurationMs: finished.Sub(timing.started).Milliseconds(), FirstTokenMs: firstTokenMs,
		FirstUpstreamMs: timing.firstUpstream, FirstReasoningMs: timing.firstReasoning, FirstTextMs: timing.firstText, FirstToolMs: timing.firstTool,
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, ThinkingTokens: &u.ThinkingTokens,
	}
	diagnostics := timing.trace.snapshot()
	if value, ok := c.Get("api_ingress"); ok {
		if ingress, ok := value.(*repository.RequestIngress); ok {
			ingress.ElapsedMs = finished.Sub(ingress.StartedAt).Milliseconds()
			preparation := timing.started.Sub(ingress.StartedAt).Milliseconds()
			ingress.BeforeNativeMs = &preparation
			diagnostics.Ingress = ingress
		}
	}
	diagnostics.RequestKind = nativeRequestKind(r.System)
	if diagnostics.RequestKind == "claude_code_turn" && len(r.Tools) == 1 && len(r.Results) == 0 {
		typ, _ := r.Tools[0]["type"].(string)
		if family, server := service.BuiltinToolKind(typ); server && family == "web_search" {
			diagnostics.RequestKind = "claude_code_web_search"
		}
	}
	if diagnostics.RequestKind == "permission_check" {
		diagnostics.ReviewSubject = nativeReviewSubject(r.Text)
		diagnostics.ReviewDefaultEffort = r.Thinking.EffortField == "" && !r.Thinking.Explicit && r.Thinking.Effort == "high"
	}
	diagnostics.ToolResultCount = len(r.Results)
	diagnostics.InferredResultErrors = r.InferredResultErrors
	diagnostics.UnavailableChecks = r.UnavailableChecks
	for _, result := range r.Results {
		if result.IsError {
			diagnostics.ToolResultErrors++
		}
	}
	diagnostics.Effort, diagnostics.EffortField = r.Thinking.Effort, r.Thinking.EffortField
	diagnostics.OutputLimit = r.OutputLimit
	replayed := c.GetBool("native_response_replayed")
	if replayed {
		value, _ := c.Get("native_admission_audit")
		if audit, ok := value.(*repository.APILog); ok && audit.NativeDiagnostics != nil {
			d := audit.NativeDiagnostics
			diagnostics.RequestKind, diagnostics.OutputLimit = d.RequestKind, d.OutputLimit
			diagnostics.Effort, diagnostics.EffortField = d.Effort, d.EffortField
		}
	}
	diagnostics.FirstClientMs = timing.firstClient
	diagnostics.Delivery = timing.delivery
	diagnostics.BufferedOutput = stream && (diagnostics.BufferedToolOutput || out.ContinuationMode == service.NativeQuotaContextMode || out.ContinuationMode == service.NativeWebToolResumeMode ||
		c.Writer.Header().Get("X-Structured-Output") == "validated-tool")
	diagnostics.ReportedUsage = reportedNativeUsage(out.Usage)
	diagnostics.WebSearchLimits = out.WebSearchLimits
	if err == nil && out.StopReason == "tool_use" && out.TerminalTool != "" {
		diagnostics.TerminalTool = out.TerminalTool
		diagnostics.TerminalWaitMs = service.NativeTerminalToolWait.Milliseconds()
	}
	entry.NativeDiagnostics = &diagnostics
	if timing.progress != nil {
		progress := timing.progress.snapshot(false)
		entry.ThinkingBlockMs = progress.ThinkingMs
		entry.FirstSummaryMs, entry.LastSummaryMs, entry.SummaryUpdates = progress.FirstSummaryMs, progress.LastSummaryMs, progress.SummaryUpdates
	}
	entry.RequestID = requestID
	entry.OriginalRequestID = c.GetString("native_original_request_id")
	entry.NativeSessionID, entry.ConversationID, entry.StopReason = out.SessionID, out.ConversationID, out.StopReason
	entry.ContinuationMode = out.ContinuationMode
	entry.ContinuationPhase = out.ContinuationPhase
	entry.HandoffAttempts, entry.HandoffMs = out.HandoffAttempts, out.HandoffMs
	if out.SessionID != "" || out.UpstreamQuotaObserved {
		entry.UpstreamQuotaObserved = &out.UpstreamQuotaObserved
	}
	entry.QuotaSourceAccount, entry.QuotaSourceConversationID, entry.QuotaPhase = out.QuotaSourceAccount, out.QuotaSourceConversationID, out.QuotaPhase
	if err == nil && out.ContinuationMode != "" {
		entry.ContinuationStatus = "resumed"
	}
	entry.Method, entry.Path, entry.Source = c.Request.Method, c.Request.URL.Path, "api"
	if c.GetBool("native_response_transferred") && c.Writer.Status() != entry.StatusCode {
		entry.TransportStatusCode = c.Writer.Status()
	}
	if err != nil {
		entry.StatusCode = 502
		entry.Error = "Native upstream request failed"
		var ne *service.NativeError
		if errors.As(err, &ne) {
			diagnostics.SetupDeniedStage, _ = ne.SetupDenial()
			if diagnostics.SetupDeniedStage != "" && diagnostics.WebGeneration != nil {
				// A later setup error must not erase earlier generation evidence.
				diagnostics.SetupDeniedStage = ""
			}
			diagnostics.PreviousFailure = ne.PreviousFailure
			if ne.PreviousFailure && ne.OriginalRequestID != "" {
				entry.OriginalRequestID = ne.OriginalRequestID
			}
			if ne.RecoveryBlockedReason != "" {
				diagnostics.RecoveryBlockedReason = ne.RecoveryBlockedReason
			}
			entry.StatusCode, entry.Error = nativeHTTPStatus(ne), ne.Code+": "+ne.Message
			entry.CauseCode, entry.CauseStatus = ne.CauseCode, ne.CauseStatus
			entry.ContinuationPhase = ne.ContinuationPhase
			if ne.IsPaused() {
				entry.ContinuationStatus = "paused"
			}
			if ne.QuotaPhase != "" {
				entry.QuotaPhase = ne.QuotaPhase
			}
			if len(ne.Details) > 0 {
				details, _ := json.Marshal(ne.Details)
				entry.Error += " (accounts=" + string(details) + ")"
			}
		}
		if c.Writer.Written() && c.Writer.Status() != entry.StatusCode {
			entry.TransportStatusCode = c.Writer.Status()
		}
		slog.Warn("[API] native request failed", "request_id", c.GetString("request_id"), "endpoint", endpoint, "model", model, "status", entry.StatusCode, "error", entry.Error)
	}
	if len(out.OmittedTools) > 0 && out.ContinuationMode != service.NativeQuotaContextMode {
		slog.Info("[API] retried without optional Claude API tools", "request_id", requestID, "tools", out.OmittedTools)
	}
	if out.ContinuationMode != "" {
		slog.Info("[API] quota continuation", "request_id", requestID, "mode", out.ContinuationMode, "source_account", out.QuotaSourceAccount, "account", out.Account, "success", err == nil)
	}
	if config.Get().DetailedAPILog {
		entry.Request, _ = utils.RequestLog(raw)
		var blocks []service.NativeBlock
		if len(out.OmittedTools) > 0 {
			notice := service.NativeBlock{Type: "native_tool_compatibility"}
			notice.Set("omitted_tools", out.OmittedTools)
			blocks = append(blocks, notice)
		}
		for _, block := range out.Blocks {
			if block.Type == "tool_use" || block.ToolBlocked || block.WebInternal && block.Type == "server_tool_use" {
				delivery := "observed"
				if block.ToolBlocked {
					delivery = "blocked"
				} else if block.WebInternal {
					delivery = "web_internal"
				} else if c.GetBool("native_response_transferred") {
					delivery = "transferred"
				} else if err == nil && out.StopReason == "tool_use" {
					delivery = "returned"
				}
				block.Extra = maps.Clone(block.Extra)
				block.Set("gateway_tool_delivery", delivery)
			}
			blocks = append(blocks, block)
		}
		data, _ := json.Marshal(blocks)
		entry.Response = utils.RedactMedia(string(data)).(string)
	}
	// For short bursts a few milliseconds of scheduling jitter dominate
	// the rate. Keep the actual timings and leave TPS unset in those cases.
	if ms := entry.DurationMs - firstTokenMs; !replayed && err == nil && firstTokenMs > 0 && ms >= 1000 && !diagnostics.BufferedOutput {
		entry.TPS = float64(u.OutputTokens+u.ThinkingTokens) * 1000 / float64(ms)
	}
	if replayed {
		repository.RecordAPICall(entry, nil)
		return
	}
	repository.RecordAPICall(entry, &repository.UsageRecord{Account: out.Account, Model: model, Endpoint: endpoint, CreatedAt: timing.started.UTC(), Success: err == nil, DurationMs: entry.DurationMs, FirstTokenMs: firstTokenMs, TextUsage: u})
}

func nativeIncomplete(reason string) bool {
	return reason == "max_tokens" || reason == "model_context_window_exceeded" || reason == "tool_use_limit"
}

func nativeObject(endpoint, model string, out service.NativeTurn, u repository.TextUsage, created int64) gin.H {
	id := strings.TrimPrefix(out.ResponseID, "resp_")
	if id == "" {
		id = shortID()
	}
	switch endpoint {
	case "messages":
		usage := nativeMessageUsage(out, u)
		obj := gin.H{"id": "msg_" + id, "type": "message", "role": "assistant", "model": model, "content": anthropicNativeContent(out.Blocks), "stop_reason": out.StopReason, "stop_sequence": out.StopSequence, "usage": usage}
		for key, value := range out.Metadata {
			obj[key] = value
		}
		return obj
	case "chat/completions":
		var text strings.Builder
		var reasoning []string
		var native []service.NativeBlock
		calls := []gin.H{}
		for _, b := range service.PublicNativeBlocks(out.Blocks) {
			switch b.Type {
			case "thinking":
				if progress := b.ReasoningText(); progress != "" {
					reasoning = append(reasoning, progress)
				}
				if b.Signature != "" {
					native = append(native, b)
				}
			case "text":
				text.WriteString(b.Text)
				if len(b.Extra["citations"]) != 0 {
					native = append(native, b)
				}
			case "tool_use":
				if b.Freeform {
					calls = append(calls, gin.H{"id": b.ID, "type": "custom", "custom": gin.H{"name": b.Name, "input": freeText(b)}})
				} else {
					calls = append(calls, gin.H{"id": b.ID, "type": "function", "function": gin.H{"name": b.Name, "arguments": string(b.Input)}})
				}
			default:
				native = append(native, b)
			}
		}
		message := gin.H{"role": "assistant", "content": text.String()}
		if len(reasoning) > 0 {
			message["reasoning_content"] = strings.Join(reasoning, "\n\n")
		}
		if len(native) != 0 {
			message["native_content"] = native
		}
		finish := "stop"
		if len(calls) > 0 {
			message["tool_calls"] = calls
			finish = "tool_calls"
		}
		if nativeIncomplete(out.StopReason) {
			finish = "length"
			if out.StopReason == "tool_use_limit" {
				message["native_stop_reason"] = out.StopReason
			}
		}
		return gin.H{"id": "chatcmpl-" + id, "object": "chat.completion", "created": created, "model": model, "choices": []gin.H{{"index": 0, "message": message, "finish_reason": finish}}, "usage": gin.H{"prompt_tokens": u.InputTokens, "completion_tokens": u.OutputTokens + u.ThinkingTokens, "total_tokens": u.InputTokens + u.OutputTokens + u.ThinkingTokens}}
	default:
		return nativeResponsesObject(model, out, u, id, created, responseNativeItems(out))
	}
}

func nativeResponsesObject(model string, out service.NativeTurn, u repository.TextUsage, id string, created int64, items []gin.H) gin.H {
	var text strings.Builder
	var signed []service.NativeBlock
	for _, b := range out.Blocks {
		if b.WebInternal {
			continue
		}
		if b.Type == "text" {
			text.WriteString(b.Text)
		} else if b.Type == "redacted_thinking" || (b.Type == "thinking" && b.Signature != "") {
			signed = append(signed, b)
		}
	}
	obj := responseEnvelope("resp_"+id, model, "completed", text.String(), created, out.PreviousResponseID)
	if nativeIncomplete(out.StopReason) {
		obj["status"] = "incomplete"
		reason := "max_output_tokens"
		if out.StopReason == "tool_use_limit" {
			reason = out.StopReason
		}
		obj["incomplete_details"] = gin.H{"reason": reason}
	}
	output := u.OutputTokens + u.ThinkingTokens
	obj["usage"] = gin.H{"input_tokens": u.InputTokens, "output_tokens": output, "total_tokens": u.InputTokens + output}
	obj["output"] = items
	obj["parallel_tool_calls"] = false
	if len(signed) != 0 {
		obj["native_content"] = signed
	}
	return obj
}

type nativeOutput struct {
	*sseWriter
	timing                        *nativeStreamTiming
	metadata                      map[string]json.RawMessage
	endpoint, model, id, previous string
	created                       int64
	message                       *messageStream
	chat                          *chatStream
	response                      *responseStream
	blocks                        map[int]service.NativeBlock
	items                         map[int]gin.H
	toolIndexes                   map[int]int
	toolCount                     int
	argumentsSent                 map[int]bool
	messageIndexes                map[int]int
	serverItems                   map[string]int
	reasoning                     map[int]*strings.Builder
	requestID                     string
}

func newNativeOutput(c *gin.Context, endpoint, model, responseID, previous string, metadata map[string]json.RawMessage) *nativeOutput {
	id := strings.TrimPrefix(responseID, "resp_")
	if id == "" {
		id = shortID()
	}
	n := &nativeOutput{endpoint: endpoint, model: model, id: id, previous: previous, created: time.Now().Unix(), metadata: metadata, blocks: map[int]service.NativeBlock{}, argumentsSent: map[int]bool{}}
	n.sseWriter = newSSE(c)
	n.sseWriter.writeTimeout = nativeStreamWriteTimeout
	n.requestID = c.GetString("request_id")
	switch endpoint {
	case "messages":
		n.messageIndexes = make(map[int]int)
		n.message = &messageStream{n.sseWriter, -1}
		msg := gin.H{"id": "msg_" + n.id, "type": "message", "role": "assistant", "model": model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": gin.H{"input_tokens": 0, "output_tokens": 0}}
		if len(metadata) > 0 {
			for key, value := range metadata {
				msg[key] = value
			}
		}
		n.message.event("message_start", gin.H{"type": "message_start", "message": msg})
	case "chat/completions":
		n.toolIndexes = make(map[int]int)
		n.chat = &chatStream{n.sseWriter, "chatcmpl-" + n.id, model, n.created}
		n.chat.send(gin.H{"role": "assistant"}, nil)
	default:
		n.items = make(map[int]gin.H)
		n.toolIndexes = make(map[int]int)
		n.serverItems = make(map[string]int)
		n.response = &responseStream{sseWriter: n.sseWriter}
		obj := responseEnvelope("resp_"+n.id, model, "in_progress", "", n.created, n.previous)
		n.response.emit("response.created", gin.H{"response": obj})
		n.response.emit("response.in_progress", gin.H{"response": obj})
	}
	return n
}

func (n *nativeOutput) event(e service.NativeEvent) {
	if n.timing != nil && n.timing.firstClient == 0 {
		before := n.sseWriter.frames
		defer func() {
			if n.sseWriter.frames > before {
				n.timing.mark(&n.timing.firstClient)
			}
		}()
	}
	if e.Type == "start" || e.Type == "stop" {
		n.blocks[e.Index] = e.Block
	}
	b := n.blocks[e.Index]
	if b.WebInternal {
		return
	}
	if n.timing != nil {
		if b.Type == "text" && (e.Type == "start" && b.Text != "" || e.Delta["type"] == "text_delta" && strValue(e.Delta["text"]) != "") {
			n.timing.mark(&n.timing.firstText)
		}
		switch b.Type {
		case "tool_use", "server_tool_use", "mcp_tool_use":
			if e.Type == "start" {
				n.timing.mark(&n.timing.firstTool)
			}
		}
	}
	if n.message != nil {
		n.messageEvent(e, b)
		return
	}
	if b.Type == "thinking" || b.Type == "redacted_thinking" {
		n.reasoningEvent(e, b)
		return
	}
	if n.serverEvent(e) {
		return
	}
	if n.chat != nil {
		switch e.Type {
		case "start":
			if b.Type == "tool_use" {
				idx := n.toolCount
				n.toolCount++
				n.toolIndexes[e.Index] = idx
				if b.Freeform {
					n.chat.send(gin.H{"tool_calls": []gin.H{{"index": idx, "id": b.ID, "type": "custom", "custom": gin.H{"name": b.Name, "input": ""}}}}, nil)
				} else {
					n.chat.send(gin.H{"tool_calls": []gin.H{{"index": idx, "id": b.ID, "type": "function", "function": gin.H{"name": b.Name, "arguments": ""}}}}, nil)
				}
			} else if b.Type == "text" && b.Text != "" {
				n.chat.send(gin.H{"content": b.Text}, nil)
			}
		case "delta":
			if e.Delta["type"] == "citations_delta" {
				n.chat.send(gin.H{"native_citations": []any{e.Delta["citation"]}}, nil)
			}
			if e.Delta["type"] == "text_delta" {
				n.chat.send(gin.H{"content": e.Delta["text"]}, nil)
			}
			if e.Delta["type"] == "input_json_delta" && !b.Freeform {
				n.chat.send(gin.H{"tool_calls": []gin.H{{"index": n.toolIndexes[e.Index], "function": gin.H{"arguments": e.Delta["partial_json"]}}}}, nil)
				if strValue(e.Delta["partial_json"]) != "" {
					n.argumentsSent[e.Index] = true
				}
			}
		case "stop":
			if b.Type == "tool_use" && b.Freeform {
				n.chat.send(gin.H{"tool_calls": []gin.H{{"index": n.toolIndexes[e.Index], "custom": gin.H{"input": freeText(b)}}}}, nil)
				return
			}
			if b.Type == "tool_use" && !n.argumentsSent[e.Index] {
				n.chat.send(gin.H{"tool_calls": []gin.H{{"index": n.toolIndexes[e.Index], "function": gin.H{"arguments": string(e.Block.Input)}}}}, nil)
			}
		}
		return
	}
	switch e.Type {
	case "start":
		idx := len(n.items)
		var item gin.H
		if b.Type == "tool_use" {
			item = gin.H{"id": "fc_" + shortID(), "type": "function_call", "status": "in_progress", "call_id": b.ID, "name": b.Name, "arguments": ""}
			if b.Freeform {
				item["type"] = "custom_tool_call"
				delete(item, "arguments")
				item["input"] = ""
			}
		} else {
			item = gin.H{"id": "msg_" + shortID(), "type": "message", "status": "in_progress", "role": "assistant", "content": []any{}}
		}
		n.items[e.Index] = item
		n.toolIndexes[e.Index] = idx
		n.response.emit("response.output_item.added", gin.H{"output_index": idx, "item": item})
		if b.Type == "text" {
			n.response.emit("response.content_part.added", gin.H{"output_index": idx, "item_id": item["id"], "content_index": 0, "part": gin.H{"type": "output_text", "text": "", "annotations": []any{}}})
			if b.Text != "" {
				n.response.emit("response.output_text.delta", gin.H{"output_index": idx, "item_id": item["id"], "content_index": 0, "delta": b.Text})
			}
		}
	case "delta":
		item := n.items[e.Index]
		p := gin.H{"output_index": n.toolIndexes[e.Index], "item_id": item["id"]}
		if e.Delta["type"] == "text_delta" {
			p["content_index"] = 0
			p["delta"] = e.Delta["text"]
			n.response.emit("response.output_text.delta", p)
		}
		if e.Delta["type"] == "input_json_delta" && !b.Freeform {
			p["delta"] = e.Delta["partial_json"]
			n.response.emit("response.function_call_arguments.delta", p)
			if strValue(e.Delta["partial_json"]) != "" {
				n.argumentsSent[e.Index] = true
			}
		}
	case "stop":
		item := n.items[e.Index]
		idx := n.toolIndexes[e.Index]
		item["status"] = "completed"
		if b.Type == "tool_use" {
			if b.Freeform {
				item["input"] = freeText(b)
				n.response.emit("response.custom_tool_call_input.delta", gin.H{"output_index": idx, "item_id": item["id"], "delta": item["input"]})
				n.response.emit("response.custom_tool_call_input.done", gin.H{"output_index": idx, "item_id": item["id"], "input": item["input"]})
			} else {
				item["arguments"] = string(e.Block.Input)
				if !n.argumentsSent[e.Index] {
					n.response.emit("response.function_call_arguments.delta", gin.H{"output_index": idx, "item_id": item["id"], "delta": item["arguments"]})
				}
				n.response.emit("response.function_call_arguments.done", gin.H{"output_index": idx, "item_id": item["id"], "arguments": item["arguments"]})
			}
		} else {
			part := gin.H{"type": "output_text", "text": e.Block.Text, "annotations": nativeAnnotations(e.Block)}
			if citations := e.Block.Field("citations"); citations != nil {
				part["native_citations"] = citations
			}
			item["content"] = []gin.H{part}
			n.response.emit("response.output_text.done", gin.H{"output_index": idx, "item_id": item["id"], "content_index": 0, "text": e.Block.Text})
			n.response.emit("response.content_part.done", gin.H{"output_index": idx, "item_id": item["id"], "content_index": 0, "part": part})
		}
		n.response.emit("response.output_item.done", gin.H{"output_index": idx, "item": item})
	}
}

func strValue(v any) string { s, _ := v.(string); return s }

func (n *nativeOutput) completeText(b service.NativeBlock) {
	if n.timing != nil && b.Text != "" {
		n.timing.mark(&n.timing.firstText)
	}
	n.event(service.NativeEvent{Type: "start", Block: service.NativeBlock{Type: "text"}})
	for text := b.Text; text != ""; {
		end := min(len(text), 16<<10)
		for end < len(text) && !utf8.RuneStart(text[end]) {
			end--
		}
		n.event(service.NativeEvent{Type: "delta", Delta: gin.H{"type": "text_delta", "text": text[:end]}})
		text = text[end:]
	}
	n.event(service.NativeEvent{Type: "stop", Block: b})
}

func (n *nativeOutput) finish(out service.NativeTurn, u repository.TextUsage, includeUsage bool) {
	if n.message != nil {
		usage := nativeMessageUsage(out, u)
		delta := gin.H{"stop_reason": out.StopReason, "stop_sequence": out.StopSequence}
		for key, value := range out.Metadata {
			delta[key] = value
		}
		n.message.event("message_delta", gin.H{"type": "message_delta", "delta": delta, "usage": usage})
		n.message.event("message_stop", gin.H{"type": "message_stop"})
		return
	}
	if n.chat != nil {
		reason := "stop"
		if out.StopReason == "tool_use" {
			reason = "tool_calls"
		}
		if nativeIncomplete(out.StopReason) {
			reason = "length"
		}
		if out.StopReason == "tool_use_limit" {
			n.chat.finishDelta(gin.H{"native_stop_reason": out.StopReason}, reason, u, includeUsage)
		} else {
			n.chat.finish(reason, u, includeUsage)
		}
		return
	}
	items := make([]gin.H, len(n.items))
	for key, item := range n.items {
		items[n.toolIndexes[key]] = item
	}
	obj := nativeResponsesObject(n.model, out, u, n.id, n.created, items)
	event := "response.completed"
	if obj["status"] == "incomplete" {
		event = "response.incomplete"
	}
	n.response.emit(event, gin.H{"response": obj})
}
func (n *nativeOutput) fail(err error, sessionID string) {
	payload := gin.H{"type": "api_error", "code": "native_upstream_error", "message": "Native upstream stream failed; no prompt fallback was used"}
	var ne *service.NativeError
	if errors.As(err, &ne) {
		payload["type"] = ne.APIType()
		payload["code"] = ne.Code
		payload["message"] = ne.Message
		payload["status"] = nativeHTTPStatus(ne)
		addNativeErrorContext(payload, ne)
		if len(ne.Details) > 0 {
			payload["details"] = ne.Details
		}
		if nativePermanentError(ne) {
			payload["retryable"] = false
		} else if ne.RetryAfter > 0 {
			payload["retry_after"] = ne.RetryAfter
		}
	}
	if n.requestID != "" {
		payload["request_id"] = n.requestID
	}
	if sessionID != "" {
		payload["native_session_id"] = sessionID
	}
	if n.message != nil {
		n.message.event("error", gin.H{"type": "error", "error": payload})
		return
	}
	if n.chat != nil {
		n.chat.data(gin.H{"error": payload})
		n.chat.done()
		return
	}
	obj := responseEnvelope("resp_"+n.id, n.model, "failed", "", n.created, n.previous)
	obj["error"] = payload
	n.response.emit("response.failed", gin.H{"response": obj})
}

package adapter

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/service"
	"github.com/gin-gonic/gin"
)

const (
	nativeRequestLimit = 4096
	nativeRequestTTL   = 15 * time.Minute
	nativeRetryWindow  = 90 * time.Second // Completed non-plain turns with no pending tool.
	nativeReplayLimit  = 1 << 20
	nativeReplayBudget = 32 << 20
)

var nativeRequests = nativeRequestRegistry{entries: make(map[nativeRequestKey]*nativeRequestEntry)}

type nativeRequestKey struct {
	owner, endpoint, explicitID string
	automatic                   [32]byte
}

type nativeRequestEntry struct {
	digest                      [32]byte
	requestID, sessionID, cause string
	causeStatus                 int
	terminal                    *service.NativeError
	replay                      []byte
	replayUsage                 repository.TextUsage
	fallbackWaiters             int
	fallbackDelivery            bool
	done                        chan struct{}
	expires                     time.Time // Zero while the request owns the admission.
}

type nativeRequestRegistry struct {
	mu          sync.Mutex
	entries     map[nativeRequestKey]*nativeRequestEntry
	nextSweep   time.Time
	replayBytes int
}

func (r *nativeRequestRegistry) remove(key nativeRequestKey) {
	if entry := r.entries[key]; entry != nil {
		r.replayBytes -= len(entry.replay)
		delete(r.entries, key)
	}
}

type nativeRequestAdmission struct {
	registry *nativeRequestRegistry
	key      nativeRequestKey
	entry    *nativeRequestEntry
}

func nativeAdmissionKey(c *gin.Context, raw json.RawMessage, endpoint string, input any) (nativeRequestKey, [32]byte, error) {
	var digest [32]byte
	var key nativeRequestKey
	claudeClient := isClaudeCodeClient(c)
	keys := c.Request.Header.Values("Idempotency-Key")
	if len(keys) > 0 {
		id := strings.TrimSpace(keys[0])
		if len(keys) != 1 || id == "" || len(id) > 128 || strings.ContainsFunc(id, func(r rune) bool { return r <= ' ' || r > '~' || r == ',' }) {
			return key, digest, &service.NativeError{Status: http.StatusBadRequest, Code: "invalid_idempotency_key", Message: "Idempotency-Key must be a single value of 1 to 128 printable ASCII characters", NoRetry: true}
		}
		key.explicitID = id
	} else if !claudeClient {
		// Intermediaries can strip CLI headers from all three transports.
		// Without a session header, keep independent first requests separate.
		// A receipt contains its own upstream-issued correlation ID.
		switch req := input.(type) {
		case *openAIChatRequest:
			claudeClient = containsClaudeCodeSystemMessage(req.Messages)
		case *anthropicRequest:
			for i := len(req.Messages) - 1; i >= 0 && nativeUserSuffixRole(req.Messages[i].Role); i-- {
				if req.Messages[i].Role == "user" && bytes.Contains(req.Messages[i].Content, []byte(`"tool_result"`)) {
					claudeClient = service.IsClaudeCodeInstructions(string(req.System))
					break
				}
			}
		case *responsesRequest:
			claudeClient = (bytes.Contains(req.Input, []byte(`"function_call_output"`)) ||
				bytes.Contains(req.Input, []byte(`"custom_tool_call_output"`))) && service.IsClaudeCodeInstructions(string(req.Instructions))
		}
		if !claudeClient {
			return key, digest, nil
		}
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		return key, digest, err
	}
	if key.explicitID == "" {
		// Claude Code can change delivery and maximum length during fallback.
		// These fields do not change the native generation.
		delete(body, "stream")
		delete(body, "stream_options")
		delete(body, "max_tokens")
		delete(body, "max_completion_tokens")
		if endpoint == "responses" {
			delete(body, "max_output_tokens")
		}
		var thinking map[string]json.RawMessage
		if raw := body["thinking"]; len(raw) > 0 && json.Unmarshal(raw, &thinking) == nil && thinking["display"] != nil {
			delete(thinking, "display")
			body["thinking"], _ = json.Marshal(thinking)
		}
	}
	h := sha256.New()
	h.Write([]byte(c.GetHeader("X-Native-Session-ID")))
	h.Write([]byte{0})
	if key.explicitID == "" {
		for _, name := range []string{"X-Claude-Code-Session-ID", "X-Claude-Code-Agent-ID", "X-Session-ID"} {
			h.Write([]byte(c.GetHeader(name)))
			h.Write([]byte{0})
		}
	}
	// The digest lives only in this process. Encode into the hash to avoid
	// allocating another complete canonical JSON copy for every CLI retry key.
	if err := json.NewEncoder(h).Encode(body); err != nil {
		return nativeRequestKey{}, digest, err
	}
	h.Sum(digest[:0])
	key.owner, key.endpoint = nativeOwner(c), endpoint
	if key.explicitID == "" {
		key.automatic = digest
	}
	return key, digest, nil
}

func isClaudeCodeClient(c *gin.Context) bool {
	return strings.HasPrefix(c.Request.UserAgent(), "claude-cli/") || c.GetHeader("X-Claude-Code-Session-ID") != ""
}

func containsClaudeCodeSystemMessage(messages []openAIMessage) bool {
	// The Messages-to-Chat translation can omit Claude Code's session headers.
	for _, message := range messages {
		if (message.Role == "system" || message.Role == "developer") && service.IsClaudeCodeInstructions(string(message.Content)) {
			return true
		}
	}
	return false
}

func (r *nativeRequestRegistry) admit(key nativeRequestKey, digest [32]byte, requestID string, now time.Time, lookupOnly bool) (*nativeRequestAdmission, nativeRequestEntry, error) {
	if key == (nativeRequestKey{}) {
		return nil, nativeRequestEntry{}, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !now.Before(r.nextSweep) || len(r.entries) >= nativeRequestLimit {
		for k, entry := range r.entries {
			if !entry.expires.IsZero() && !now.Before(entry.expires) {
				r.remove(k)
			}
		}
		r.nextSweep = now.Add(time.Minute)
	}
	if prior := r.entries[key]; prior != nil {
		if !prior.expires.IsZero() && !now.Before(prior.expires) {
			r.remove(key)
		} else {
			failure := &service.NativeError{
				Status: http.StatusUnprocessableEntity, NoRetry: true,
				Code: "native_request_already_processed", Message: "The original native request already ended. Inspect its result before starting new work.",
				CauseCode: prior.cause, CauseStatus: prior.causeStatus,
			}
			if key.explicitID == "" {
				// Claude Code probes thinking compatibility on 422. An
				// automatic duplicate depends on the original generation.
				failure.Status = http.StatusFailedDependency
			}
			switch {
			case digest != prior.digest:
				failure.Code = "native_idempotency_conflict"
				failure.Message = "This Idempotency-Key already belongs to a different request."
			case prior.expires.IsZero():
				failure.Code = "native_request_in_progress"
				failure.Message = "The original native request is still running. Inspect that request before submitting again."
			case prior.terminal != nil:
				// A transport fallback observes the original terminal outcome.
				// Explicit keys retain their documented duplicate response.
				status, code := failure.Status, failure.Code
				*failure = *prior.terminal
				if key.explicitID != "" || !failure.IsPaused() {
					failure.Status, failure.Code = status, code
					if failure.CauseCode == "" {
						failure.CauseCode, failure.CauseStatus = prior.terminal.Code, prior.terminal.Status
					}
				}
				if failure.OriginalRequestID == "" {
					failure.OriginalRequestID = prior.requestID
				}
				failure.Message = "Original request " + failure.OriginalRequestID + ". " + prior.terminal.Message
				failure.PreviousFailure = true
			case key.explicitID == "" && prior.causeStatus == 499 && prior.cause == "request_cancelled":
				// Preserve the original cancellation in the client's fallback
				// error. Delivery was uncertain, so it must not run again.
				failure.OriginalRequestID = prior.requestID
				failure.PreviousFailure = true
				failure.Message = "Original request " + prior.requestID + " was cancelled before delivery could be confirmed (499). No new generation was started. Check the last local tool result before continuing."
			}
			return nil, *prior, failure
		}
	}
	if lookupOnly {
		return nil, nativeRequestEntry{}, nil
	}
	if len(r.entries) >= nativeRequestLimit {
		return nil, nativeRequestEntry{}, &service.NativeError{Status: http.StatusServiceUnavailable, Code: "native_request_tracking_full", Message: "Native request tracking is temporarily full", RetryAfter: 15}
	}
	entry := &nativeRequestEntry{digest: digest, requestID: requestID, done: make(chan struct{})}
	r.entries[key] = entry
	return &nativeRequestAdmission{registry: r, key: key, entry: entry}, nativeRequestEntry{}, nil
}

func (a *nativeRequestAdmission) ready(sessionID string) {
	a.registry.mu.Lock()
	a.entry.sessionID = sessionID
	a.registry.mu.Unlock()
}

func (r *nativeRequestRegistry) joinFallback(key nativeRequestKey, requestID string) func() {
	r.mu.Lock()
	entry := r.entries[key]
	if entry == nil || entry.requestID != requestID || !entry.expires.IsZero() {
		r.mu.Unlock()
		return func() {}
	}
	entry.fallbackWaiters++
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		entry.fallbackWaiters--
		r.mu.Unlock()
	}
}

func (a *nativeRequestAdmission) hasFallbackWaiter() bool {
	a.registry.mu.Lock()
	defer a.registry.mu.Unlock()
	return a.entry.fallbackWaiters > 0
}

// The stream has withheld every executable client-tool frame. Publish the
// immutable turn to a matching JSON waiter, subject to the existing budget.
func (a *nativeRequestAdmission) transferToolResponse(out service.NativeTurn, usage repository.TextUsage) bool {
	if out.StopReason != "tool_use" {
		return false
	}
	out.Blocks = service.PublicNativeBlocks(out.Blocks)
	data, err := json.Marshal(out)
	if err != nil || len(data) > nativeReplayLimit {
		return false
	}
	r := a.registry
	r.mu.Lock()
	defer r.mu.Unlock()
	if a.entry.fallbackWaiters == 0 || r.entries[a.key] != a.entry || len(a.entry.replay) != 0 ||
		r.replayBytes+len(data) > nativeReplayBudget {
		return false
	}
	a.entry.replay, a.entry.replayUsage, a.entry.fallbackDelivery = data, usage, true
	r.replayBytes += len(data)
	return true
}

func (r *nativeRequestRegistry) claimFallback(key nativeRequestKey, requestID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.entries[key]
	if entry == nil || entry.requestID != requestID || !entry.fallbackDelivery || len(entry.replay) == 0 {
		return false
	}
	r.replayBytes -= len(entry.replay)
	entry.replay = nil
	return true
}

func (a *nativeRequestAdmission) finish(out service.NativeTurn, failure *service.NativeError, ran bool, now time.Time) {
	r := a.registry
	r.mu.Lock()
	defer r.mu.Unlock()
	if !a.entry.expires.IsZero() || r.entries[a.key] != a.entry {
		return
	}
	defer close(a.entry.done)
	terminalFailure := failure != nil && failure.NoRetry && (failure.IsUpstreamQuota() || failure.IsPaused())
	uncertain := failure != nil && (failure.Status == 499 || failure.Code == "native_completion_unconfirmed" || failure.Code == "native_session_failed")
	if !ran || (failure != nil && a.entry.sessionID == "" && !uncertain && !terminalFailure) {
		r.remove(a.key)
		return
	}
	// A completed text prompt is not an idempotency key. Keep the in-flight
	// join, but do not reject a subsequent, intentional identical prompt.
	if a.key.explicitID == "" && failure == nil && out.PlainCompletion() {
		r.remove(a.key)
		return
	}
	if out.SessionID != "" {
		a.entry.sessionID = out.SessionID
	}
	if failure == nil && len(a.entry.replay) == 0 && r.replayBytes < nativeReplayBudget && out.MayReplayPendingRead() {
		copy := out
		copy.Blocks = service.PublicNativeBlocks(out.Blocks)
		if data, err := json.Marshal(copy); err == nil && len(data) <= nativeReplayLimit && r.replayBytes+len(data) <= nativeReplayBudget {
			a.entry.replay = data
			r.replayBytes += len(data)
		}
	}
	if failure != nil {
		a.entry.cause, a.entry.causeStatus = failure.Code, failure.Status
		if terminalFailure {
			a.entry.terminal = &service.NativeError{
				Status: failure.Status, Code: failure.Code, Message: failure.Message, NoRetry: true,
				CauseCode: failure.CauseCode, CauseStatus: failure.CauseStatus,
				QuotaPhase: failure.QuotaPhase, QuotaRetryAt: failure.QuotaRetryAt, QuotaPaused: failure.QuotaPaused,
				ContinuationPaused: failure.ContinuationPaused, ContinuationPhase: failure.ContinuationPhase,
				RecoveryBlockedReason: failure.RecoveryBlockedReason, OriginalRequestID: failure.OriginalRequestID,
			}
		}
	}
	ttl := nativeRequestTTL
	if a.key.explicitID == "" && failure == nil && out.StopReason != "tool_use" {
		ttl = nativeRetryWindow
	}
	a.entry.expires = now.Add(ttl)
}

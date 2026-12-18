package adapter

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/service"
)

func requestedNativeOutputLimit(body map[string]json.RawMessage, endpoint string) (*repository.NativeOutputLimit, error) {
	fields := []string{"max_tokens"}
	switch endpoint {
	case "chat/completions":
		fields = []string{"max_completion_tokens", "max_tokens"}
	case "responses":
		fields = []string{"max_output_tokens"}
	}
	var limit *repository.NativeOutputLimit
	for _, field := range fields {
		raw := body[field]
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var value int
		if json.Unmarshal(raw, &value) != nil || value < 0 {
			return nil, fmt.Errorf("%s must be a nonnegative integer", field)
		}
		if limit == nil && value > 0 {
			limit = &repository.NativeOutputLimit{Field: field, Value: value}
		}
	}
	return limit, nil
}

// Caller-supplied signatures label logs and select optional model preferences
// for standalone tasks. They never authorize tools or change access checks.
func nativeRequestKind(system string) string {
	const identity = "You are Claude Code, Anthropic's official CLI for Claude."
	instructions, hasIdentity := strings.CutPrefix(strings.TrimSpace(system), identity)
	instructions = strings.TrimSpace(instructions)
	switch {
	case strings.HasPrefix(instructions, "You are a security monitor for autonomous AI coding agents."):
		return "permission_check"
	case strings.HasPrefix(instructions, "You are naming a coding session so the user can pick it out of a long list of sessions."):
		return "session_title"
	case strings.HasPrefix(instructions, "You are a Claude agent, built on Anthropic's Claude Agent SDK."):
		return "claude_agent"
	case !hasIdentity:
		return ""
	case strings.HasPrefix(instructions, "Generate a short kebab-case name (2-4 words) that captures the main topic of this conversation.") &&
		strings.Contains(instructions, `Return JSON with a "name" field.`):
		return "session_name"
	case strings.HasPrefix(instructions, "You are a subagent spawned by a workflow orchestration script."):
		return "workflow_agent"
	default:
		return "claude_code_turn"
	}
}

// WebFetch sends the downloaded page in the user message. The client identity
// alone is shared with normal turns, so use the wrapper for logging only.
func nativeLogRequestKind(r service.NativeRequest) string {
	kind := nativeRequestKind(r.System)
	if kind != "claude_code_turn" || len(r.Results) != 0 || r.HasToolHistory {
		return kind
	}
	if len(r.Tools) == 1 {
		typ, _ := r.Tools[0]["type"].(string)
		if family, server := service.BuiltinToolKind(typ); server && family == "web_search" {
			return "claude_code_web_search"
		}
	}
	if len(r.Tools) == 0 && strings.TrimSpace(r.System) == "You are Claude Code, Anthropic's official CLI for Claude." {
		if page, ok := strings.CutPrefix(strings.TrimSpace(r.Text), "Web page content:\n---\n"); ok {
			_, prompt, closed := strings.Cut(page, "\n---\n")
			if closed && strings.Contains(prompt, "\nProvide a concise response based only on the content above. In your response:") {
				return "claude_code_web_fetch"
			}
		}
	}
	return kind
}

// Classify only the last complete review entry, after dispatch. Keep the
// audit label independent of model selection, tool authorization and output.
func nativeReviewSubject(text string) string {
	const closeTag = "</transcript>"
	text = strings.TrimPrefix(text, "user: ")
	if !strings.HasPrefix(text, "<transcript>") {
		return ""
	}
	end := strings.LastIndex(text, closeTag)
	if end < 0 {
		return ""
	}
	history := strings.TrimRight(text[:end], " \r\n\t")
	line := history[strings.LastIndexByte(history, '\n')+1:]
	// Unrecognized, mixed or unusually large records stay unclassified.
	if len(line) == 0 || len(line) > 64<<10 {
		return ""
	}
	var entry map[string]*string
	if json.Unmarshal([]byte(line), &entry) != nil || len(entry) != 1 {
		return ""
	}
	switch {
	case entry["Bash"] != nil:
		return "Bash"
	case entry["Workflow"] != nil:
		return "Workflow"
	case entry["user"] != nil:
		user := *entry["user"]
		if strings.Contains(user, "<subagent_hand_back>") && strings.HasSuffix(user, "</subagent_hand_back>") {
			return "subagent_hand_back"
		}
	}
	return ""
}

// Requests rejected during admission never reach prepareNative. Use the
// already-bound input for logging only. No tool handling, media loading,
// session lookup or copying of conversation history is needed here.
func admissionAudit(body map[string]json.RawMessage, endpoint, model string, stream bool, input any) *repository.APILog {
	var instructions []string
	appendInstruction := func(raw json.RawMessage) {
		text, _ := flattenContent(raw)
		if text = service.NativeSystemInstructions(text, true); text != "" {
			instructions = append(instructions, text)
		}
	}
	switch req := input.(type) {
	case *openAIChatRequest:
		for _, m := range req.Messages {
			if nativeInstructionRole(m.Role) {
				appendInstruction(m.Content)
			} else {
				break
			}
		}
	case *anthropicRequest:
		appendInstruction(req.System)
	case *responsesRequest:
		instructions = append(instructions, service.NativeSystemInstructions(receiptString(req.Instructions), true))
	}
	d := &repository.NativeLogDiagnostics{
		RequestKind: nativeRequestKind(strings.Join(instructions, "\n\n")),
	}
	d.OutputLimit, _ = requestedNativeOutputLimit(body, endpoint)
	// A malformed or conflicting option must not overwrite the actual
	// admission failure or look like an accepted effort.
	if thinking, err := service.ParseThinkingOptions(body, model); err == nil {
		d.Effort, d.EffortField = thinking.Effort, thinking.EffortField
	}
	return &repository.APILog{Model: model, Stream: stream, NativeDiagnostics: d}
}

type nativeCallTrace struct {
	started time.Time
	mu      sync.Mutex
	details repository.NativeLogDiagnostics
}

func (trace *nativeCallTrace) observe(event service.NativeObservation) {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	at := max(1, time.Since(trace.started).Milliseconds())
	switch event.Stage {
	case "client_tool_started":
		// A blocked duplicate or a failed candidate can precede the
		// delivered tool. Do not combine timings from two different calls.
		trace.details.ToolStartMs = at
		trace.details.ToolReceivedMs, trace.details.ToolValidatedMs, trace.details.ToolInputBytes = 0, 0, 0
		return
	case "client_tool_received":
		if trace.details.ToolStartMs > 0 && trace.details.ToolReceivedMs == 0 {
			trace.details.ToolReceivedMs = at
			trace.details.ToolInputBytes = event.ToolInputBytes
		}
		return
	case "client_tool_validated":
		if trace.details.ToolStartMs > 0 && trace.details.ToolValidatedMs == 0 {
			trace.details.ToolValidatedMs = at
		}
		return
	case "buffered_tool_output":
		trace.details.BufferedToolOutput = true
		return
	case "web_tool_observed":
		trace.details.WebToolCalls++
		if trace.details.WebToolCalls > 16 {
			return
		}
	case "web_tool_error":
		trace.details.WebToolErrors++
		if trace.details.WebToolErrors > 16 {
			return
		}
	case "recovery_image_accepted":
		trace.details.AcceptedImages += event.AcceptedImages
		trace.details.AcceptedTextBytes += event.AcceptedTextBytes
	case "recovery_blocked":
		trace.details.RecoveryBlockedReason = event.Reason
	case "recovery_page_accepted":
		// Count every accepted page, including failed candidates, even when
		// the timeline itself has reached its display limit.
		trace.details.RecoveryAcceptedPages++
		trace.details.AcceptedTextBytes += event.AcceptedTextBytes
		trace.details.AcceptedImages += event.AcceptedImages
	}
	if event.WebGeneration != nil {
		trace.details.WebGeneration = event.WebGeneration
		return
	}
	if event.Stage == "upstream_event" {
		if trace.details.FirstEventMs == 0 {
			trace.details.FirstEventMs = at
		}
		return
	}
	if event.RecoveryBytes > 0 {
		trace.details.RecoveryBytes = event.RecoveryBytes
		trace.details.RecoveryMediaBytes = event.RecoveryMediaBytes
		trace.details.RecoveryDecodedBytes = event.RecoveryDecodedBytes
		trace.details.RecoveryImages = event.RecoveryImages
		trace.details.DeferredImages = event.DeferredImages
		trace.details.RecoveryCause = event.RecoveryCause
		trace.details.RecoveryTaskKind = event.RecoveryTaskKind
	}
	const maxMilestones = 192
	if len(trace.details.Timeline) >= maxMilestones {
		switch event.Stage {
		case "quota_observed", "candidate_unverified", "candidate_verified", "recovery_pool_unavailable", "recovery_attempts_exhausted", "recovery_blocked":
			// Drop a repetitive intermediate page event before losing the
			// actual reason or outcome of any candidate.
			for i, item := range trace.details.Timeline {
				if item.Stage == "submitting_record" || item.Stage == "recovery_page_accepted" {
					trace.details.Timeline = slices.Delete(trace.details.Timeline, i, i+1)
					break
				}
			}
		}
	}
	if len(trace.details.Timeline) < maxMilestones {
		trace.details.Timeline = append(trace.details.Timeline, repository.NativeLogMilestone{
			LimitStage: event.LimitStage, LimitSource: event.LimitSource, RetrySeconds: event.RetrySeconds, LimitEvidence: event.LimitEvidence,
			CooldownSource: event.CooldownSource, ThrottleKind: event.ThrottleKind, Concurrent: event.Concurrent,
			Stage: event.Stage, AtMs: at, Attempt: event.Attempt,
			Phase: event.Phase, Reason: event.Reason, Status: event.Status,
			UpstreamError: event.UpstreamError, Validation: slices.Clone(event.Validation), Page: event.Page, Pages: event.Pages,
		})
	}
}

func (trace *nativeCallTrace) snapshot() repository.NativeLogDiagnostics {
	trace.mu.Lock()
	defer trace.mu.Unlock()
	details := trace.details
	details.Timeline = slices.Clone(details.Timeline)
	return details
}

func reportedNativeUsage(usage map[string]json.RawMessage) map[string]int64 {
	var reported map[string]int64
	for _, field := range []string{"input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
		var value *int64
		if raw := usage[field]; len(raw) > 0 && json.Unmarshal(raw, &value) == nil && value != nil && *value >= 0 {
			if reported == nil {
				reported = make(map[string]int64, 4)
			}
			reported[field] = *value
		}
	}
	return reported
}

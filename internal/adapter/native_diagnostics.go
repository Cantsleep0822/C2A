package adapter

import (
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/service"
)

func requestedNativeOutputLimit(body map[string]json.RawMessage, endpoint string) *repository.NativeOutputLimit {
	fields := []string{"max_tokens"}
	switch endpoint {
	case "chat/completions":
		fields = []string{"max_completion_tokens", "max_tokens"}
	case "responses":
		fields = []string{"max_output_tokens"}
	}
	for _, field := range fields {
		var value int
		if json.Unmarshal(body[field], &value) == nil && value > 0 {
			return &repository.NativeOutputLimit{Field: field, Value: value}
		}
	}
	return nil
}

// These signatures only label logs. They are caller-supplied and cannot grant
// permissions or alter the request's routing.
func nativeRequestKind(system string) string {
	const identity = "You are Claude Code, Anthropic's official CLI for Claude."
	system = strings.TrimSpace(system)
	if strings.HasPrefix(system, "You are a security monitor for autonomous AI coding agents.") {
		return "permission_check"
	}
	instructions, ok := strings.CutPrefix(system, identity)
	if !ok {
		return ""
	}
	instructions = strings.TrimSpace(instructions)
	switch {
	case strings.HasPrefix(instructions, "You are naming a coding session so the user can pick it out of a long list of sessions."):
		return "session_title"
	case strings.HasPrefix(instructions, "You are a subagent spawned by a workflow orchestration script."):
		return "workflow_agent"
	default:
		return "claude_code_turn"
	}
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
	case "buffered_tool_output":
		trace.details.BufferedToolOutput = true
		return
	case "web_tool_observed":
		trace.details.WebToolCalls++
		return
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
		trace.details.RecoveryCause = event.RecoveryCause
		trace.details.RecoveryTaskKind = event.RecoveryTaskKind
	}
	const maxMilestones = 192
	if len(trace.details.Timeline) >= maxMilestones {
		switch event.Stage {
		case "candidate_unverified", "candidate_verified", "recovery_pool_unavailable", "recovery_attempts_exhausted", "recovery_blocked":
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

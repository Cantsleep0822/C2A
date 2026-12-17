package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"
)

// The web receiver normally expires after about four minutes. Retain the
// pending identity for late real receipts, but stop its unobserved retries and
// release the account slot once that receiver has had ample time to expire.
const nativePendingQuiesceAfter = 5 * time.Minute

// Called with s.mu held. Network cleanup must not block pool/status requests.
func (m *NativeManager) stopStalePending(s *nativeSession, now time.Time) {
	if !m.recoveryPolicy.enabled || !m.recoveryPolicy.contextRecovery || s.closed || s.closedPending ||
		s.pendingStopInFlight || s.events == nil || len(s.pending) != 1 || now.Sub(s.last) < nativePendingQuiesceAfter {
		return
	}
	if now.Before(s.nextPendingProbe) {
		return
	}
	call, recorded := s.pendingCalls[s.lastClientCall]
	if !recorded || !s.pending[call.ID] {
		return // Without the original arguments the snapshot cannot prove a timeout.
	}
	if _, ok := s.backend.(nativeSnapshotReader); !ok {
		return
	}
	aborter, ok := s.backend.(nativeCompletionAborter)
	if !ok {
		return
	}
	s.pendingStopInFlight = true
	s.nextPendingProbe = now.Add(time.Minute)
	m.cleanup.Add(1)
	go func() {
		defer m.cleanup.Done()
		s.mu.Lock()
		defer s.mu.Unlock()
		defer func() { s.pendingStopInFlight = false }()
		if s.closed || s.closedPending || !s.pending[call.ID] || len(s.pending) != 1 || time.Since(s.last) < nativePendingQuiesceAfter {
			return
		}
		// Read-only evidence and the stop each have their own bounded budget.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		snapshot, snapshotErr := readNativeRecoverySnapshot(ctx, s)
		cancel()
		if snapshotErr != nil {
			return
		}
		_, reason := s.verifyToolTimeout(snapshot, call)
		switch reason {
		case nativeTimeoutSourceActive:
			ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			err := aborter.Abort(ctx)
			cancel()
			if err != nil {
				slog.Warn("[native] stale tool wait stop unconfirmed", "session", s.id)
				return
			}
		case "", nativeTimeoutTerminalOutput:
			// The saved branch proves that the original receiver expired and
			// the generation ended. Preserve any final text for late receipt
			// verification, without reserving a live slot or aborting it again.
		default:
			return
		}
		preserveNativeSource(s.backend)
		s.closedPending = true
		s.closeStream()
		m.releaseCompletion(s)
		slog.Info("[native] released expired receiver; awaiting real tool receipt", "session", s.id)
	}()
}

// Serve only an immutable response whose exact calls still await their first
// receipt. Holding the session lock across delivery prevents a concurrent
// continuation from consuming those calls halfway through the replay.
func (m *NativeManager) ReplayPendingTurn(owner string, turn NativeTurn, firstDelivery bool, deliver func() bool) bool {
	m.mu.Lock()
	s := m.sessions[turn.SessionID]
	m.mu.Unlock()
	if s == nil || s.owner != owner || !s.mu.TryLock() {
		return false
	}
	defer s.mu.Unlock()
	// A first delivery has been withheld by the stream and can only be
	// claimed once by its matching JSON waiter. Minimal tool-result requests
	// can identify the CLI by header alone. Re-delivery still requires the
	// registered Claude Code contract and a confirmed read-only tool.
	if s.closed || s.closedPending || s.quotaFailure != nil || turn.StopReason != "tool_use" || len(s.pending) == 0 || (!firstDelivery && !IsClaudeCodeInstructions(s.system)) {
		return false
	}
	count := 0
	for _, block := range turn.Blocks {
		if block.Type != "tool_use" || block.WebInternal || block.ToolBlocked {
			continue
		}
		call, exists := s.pendingCalls[block.ID]
		// Only a response held back from the original stream is eligible
		// for first delivery. Replays after publication are read-only.
		if !exists || (!firstDelivery && !s.transportReplayRead(call)) {
			return false
		}
		if !s.pending[block.ID] || call.Freeform || call.Name != block.Name || !sameNativeRawJSON(call.Input, block.Input) {
			return false
		}
		count++
	}
	if count != len(s.pending) {
		return false
	}
	return deliver()
}

// MayReplayPendingRead is a cheap prefilter for the transport replay cache.
// Delivery still checks the owner, live session, pending IDs, input and schema.
func (turn NativeTurn) MayReplayPendingRead() bool {
	if turn.StopReason != "tool_use" {
		return false
	}
	found := false
	for _, block := range turn.Blocks {
		if block.Type != "tool_use" || block.WebInternal {
			continue
		}
		if block.ToolBlocked || !block.transportReadCandidate() {
			return false
		}
		found = true
	}
	return found
}

func (block NativeBlock) transportReadCandidate() bool {
	return !block.Freeform && (block.Name == "Read" || block.Name == "Glob" || block.Name == "Grep")
}

func (s *nativeSession) transportReplayRead(block NativeBlock) bool {
	if !block.transportReadCandidate() || s.managed[block.Name] != nil {
		return false
	}
	if block.Name == "Read" {
		return s.claudeCodeReplayTool(block) && claudeCodeReadArguments(block.Input)
	}
	allowed := map[string]string{"pattern": "string", "path": "string"}
	if block.Name == "Grep" {
		for _, key := range []string{"glob", "output_mode", "type"} {
			allowed[key] = "string"
		}
		for _, key := range []string{"-A", "-B", "-C", "context", "head_limit", "offset"} {
			allowed[key] = "number"
		}
		for _, key := range []string{"-n", "-i", "-o", "multiline"} {
			allowed[key] = "boolean"
		}
	}
	for _, tool := range s.tools {
		if tool["name"] != block.Name {
			continue
		}
		schema, _ := tool["input_schema"].(map[string]any)
		if schema["type"] != "object" || schema["additionalProperties"] != false || !sameJSON(schema["required"], []string{"pattern"}) {
			return false
		}
		properties, _ := schema["properties"].(map[string]any)
		if properties["pattern"] == nil {
			return false
		}
		for key, value := range properties {
			property, _ := value.(map[string]any)
			kind, _ := property["type"].(string)
			if allowed[key] == "" || (kind != allowed[key] && !(allowed[key] == "number" && kind == "integer")) {
				return false
			}
		}
		var args map[string]any
		if json.Unmarshal(block.Input, &args) != nil || args == nil {
			return false
		}
		for key, value := range args {
			if properties[key] == nil {
				return false
			}
			switch allowed[key] {
			case "string":
				if _, ok := value.(string); !ok {
					return false
				}
			case "number":
				if _, ok := value.(float64); !ok {
					return false
				}
			case "boolean":
				if _, ok := value.(bool); !ok {
					return false
				}
			default:
				return false
			}
		}
		_, ok := args["pattern"].(string)
		return ok
	}
	return false
}

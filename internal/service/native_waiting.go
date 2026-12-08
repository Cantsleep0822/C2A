package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"time"
)

// The web receiver normally expires after about four minutes. Retain the
// pending identity for late real receipts, but stop its unobserved retries and
// release the account slot once that receiver has had ample time to expire.
const nativePendingQuiesceAfter = 5 * time.Minute

// Called with s.mu held. Network cleanup must not block pool/status requests.
func (m *NativeManager) stopStalePending(s *nativeSession, now time.Time) {
	if !m.forkPolicy.enabled || !m.forkPolicy.contextRecovery || s.closed || s.closedPending ||
		s.pendingStopInFlight || s.events == nil || len(s.pending) == 0 || now.Sub(s.last) < nativePendingQuiesceAfter {
		return
	}
	if now.Before(s.nextPendingProbe) {
		return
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
	// The snapshot is read-only and can be slow. Don't hold the live session's
	// lock across that GET: a real receipt may arrive while it is in progress.
	probe := &nativeSession{backend: s.backend, parent: s.parent, parentKnown: s.parentKnown,
		pending: maps.Clone(s.pending), pendingCalls: maps.Clone(s.pendingCalls)}
	last := s.last
	m.cleanup.Add(1)
	go func() {
		defer m.cleanup.Done()
		// Read-only evidence and the stop each have their own bounded budget.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		snapshot, snapshotErr := readNativeRecoverySnapshot(ctx, probe)
		cancel()
		s.mu.Lock()
		defer s.mu.Unlock()
		defer func() { s.pendingStopInFlight = false }()
		if s.closed || s.closedPending || s.backend != probe.backend || s.parent != probe.parent ||
			!s.last.Equal(last) || len(s.pending) == 0 || time.Since(s.last) < nativePendingQuiesceAfter {
			return
		}
		if snapshotErr != nil {
			slog.Warn("[native] stale receiver snapshot unconfirmed", "session", s.id, "reason", snapshotErr.Error())
			return
		}
		if !probe.pendingReceiverTimedOut(snapshot) {
			return
		}
		ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
		err := aborter.Abort(ctx)
		cancel()
		if err != nil {
			slog.Warn("[native] stale tool wait stop unconfirmed", "session", s.id)
			return
		}
		preserveNativeSource(s.backend)
		s.closedPending = true
		s.closeStream()
		m.releaseCompletion(s)
		slog.Info("[native] stopped stale receiver; awaiting real tool receipt", "session", s.id)
	}()
}

func (s *nativeSession) pendingReceiverTimedOut(snapshot *nativeForkSnapshot) bool {
	branch, err := nativeForkBranch(snapshot, s.parent)
	if err != nil || len(s.pending) != 1 {
		return false
	}
	var blocks []NativeBlock
	if json.Unmarshal(branch[len(branch)-1].Fields["content"], &blocks) != nil {
		return false
	}
	matched := ""
	for _, block := range blocks {
		if call, ok := s.pendingCalls[block.ID]; ok && block.Type == "tool_use" &&
			block.Name == call.Name && block.Field("tool_origin") != "first_party" && sameNativeRawJSON(block.Input, call.Input) {
			if matched != "" {
				return false
			}
			matched = call.ID
		}
		if matched != "" && block.Type == "tool_result" && block.Field("tool_use_id") == matched {
			meta, _ := block.Field("meta").(map[string]any)
			return block.Field("is_error") == true && meta["error_type"] == "client_tool_timeout"
		}
	}
	return false
}

// Serve only an immutable response whose exact calls still await their first
// receipt. Holding the session lock across delivery prevents a concurrent
// continuation from consuming those calls halfway through the replay.
func (m *NativeManager) ReplayPendingTurn(owner string, turn NativeTurn, deliver func()) bool {
	m.mu.Lock()
	s := m.sessions[turn.SessionID]
	m.mu.Unlock()
	if s == nil || s.owner != owner || !s.mu.TryLock() {
		return false
	}
	defer s.mu.Unlock()
	if s.closed || turn.StopReason != "tool_use" || len(s.pending) == 0 || !IsClaudeCodeInstructions(s.system) {
		return false
	}
	count := 0
	for _, block := range turn.Blocks {
		if block.Type != "tool_use" || block.WebInternal || block.ToolBlocked {
			continue
		}
		call, exists := s.pendingCalls[block.ID]
		// A missing receipt cannot prove a side-effecting client action never
		// ran. Automatic transport recovery is restricted to read-only calls.
		if !exists || !s.transportReplayRead(call) {
			return false
		}
		if !s.pending[block.ID] || !exists || call.Name != block.Name || !sameNativeRawJSON(call.Input, block.Input) {
			return false
		}
		count++
	}
	if count != len(s.pending) {
		return false
	}
	deliver()
	return true
}

func (s *nativeSession) transportReplayRead(block NativeBlock) bool {
	if block.Name == "Read" {
		return s.claudeCodeReplayTool(block) && claudeCodeReadArguments(block.Input)
	}
	if block.Freeform || s.managed[block.Name] != nil || (block.Name != "Glob" && block.Name != "Grep") {
		return false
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
		if descriptor, ok := tool["custom"].(map[string]any); schema == nil && ok {
			schema, _ = descriptor["input_schema"].(map[string]any)
		}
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

package service

import (
	"context"
	"encoding/json"
)

// This is a web placeholder, not an alias for a client tool. Respond only to
// its empty, non-first-party form, and never execute or guess a replacement.
func (s *nativeSession) unavailableTool(block NativeBlock) bool {
	if block.Type != "tool_use" || block.Name != "unavailable_tool" || block.Field("tool_origin") != nil {
		return false
	}
	for _, tool := range s.tools {
		if tool["name"] == block.Name {
			return false // A caller's explicitly registered tool owns its name.
		}
	}
	return true
}

func (s *nativeSession) correctUnavailableTool(ctx context.Context, block NativeBlock, turnCount int, observe NativeObserver) error {
	var args map[string]json.RawMessage
	if json.Unmarshal(block.Input, &args) != nil || args == nil || len(args) != 0 || turnCount > 2 || s.toolCorrections >= 8 {
		return nativeProtocolError("unavailable_tool correction limit or input violated")
	}
	s.toolCorrections++
	message := "Tool unavailable. Nothing ran. Choose an exact registered tool name."
	if s.quotaContextReader != nil && !s.quotaContextReader.receiptAccepted {
		message += " Read all read_recovery_record pages before taking any task action."
	}
	observe.record(NativeObservation{Stage: "unavailable_tool_corrected"})
	return s.backend.Submit(ctx, NativeResult{ID: block.ID, IsError: true, Content: message})
}

// A new tool ID can repeat an action that already has a verified client
// receipt. Acknowledge the suppressed call on the same receiver without
// sending that ID to Claude Code or reusing an old result as a new one.
func (s *nativeSession) correctDuplicateBash(ctx context.Context, block NativeBlock, observe NativeObserver) (bool, error) {
	reader := s.quotaContextReader
	if reader == nil || !reader.receiptAccepted || s.toolCorrections >= 8 ||
		block.Name != "Bash" || !s.claudeCodeReplayTool(block) {
		return false, nil
	}
	action, ok := nativeToolActionFingerprint(block.Name, block.Input, true)
	if !ok {
		return false, nil
	}
	for _, receipt := range reader.sourceReceipts {
		call := receipt.ToolCall
		if call == nil || call.Type != block.Type || call.Name != block.Name || receipt.ID == block.ID ||
			receipt.Source.Delivery != nativeReceiptAccepted {
			continue
		}
		old, valid := nativeToolActionFingerprint(call.Name, call.Input, true)
		if !valid || old != action {
			continue
		}
		s.toolCorrections++
		observe.record(NativeObservation{Stage: "duplicate_tool_not_executed", Reason: "Bash"})
		result := NativeResult{ID: block.ID, IsError: true, Content: "Duplicate Bash call blocked. Nothing ran. Honor the earlier result, including denials or errors."}
		// Never store a gateway refusal as if the caller had run the command.
		return true, s.backend.Submit(ctx, result)
	}
	return false, nil
}

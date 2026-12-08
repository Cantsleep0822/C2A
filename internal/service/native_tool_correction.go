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
	message := "unavailable_tool is an unavailable placeholder. No client action was executed. Choose an exact registered client-tool name; do not infer that any requested action succeeded."
	if s.quotaContextReader != nil && !s.quotaContextReader.receiptAccepted {
		message += " Read all read_recovery_record pages before taking any task action."
	}
	observe.record(NativeObservation{Stage: "unavailable_tool_corrected"})
	return s.backend.Submit(ctx, NativeResult{ID: block.ID, IsError: true, Content: message})
}

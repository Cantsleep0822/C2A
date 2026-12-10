package service

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

const nativeRecoveryWebToolBlocked = "native_recovery_web_tool_blocked"

// Continue once if the scoped stop left the last accepted client receipt
// intact and the source contains no web action or extra answer after it.
func (s *nativeSession) prepareRecoveryAfterBlockedWebTool(ctx context.Context, out NativeTurn) string {
	aborter, canStop := s.backend.(nativeCompletionAborter)
	if !canStop || !s.parentKnown || s.quotaContextReader != nil || len(s.pending) != 0 ||
		len(s.serverPending) != 0 || len(s.receipts) == 0 || len(out.Blocks) == 0 ||
		nativeHasContainer(s.metadata["container"]) {
		return "web_tool_execution_unverified"
	}
	blocked := out.Blocks[len(out.Blocks)-1]
	receipt := s.receipts[len(s.receipts)-1]
	delivery := receipt.Source
	if receipt.Candidate != nil {
		delivery = *receipt.Candidate
	}
	if !blocked.ToolBlocked || blocked.ID == "" || receipt.ID != s.lastClientCall || receipt.ToolCall == nil ||
		receipt.ToolCall.Type != "tool_use" || delivery.Delivery != nativeReceiptAccepted ||
		delivery.Account != s.account || delivery.ConversationID != s.conversationID() {
		return "web_tool_execution_unverified"
	}
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	preserveNativeSource(s.backend)
	if err := aborter.Abort(probe); err != nil {
		return "source_stop_unconfirmed"
	}
	s.closeStream()
	var text strings.Builder
	for _, block := range out.Blocks[:len(out.Blocks)-1] {
		if block.Type == "text" && !block.WebInternal {
			text.WriteString(block.Text)
		}
	}
	for attempt := 0; ; attempt++ {
		snapshot, err := readNativeRecoverySnapshot(probe, s)
		if err != nil {
			return err.Error()
		}
		reason := verifyBlockedWebToolSnapshot(snapshot, s.parent, receipt, blocked.ID, text.String())
		if reason == "" {
			s.retriedRecoveryWebTool = true
			if s.contextToolIDs == nil {
				s.contextToolIDs = map[string]struct{}{}
			}
			s.contextToolIDs[blocked.ID] = struct{}{}
			return ""
		}
		if reason != "web_tool_stop_pending" || attempt == 2 {
			return reason
		}
		select {
		case <-probe.Done():
			return "source_stop_unconfirmed"
		case <-time.After(time.Duration(attempt+1) * 150 * time.Millisecond):
		}
	}
}

func verifyBlockedWebToolSnapshot(snapshot *nativeForkSnapshot, parent string, receipt nativeRecoveryReceipt, blockedID, text string) string {
	if snapshot.Upgraded || nativeHasContainer(snapshot.Project) && string(snapshot.Project) != `""` {
		return "source_state_not_portable"
	}
	branch, err := nativeForkBranch(snapshot, parent)
	if err != nil {
		return "source_history_incomplete"
	}
	last := branch[len(branch)-1]
	var sender, stop string
	_ = json.Unmarshal(last.Fields["sender"], &sender)
	_ = json.Unmarshal(last.Fields["stop_reason"], &stop)
	var blocks []NativeBlock
	if sender != "assistant" || json.Unmarshal(last.Fields["content"], &blocks) != nil {
		return "source_history_incomplete"
	}
	call := *receipt.ToolCall
	sawCall, sawResult := false, false
	for _, block := range blocks {
		switch {
		case block.ID == blockedID || block.Field("tool_use_id") == blockedID:
			return "web_tool_execution_unverified"
		case block.ID == call.ID:
			if sawCall || block.Type != call.Type || block.Name != call.Name ||
				block.Field("tool_origin") == "first_party" || !sameNativeRawJSON(block.Input, call.Input) {
				return "web_tool_execution_unverified"
			}
			sawCall = true
		case block.Field("tool_use_id") == call.ID:
			isError, _ := block.Field("is_error").(bool)
			if !sawCall || sawResult || block.Type != "tool_result" || block.Field("tool_origin") == "first_party" ||
				(block.Name != "" && block.Name != call.Name) || isError != receipt.IsError ||
				len(block.Extra["content"]) == 0 || nativeWebIncomplete(block) || nativeClientToolTimedOut(call, block) {
				return "web_tool_execution_unverified"
			}
			sawResult = true
		case sawCall:
			switch block.Type {
			case "thinking", "redacted_thinking":
			case "text":
				if !sawResult || !strings.HasPrefix(text, block.Text) {
					return "web_tool_execution_unverified"
				}
				text = text[len(block.Text):]
			default:
				return "web_tool_execution_unverified"
			}
		}
	}
	if !sawResult || text != "" {
		return "web_tool_execution_unverified"
	}
	switch stop {
	case "user_canceled":
		return ""
	case "", "tool_use", "pause_turn":
		return "web_tool_stop_pending"
	default:
		return "source_stop_unconfirmed"
	}
}

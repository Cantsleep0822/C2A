package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"claude2api/internal/repository"
)

// Keep only the current completion's real receipts. Never regenerate a tool
// result or coerce it into a user message. The bounded copy is not a replay.
func (s *nativeSession) keepReceipt(result NativeResult) {
	if s.receiptsTruncated {
		return
	}
	size := nativeReceiptSize(result.Content, 0) + len(result.ID) + 64
	if s.receiptBytes+size > 4<<20 || len(s.receipts) >= 128 {
		s.receiptsTruncated = true
		return
	}
	// Request content is immutable once validated. Retain its existing value;
	// no duplicate serialization, database write or upstream read on success.
	s.receipts = append(s.receipts, result)
	s.receiptBytes += size
}

func nativeReceiptSize(v any, depth int) int {
	if depth > 64 {
		return 8 << 20
	}
	n := 32
	switch x := v.(type) {
	case string:
		return len(x) + 16
	case json.Number:
		return len(x) + 16
	case json.RawMessage:
		return len(x) + 16
	case []byte:
		return len(x) + 16
	case []any:
		for _, item := range x {
			n += nativeReceiptSize(item, depth+1)
			if n > 4<<20 {
				return n
			}
		}
	case map[string]any:
		for k, item := range x {
			n += len(k) + nativeReceiptSize(item, depth+1)
			if n > 4<<20 {
				return n
			}
		}
	case []map[string]any:
		for _, item := range x {
			n += nativeReceiptSize(item, depth+1)
			if n > 4<<20 {
				return n
			}
		}
	case bool, float64, nil:
	default:
		return 8 << 20
	}
	return n
}

func (m *NativeManager) retainQuotaRecovery(s *nativeSession, r NativeRequest, cause *NativeError, blocks ...NativeBlock) {
	if m.forkBackend == nil || !m.forkPolicy.enabled {
		return
	}
	preserveNativeSource(s.backend)
	data, err := json.Marshal(map[string]any{
		"receipts": s.receipts, "receipts_truncated": s.receiptsTruncated,
		"original_request_base64": []byte(s.recoveryRequest), "original_request_omitted": s.recoveryRequestOmitted,
		"observed_output_blocks_may_be_incomplete": blocks,
		"pending_tool_ids":                         s.pending, "pending_tool_calls": s.pendingCalls, "tools": s.tools,
		"system": s.system, "thinking": s.thinking, "delivery": "unknown_verify_upstream_before_resubmit",
		"automatically_replayable": false,
	})
	if err != nil || len(data) > 16<<20 {
		slog.Warn("[native] quota recovery evidence exceeded its bound", "session", s.id)
		return
	}
	conversation := s.recoveryConversation
	if conversation == "" {
		conversation = s.conversationID()
	}
	state := &repository.NativeRecovery{SessionID: s.id, Owner: s.owner, Account: s.account, ConversationID: conversation, ParentID: s.parent, Model: s.model, Reason: cause.Code, Payload: data, ExpiresAt: time.Now().UTC().Add(24 * time.Hour)}
	// One write only on failure, with a strict deadline. Await it so shutdown
	// cannot discard the only retained copy of a delivered local tool result.
	if err = repository.SaveNativeRecovery(context.Background(), state); err != nil {
		slog.Warn("[native] quota recovery could not be persisted", "session", s.id)
		cause.Message += "; recovery evidence could not be persisted"
	} else {
		cause.Message += "; original conversation and recovery evidence retained for 24 hours"
	}
}

// Expiry is also called by unrelated successful requests. Snapshot references
// under the session lock and perform failure-only persistence off that path.
func (m *NativeManager) queueQuotaRecovery(s *nativeSession, cause *NativeError) {
	if m.forkBackend == nil || !m.forkPolicy.enabled {
		return
	}
	preserveNativeSource(s.backend)
	copy := &nativeSession{id: s.id, owner: s.owner, account: s.account, model: s.model, parent: s.parent, system: s.system, thinking: s.thinking, recoveryConversation: s.conversationID(), tools: s.tools, receipts: append([]NativeResult(nil), s.receipts...), receiptsTruncated: s.receiptsTruncated, recoveryRequest: s.recoveryRequest, recoveryRequestOmitted: s.recoveryRequestOmitted, pending: map[string]bool{}, pendingCalls: map[string]NativeBlock{}}
	for id, value := range s.pending {
		copy.pending[id] = value
	}
	for id, value := range s.pendingCalls {
		copy.pendingCalls[id] = value
	}
	failure := *cause
	m.cleanup.Add(1)
	go func() { defer m.cleanup.Done(); m.retainQuotaRecovery(copy, NativeRequest{}, &failure) }()
}

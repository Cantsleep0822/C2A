package service

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"time"

	"claude2api/internal/repository"
)

const (
	nativeQuotaBeforeGeneration      = "before_generation"
	nativeQuotaDuringGeneration      = "during_generation"
	nativeQuotaAwaitingToolResult    = "awaiting_tool_result"
	nativeQuotaToolResultUnconfirmed = "tool_result_unconfirmed"
	nativeQuotaAfterToolResult       = "after_tool_result_accepted"
)

const (
	nativeReceiptNotSubmitted = "not_submitted"
	nativeReceiptUnconfirmed  = "unconfirmed"
	nativeReceiptAccepted     = "accepted"
	// The source snapshot proved that the receiver expired before this real
	// client result arrived. It was NOT accepted there and must not be resent.
	nativeReceiptExpired          = "receiver_expired"
	nativeContinuationOutputLimit = "after_output_limit"
	nativeContinuationToolTimeout = "after_tool_timeout"
)

type nativeReceiptDelivery struct {
	Account        string `json:"account"`
	ConversationID string `json:"conversation_id"`
	Delivery       string `json:"delivery"`
}

type nativeRecoveryReceipt struct {
	NativeResult
	Source    nativeReceiptDelivery  `json:"source_delivery"`
	Candidate *nativeReceiptDelivery `json:"candidate_delivery,omitempty"`
	ToolCall  *NativeBlock           `json:"tool_call,omitempty"`
}

// Keep only the current completion's real receipts. Never regenerate a tool
// result or coerce it into a user message. The bounded copy is not a replay.
func (s *nativeSession) keepReceipt(result NativeResult, delivery string, call NativeBlock) {
	if s.receiptsTruncated {
		return
	}
	conversation := s.conversationID()
	size := nativeReceiptSize(result.Content, 0) + len(result.ID) + 2*(len(s.account)+len(conversation)) + 256
	if s.receiptBytes+size > nativeRecoveryReceiptLimit || len(s.receipts) >= nativePendingToolHistoryLimit {
		s.receiptsTruncated = true
		return
	}
	// Request content is immutable once validated. Retain its existing value;
	// no duplicate serialization, database write or upstream read on success.
	entry := nativeRecoveryReceipt{
		NativeResult: result,
		Source:       nativeReceiptDelivery{Account: s.account, ConversationID: conversation, Delivery: delivery},
	}
	if call.ID == result.ID && call.Name != "" && len(call.Input) > 0 {
		callBytes := len(call.Input) + len(call.ID) + len(call.Name) + len(call.Type) + len(call.Text) + len(call.Thinking) + len(call.Signature) + 128
		for key, value := range call.Extra {
			callBytes += len(key) + len(value) + 16
		}
		if s.receiptToolBytes+callBytes <= 2<<20 {
			// Late display updates can still modify Extra on a completed block.
			call.Extra = maps.Clone(call.Extra)
			entry.ToolCall = &call
			s.receiptToolBytes += callBytes
		}
	}
	s.receipts = append(s.receipts, entry)
	s.receiptBytes += size
}

func (s *nativeSession) keepCandidateReceipt(id string, delivery *nativeReceiptDelivery) {
	if last := len(s.receipts) - 1; last >= 0 && s.receipts[last].ID == id {
		s.receipts[last].Candidate = delivery
	}
}

func (m *NativeManager) submitNativeReceipt(ctx context.Context, s *nativeSession, result NativeResult, call NativeBlock) error {
	err := s.backend.Submit(ctx, result)
	if m.forkBackend != nil && m.forkPolicy.enabled {
		delivery := nativeReceiptUnconfirmed
		if err == nil {
			delivery = nativeReceiptAccepted
		}
		s.keepReceipt(result, delivery, call)
	}
	return err
}

func nativeReceiptSize(v any, depth int) int {
	if depth > 64 {
		return nativeRecoveryReceiptLimit + 1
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
			if n > nativeRecoveryReceiptLimit {
				return n
			}
		}
	case map[string]any:
		for k, item := range x {
			n += len(k) + nativeReceiptSize(item, depth+1)
			if n > nativeRecoveryReceiptLimit {
				return n
			}
		}
	case []map[string]any:
		for _, item := range x {
			n += nativeReceiptSize(item, depth+1)
			if n > nativeRecoveryReceiptLimit {
				return n
			}
		}
	case bool, float64, nil:
	default:
		return nativeRecoveryReceiptLimit + 1
	}
	return n
}

func (m *NativeManager) retainQuotaRecovery(s *nativeSession, sessionID string, cause *NativeError, blocks ...NativeBlock) {
	if m.forkBackend == nil || !m.forkPolicy.enabled {
		return
	}
	preserveNativeSource(s.backend)
	delivery := "unknown_verify_upstream_before_resubmit"
	phase := cause.QuotaPhase
	if cause.ContinuationPhase != "" {
		phase = cause.ContinuationPhase
	}
	if phase == nativeQuotaAfterToolResult {
		delivery = nativeReceiptAccepted
	} else if phase == nativeQuotaDuringGeneration && len(s.receipts) == 0 {
		delivery = "not_applicable"
	}
	requestJSON, requestErr := s.recoveryRequestJSON()
	evidence := map[string]any{
		"receipts": s.receipts, "receipts_truncated": s.receiptsTruncated,
		"source_web_tools": s.webHistory, "source_web_sandbox_transferred": false,
		"original_request": requestJSON, "original_request_omitted": requestErr != nil,
		"verified_source_messages":                        s.recoveryHistory,
		"expired_receiver_tail_never_delivered_to_client": s.timeoutHistory,
		"recovery_blocked_reason":                         cause.RecoveryBlockedReason,
		"observed_output_blocks_may_be_incomplete":        blocks,
		"pending_tool_ids":                                s.pending, "pending_tool_calls": s.pendingCalls, "tools": s.tools,
		"system": s.system, "thinking": s.thinking, "delivery": delivery, "quota_phase": cause.QuotaPhase,
		"automatically_replayable": false,
	}
	if cause.ContinuationPhase != "" {
		evidence["continuation_phase"] = cause.ContinuationPhase
	}
	if !cause.QuotaRetryAt.IsZero() {
		evidence["quota_retry_at"] = cause.QuotaRetryAt.UTC().Format(time.RFC3339)
	}
	if cause.candidateReceipt != nil {
		evidence["candidate_tool_result"] = cause.candidateReceipt
	}
	// Version 2 keeps binary media once, with references in both the immutable
	// request and receipts. This avoids base64-encoding the entire JSON again.
	media := &nativeRecoveryMedia{}
	compact, compactErr := media.extract(evidence)
	if compactErr == nil {
		evidence = map[string]any{"version": 2, "record": compact, "media": media.blocks}
	}
	data, err := json.Marshal(evidence)
	if compactErr != nil && err == nil && len(data) > 16<<20 && s.receiptToolBytes > 0 {
		// Preserve original receipts first when optional call metadata does not fit.
		receipts := append([]nativeRecoveryReceipt(nil), s.receipts...)
		for i := range receipts {
			receipts[i].ToolCall = nil
		}
		evidence["receipts"] = receipts
		evidence["receipt_tool_calls_omitted"] = true
		data, err = json.Marshal(evidence)
	}
	if err != nil || len(data) > 16<<20 {
		slog.Warn("[native] quota recovery evidence exceeded its bound", "session", s.id)
		cause.Message += "; recovery evidence exceeded its storage limit"
		return
	}
	conversation := s.recoveryConversation
	if conversation == "" {
		conversation = s.conversationID()
	}
	state := &repository.NativeRecovery{SessionID: sessionID, Owner: s.owner, Account: s.account, ConversationID: conversation, ParentID: s.parent, Model: s.model, Reason: cause.Code, Payload: data, ExpiresAt: time.Now().UTC().Add(24 * time.Hour)}
	// One write only on failure, with a strict deadline. Await it so shutdown
	// cannot discard the only retained copy of a delivered local tool result.
	if err = repository.SaveNativeRecovery(context.Background(), state); err != nil {
		slog.Warn("[native] quota recovery could not be persisted", "session", s.id)
		cause.Message += "; recovery evidence could not be persisted"
	} else {
		cause.Message += "; original conversation retained and recovery evidence saved for 24 hours"
	}
}

// Expiry is also called by unrelated successful requests. Snapshot references
// under the session lock and perform failure-only persistence off that path.
func (m *NativeManager) queueQuotaRecovery(s *nativeSession, cause *NativeError) {
	if m.forkBackend == nil || !m.forkPolicy.enabled {
		return
	}
	preserveNativeSource(s.backend)
	copy := &nativeSession{id: s.id, owner: s.owner, account: s.account, model: s.model, parent: s.parent, system: s.system, thinking: s.thinking, recoveryConversation: s.conversationID(), tools: s.tools, receipts: append([]nativeRecoveryReceipt(nil), s.receipts...), receiptsTruncated: s.receiptsTruncated, receiptToolBytes: s.receiptToolBytes, recoveryRequest: s.recoveryRequest, recoveryRequestOmitted: s.recoveryRequestOmitted, pending: map[string]bool{}, pendingCalls: map[string]NativeBlock{}}
	for id, value := range s.pending {
		copy.pending[id] = value
	}
	copy.webHistory = s.webHistory
	copy.recoveryHistory = s.recoveryHistory
	copy.recoveryRequestPacked = s.recoveryRequestPacked
	copy.timeoutHistory = append([]NativeBlock(nil), s.timeoutHistory...)
	copy.webHistory.Records = append([]nativeWebToolRecord(nil), s.webHistory.Records...)
	for id, value := range s.pendingCalls {
		copy.pendingCalls[id] = value
	}
	failure := *cause
	m.cleanup.Add(1)
	go func() { defer m.cleanup.Done(); m.retainQuotaRecovery(copy, copy.id, &failure) }()
}

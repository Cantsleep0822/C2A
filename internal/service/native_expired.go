package service

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"claude2api/internal/repository"
)

type nativeSnapshotReader interface {
	forkSnapshot(context.Context) (*nativeForkSnapshot, error)
}

func readNativeRecoverySnapshot(ctx context.Context, s *nativeSession) (*nativeForkSnapshot, error) {
	reader, ok := s.backend.(nativeSnapshotReader)
	if !ok || !s.parentKnown {
		return nil, errors.New("source_snapshot_unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	snapshot, err := reader.forkSnapshot(ctx)
	if err != nil || ctx.Err() != nil || snapshot == nil || snapshot.ID != s.conversationID() {
		return nil, errors.New("source_snapshot_unavailable")
	}
	if snapshot.Leaf != "" && snapshot.Leaf != s.parent {
		return nil, errors.New("source_branch_advanced")
	}
	// Some snapshots omit the selected leaf. Never recover an old parent that
	// already has a successor, even if no current_leaf field was returned.
	for _, raw := range snapshot.Messages {
		var message struct {
			Parent string `json:"parent_message_uuid"`
		}
		if json.Unmarshal(raw, &message) != nil {
			return nil, errors.New("source_history_incomplete")
		}
		if message.Parent == s.parent {
			return nil, errors.New("source_branch_advanced")
		}
	}
	return snapshot, nil
}

// A 404 alone never authorizes resubmission. Match the exact original call and
// the source's terminal synthetic timeout, with no subsequent tool or answer.
func verifyNativeToolTimeout(snapshot *nativeForkSnapshot, parent string, call NativeBlock) bool {
	branch, err := nativeForkBranch(snapshot, parent)
	if err != nil {
		return false
	}
	last := branch[len(branch)-1]
	var sender, stop string
	_ = json.Unmarshal(last.Fields["sender"], &sender)
	_ = json.Unmarshal(last.Fields["stop_reason"], &stop)
	var content []NativeBlock
	if sender != "assistant" || stop != "user_canceled" || json.Unmarshal(last.Fields["content"], &content) != nil || len(content) < 2 {
		return false
	}
	result := content[len(content)-1]
	meta, _ := result.Field("meta").(map[string]any)
	if result.Type != "tool_result" || result.Field("tool_use_id") != call.ID || result.Field("is_error") != true || meta["error_type"] != "client_tool_timeout" {
		return false
	}
	matched := false
	for _, block := range content[:len(content)-1] {
		if block.ID == call.ID {
			if matched || block.Type != "tool_use" || block.Name != call.Name || !sameNativeRawJSON(block.Input, call.Input) {
				return false
			}
			matched = true
		} else if block.Field("tool_use_id") == call.ID || matched && (block.Type != "thinking" && block.Type != "redacted_thinking") {
			return false
		}
	}
	return matched
}

func (m *NativeManager) recoverExpiredNativeResult(ctx context.Context, s *nativeSession, r NativeRequest, original NativeTurn, failure *NativeError, emit func(NativeEvent)) (NativeTurn, error) {
	if !m.forkPolicy.enabled || !m.forkPolicy.contextRecovery || r.CloseAfterTurn || len(r.Results) != 1 || len(s.pending) != 1 {
		return original, failure
	}
	id := r.Results[0].ID
	snapshot, err := readNativeRecoverySnapshot(ctx, s)
	if err != nil || !verifyNativeToolTimeout(snapshot, s.parent, s.pendingCalls[id]) {
		blockQuotaContext(failure, r.Observe, "tool_timeout_unverified")
		return original, failure
	}
	last := len(s.receipts) - 1
	if last < 0 || s.receipts[last].ID != id || (s.receipts[last].Source.Delivery != nativeReceiptUnconfirmed && s.receipts[last].Source.Delivery != nativeReceiptNotSubmitted) || s.receipts[last].Candidate != nil {
		blockQuotaContext(failure, r.Observe, "receipt_delivery_unconfirmed")
		return original, failure
	}
	s.receipts[last].Source.Delivery = nativeReceiptExpired
	delete(s.pending, id)
	delete(s.pendingCalls, id)
	s.closeStream()
	cause := &NativeError{Status: 404, Code: "upstream_client_tool_timeout", NoRetry: true,
		ContinuationPhase: nativeContinuationToolTimeout,
		Message:           "The upstream snapshot confirms that its client-tool receiver timed out before this real result arrived. The completed local action will not be executed or submitted to that receiver again"}
	r.Observe.record(NativeObservation{Stage: "tool_timeout_verified"})
	out, resumed := m.recoverQuotaContext(ctx, s, original, cause, emit, r.Observe)
	if resumed {
		return out, nil
	}
	return out, cause
}

// Completed main sessions can use verified history when cross-account native
// copying is denied. A caller's transcript alone is not proof of that history.
func (m *NativeManager) prepareCompletedRecovery(ctx context.Context, s *nativeSession, saved *repository.NativeContinuation, r NativeRequest) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if s.backend == nil && saved != nil && m.resumeBackend != nil {
		backend, err := m.resumeBackend(ctx, saved)
		if err != nil {
			return errors.New("source_snapshot_unavailable")
		}
		s.backend = backend
	}
	snapshot, err := readNativeRecoverySnapshot(ctx, s)
	if err != nil {
		return err
	}
	if snapshot.Upgraded || nativeHasContainer(snapshot.Project) && string(snapshot.Project) != `""` {
		return errors.New("source_state_not_portable")
	}
	branch, err := nativeForkBranch(snapshot, s.parent)
	if err != nil {
		return errors.New("source_history_incomplete")
	}
	var stop string
	_ = json.Unmarshal(branch[len(branch)-1].Fields["stop_reason"], &stop)
	if stop != "end_turn" && stop != "stop_sequence" {
		return errors.New("source_turn_not_complete")
	}
	var history []json.RawMessage
	seen, pending := map[string]struct{}{}, map[string]NativeBlock{}
	actions := nativePendingToolHistory{}
	checker := &nativeSession{system: r.System, tools: r.Tools, managed: r.Managed, freeform: r.Freeform}
	reader, _ := s.backend.(nativeRecoveryImageReader)
	media := &nativeSourceMedia{reader: reader}
	webHistory := nativeWebToolHistory{}
	webCalls := map[string]bool{}
	total := 0
	for _, message := range branch {
		var role string
		_ = json.Unmarshal(message.Fields["sender"], &role)
		if role != "human" && role != "assistant" {
			return errors.New("source_state_not_portable")
		}
		for _, key := range []string{"attachments", "files", "sync_sources"} {
			raw := message.Fields[key]
			if len(raw) > 0 && string(raw) != "null" && string(raw) != "[]" {
				return errors.New("source_media_not_portable")
			}
		}
		var blocks []NativeBlock
		if json.Unmarshal(message.Fields["content"], &blocks) != nil {
			return errors.New("source_history_incomplete")
		}
		for i := range blocks {
			block := &blocks[i]
			switch block.Type {
			case "text", "thinking", "redacted_thinking":
			case "tool_use":
				web := block.Field("tool_origin") == "first_party"
				if role != "assistant" || (!web && !checker.acceptsQuotaContextTool(*block)) || block.ID == "" || !json.Valid(block.Input) {
					return errors.New("source_state_not_portable")
				}
				if _, duplicate := seen[block.ID]; duplicate {
					return errors.New("source_history_incomplete")
				}
				seen[block.ID], pending[block.ID] = struct{}{}, *block
				if !web {
					_ = checker.admitToolAction(&actions, *block, false)
				}
			case "tool_result":
				id, _ := block.Field("tool_use_id").(string)
				call, exists := pending[id]
				if !exists || role != "assistant" {
					return errors.New("source_history_incomplete")
				}
				if call.Field("tool_origin") == "first_party" {
					call.Type, call.WebInternal = "server_tool_use", true
					block.WebInternal = true
					webHistory.keep(call)
					webHistory.keep(*block)
					webCalls[id] = true
				} else if err := media.result(ctx, block); err != nil {
					return err
				}
				delete(pending, id)
			default:
				return errors.New("source_media_not_portable")
			}
		}
		raw, _ := json.Marshal(map[string]any{"role": role, "content": blocks})
		total += len(raw)
		if total > nativeQuotaContextLimit+nativeRecoveryMediaLimit {
			return errors.New("recovery_text_limit")
		}
		history = append(history, raw)
	}
	if len(pending) > 0 || actions.unavailable {
		return errors.New("source_history_incomplete")
	}
	checker.webHistory, checker.webCalls = webHistory, webCalls
	if reason := checker.quotaWebHistoryReason(); reason != "" {
		return errors.New(reason)
	}
	s.recoveryHistory, s.recoveryTask = history, m.recoveryTask(r)
	s.webHistory, s.webCalls = webHistory, webCalls
	s.pendingForkTools = actions
	s.contextToolIDs = maps.Clone(s.contextToolIDs)
	if s.contextToolIDs == nil {
		s.contextToolIDs = map[string]struct{}{}
	}
	maps.Copy(s.contextToolIDs, seen)
	return nil
}

package service

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strconv"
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

// Verify the original receiver's timeout and any subsequent client calls that
// never crossed this gateway. Stopping the completion can leave its last such
// call unanswered. No real result or first-party action is safe to discard.
// Keep timeout commentary and final text in the record too; neither is the
// missing client receipt. The caller's receipt is the only executed result.
func (s *nativeSession) verifyToolTimeout(snapshot *nativeForkSnapshot, call NativeBlock) ([]NativeBlock, bool) {
	if snapshot == nil {
		return nil, false
	}
	branch, err := nativeForkBranch(snapshot, s.parent)
	if err != nil {
		return nil, false
	}
	last := branch[len(branch)-1]
	var sender, stop string
	_ = json.Unmarshal(last.Fields["sender"], &sender)
	_ = json.Unmarshal(last.Fields["stop_reason"], &stop)
	var content []NativeBlock
	terminal := stop == "user_canceled" || stop == "end_turn" || stop == "tool_use_limit" || stop == "usage_limit"
	if sender != "assistant" || !terminal || json.Unmarshal(last.Fields["content"], &content) != nil || len(content) < 2 {
		return nil, false
	}
	start := -1
	known := map[string]bool{}
	for _, id := range s.callIDs {
		known[id] = true
	}
	for id := range s.contextToolIDs {
		known[id] = true
	}
	for i, block := range content {
		if start < 0 && block.Type == "tool_use" && block.ID != call.ID && block.ID != "" {
			known[block.ID] = true
		}
		if block.ID == call.ID {
			if start >= 0 || call.ID == "" || block.Type != "tool_use" || block.Name != call.Name ||
				block.Field("tool_origin") == "first_party" || !sameNativeRawJSON(block.Input, call.Input) {
				return nil, false
			}
			start = i
		} else if start < 0 && block.Field("tool_use_id") == call.ID {
			return nil, false
		}
	}
	if start < 0 {
		return nil, false
	}
	pending, originalTimedOut := call.ID, false
	seen := map[string]bool{call.ID: true}
	for _, block := range content[start+1:] {
		switch block.Type {
		case "tool_result":
			meta, _ := block.Field("meta").(map[string]any)
			if pending == "" || block.Field("tool_use_id") != pending || block.Field("is_error") != true ||
				block.Field("tool_origin") == "first_party" || meta["error_type"] != "client_tool_timeout" {
				return nil, false
			}
			originalTimedOut = originalTimedOut || pending == call.ID
			pending = ""
		case "tool_use":
			if !originalTimedOut || pending != "" || block.ID == "" || known[block.ID] || seen[block.ID] ||
				!s.acceptsQuotaContextTool(block) || validateNativeToolArguments(&block, s.freeform) != nil {
				return nil, false
			}
			pending, seen[block.ID] = block.ID, true
		case "text":
			if pending != "" || !originalTimedOut {
				return nil, false
			}
		case "thinking", "redacted_thinking":
		default:
			return nil, false
		}
	}
	// A scoped stop can land while the model is explaining its timeout, before
	// it starts its next call. Keep that text in the evidence rather than
	// rejecting a verified expired receiver just because text is the last block.
	if !originalTimedOut {
		return nil, false
	}
	return content[start:], true
}

func (m *NativeManager) recoverExpiredNativeResult(ctx context.Context, s *nativeSession, r NativeRequest, original NativeTurn, failure *NativeError, emit func(NativeEvent)) (NativeTurn, error) {
	if !m.forkPolicy.enabled || !m.forkPolicy.contextRecovery || r.CloseAfterTurn || len(r.Results) != 1 || len(s.pending) != 1 {
		return original, failure
	}
	id := r.Results[0].ID
	if !s.pending[id] {
		return original, failure
	}
	snapshot, err := readNativeRecoverySnapshot(ctx, s)
	if err != nil {
		blockQuotaContext(failure, r.Observe, err.Error())
		return original, failure
	}
	tail, verified := s.verifyToolTimeout(snapshot, s.pendingCalls[id])
	// A closed SSE need not mean generation stopped. Once the original
	// receiver's exact timeout is visible, stop the scoped completion and
	// re-read its terminal snapshot, including any unobserved retry calls.
	if aborter, ok := s.backend.(nativeCompletionAborter); ok && !verified && s.pendingReceiverTimedOut(snapshot) {
		stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		stopErr := aborter.Abort(stopCtx)
		cancel()
		if stopErr != nil {
			blockQuotaContext(failure, r.Observe, "source_stop_unconfirmed")
			return original, failure
		}
		s.closeStream()
		s.closedPending = true
		snapshot, err = readNativeRecoverySnapshot(ctx, s)
		if err != nil {
			blockQuotaContext(failure, r.Observe, err.Error())
			return original, failure
		}
		tail, verified = s.verifyToolTimeout(snapshot, s.pendingCalls[id])
	}
	if !verified {
		blockQuotaContext(failure, r.Observe, "tool_timeout_unverified")
		return original, failure
	}
	last := len(s.receipts) - 1
	if last < 0 || s.receipts[last].ID != id || (s.receipts[last].Source.Delivery != nativeReceiptUnconfirmed && s.receipts[last].Source.Delivery != nativeReceiptNotSubmitted) || s.receipts[last].Candidate != nil {
		blockQuotaContext(failure, r.Observe, "receipt_delivery_unconfirmed")
		return original, failure
	}
	s.receipts[last].Source.Delivery = nativeReceiptExpired
	s.timeoutHistory = tail
	if s.contextToolIDs == nil {
		s.contextToolIDs = map[string]struct{}{}
	}
	for _, block := range tail {
		if block.Type == "tool_use" {
			s.contextToolIDs[block.ID] = struct{}{}
		}
	}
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
				internalRead := s.historicalRecoveryRead(*block)
				if role != "assistant" || (!web && !internalRead && !checker.acceptsQuotaContextTool(*block)) || block.ID == "" || !json.Valid(block.Input) {
					return errors.New("source_state_not_portable")
				}
				if _, duplicate := seen[block.ID]; duplicate {
					return errors.New("source_history_incomplete")
				}
				seen[block.ID], pending[block.ID] = struct{}{}, *block
				if !web && !internalRead {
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

// Only gateway-recorded, acknowledged read IDs qualify. A model choosing the
// same tool name, or a caller supplying a lookalike, grants no such provenance.
func (s *nativeSession) historicalRecoveryRead(block NativeBlock) bool {
	if _, known := s.recoveryReadIDs[block.ID]; !known || block.Name != nativeQuotaContextTool ||
		block.Type != "tool_use" || block.Field("tool_origin") == "first_party" {
		return false
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(block.Input, &args) != nil || args == nil {
		return false
	}
	if len(args) == 0 {
		return true
	}
	var cursor string
	if len(args) != 1 || json.Unmarshal(args["cursor"], &cursor) != nil {
		return false
	}
	n, err := strconv.Atoi(cursor)
	return err == nil && n >= 2 && n <= 128 && strconv.Itoa(n) == cursor
}

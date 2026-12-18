package service

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"time"

	"claude2api/internal/repository"
)

type nativeSnapshotReader interface {
	sourceSnapshot(context.Context) (*nativeSourceSnapshot, error)
}

func readNativeRecoverySnapshot(ctx context.Context, s *nativeSession) (*nativeSourceSnapshot, error) {
	return s.recoverySnapshot(ctx, false)
}

func (s *nativeSession) recoverySnapshot(ctx context.Context, waitingForStop bool) (*nativeSourceSnapshot, error) {
	reader, ok := s.backend.(nativeSnapshotReader)
	if !ok || !s.parentKnown {
		return nil, errors.New("source_snapshot_unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	snapshot, err := reader.sourceSnapshot(ctx)
	if err != nil || ctx.Err() != nil || snapshot == nil || snapshot.ID != s.conversationID() {
		return nil, errors.New("source_snapshot_unavailable")
	}
	if snapshot.Leaf != "" && snapshot.Leaf != s.parent {
		if waitingForStop && waitingForAssistant(snapshot, s.parent) {
			return nil, errNativeLeafPending
		}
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

var errNativeLeafPending = errors.New(webToolSnapshotPending)

const nativeClientToolTimeoutText = "No result received from client-side tool execution after waiting 4 minutes. The client may have disconnected or the tool may be unresponsive. Consider using an alternative approach."

const (
	nativeTimeoutSourceActive   = "tool_timeout_source_active"
	nativeTimeoutSourceUnstored = "tool_timeout_source_unstored"
	nativeTimeoutTerminalOutput = "tool_timeout_terminal_output"
)

func nativeClientToolTimedOut(call, result NativeBlock) bool {
	if result.Type != "tool_result" || result.Field("tool_use_id") != call.ID ||
		result.Field("is_error") != true || result.Field("tool_origin") == "first_party" ||
		(result.Name != "" && result.Name != call.Name) {
		return false
	}
	meta, _ := result.Field("meta").(map[string]any)
	if kind := meta["error_type"]; kind != nil {
		return kind == "client_tool_timeout"
	}
	// The conversation snapshot can omit meta even for an upstream timeout.
	// Require the provider's entire synthetic receipt and its elapsed wait.
	raw := result.Extra["content"]
	var text string
	if json.Unmarshal(raw, &text) != nil {
		var content []struct{ Type, Text string }
		if json.Unmarshal(raw, &content) != nil || len(content) != 1 || content[0].Type != "text" {
			return false
		}
		text = content[0].Text
	}
	if text != nativeClientToolTimeoutText {
		return false
	}
	var sent, expired time.Time
	if json.Unmarshal(call.Extra["stop_timestamp"], &sent) != nil ||
		json.Unmarshal(result.Extra["start_timestamp"], &expired) != nil || sent.IsZero() || expired.IsZero() {
		return false
	}
	waited := expired.Sub(sent)
	return waited >= 4*time.Minute-10*time.Second && waited <= 5*time.Minute
}

// Verify the original receiver's timeout and any subsequent client calls that
// never crossed this gateway. Stopping the completion can leave its last such
// call unanswered. No real result, first-party action or final answer is safe
// to discard. The caller's actual receipt remains the only executed result.
func (s *nativeSession) verifyToolTimeout(snapshot *nativeSourceSnapshot, call NativeBlock) ([]NativeBlock, string) {
	if snapshot == nil || call.ID == "" || !s.pending[call.ID] {
		return nil, "tool_timeout_unverified"
	}
	branch, err := nativeSourceBranch(snapshot, s.parent)
	if err != nil {
		// The conversation read can still expose only the human message
		// while the assistant is streaming. Distinguish that from a broken
		// parent chain once the exact assistant message is present.
		if !nativeSnapshotHasMessage(snapshot, s.parent) {
			return nil, nativeTimeoutSourceUnstored
		}
		return nil, "source_history_incomplete"
	}
	last := branch[len(branch)-1]
	var sender, stop string
	_ = json.Unmarshal(last.Fields["sender"], &sender)
	_ = json.Unmarshal(last.Fields["stop_reason"], &stop)
	var content []NativeBlock
	if sender != "assistant" || json.Unmarshal(last.Fields["content"], &content) != nil || len(content) < 2 {
		return nil, "tool_timeout_unverified"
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
			if start >= 0 || block.Type != "tool_use" || block.Name != call.Name ||
				block.Field("tool_origin") == "first_party" || !sameNativeRawJSON(block.Input, call.Input) {
				return nil, "tool_timeout_unverified"
			}
			start = i
		} else if start < 0 && block.Field("tool_use_id") == call.ID {
			return nil, "tool_timeout_unverified"
		}
	}
	if start < 0 {
		return nil, "tool_timeout_unverified"
	}
	pending, originalTimedOut := content[start], false
	seen := map[string]bool{call.ID: true}
	for _, block := range content[start+1:] {
		switch block.Type {
		case "tool_result":
			if pending.ID == "" || !nativeClientToolTimedOut(pending, block) {
				return nil, "tool_timeout_unverified"
			}
			if pending.ID == call.ID {
				originalTimedOut = true
			}
			pending = NativeBlock{}
		case "tool_use":
			if !originalTimedOut || pending.ID != "" || block.ID == "" || known[block.ID] || seen[block.ID] ||
				!s.acceptsQuotaContextTool(block) || validateNativeToolArguments(&block, s.freeform) != nil {
				return nil, "tool_timeout_tail_unverified"
			}
			pending, seen[block.ID] = block, true
		case "text":
			if pending.ID != "" || !originalTimedOut {
				return nil, "tool_timeout_tail_unverified"
			}
		case "thinking", "redacted_thinking":
		default:
			return nil, "tool_timeout_tail_unverified"
		}
	}
	lastType := content[len(content)-1].Type
	if !originalTimedOut {
		return nil, "tool_timeout_unverified"
	}
	switch stop {
	case "end_turn":
		// No stop request is needed. Preserve any final answer or unresolved
		// action after the timeout instead of advancing past it.
		if lastType != "tool_result" {
			return nil, nativeTimeoutTerminalOutput
		}
	case "", "tool_use", "pause_turn":
		// The tail has been checked for unrelated calls and actual receipts.
		// Only a new, verified snapshot after the scoped stop permits recovery.
		return nil, nativeTimeoutSourceActive
	case "user_canceled":
	default:
		return nil, "source_stop_unconfirmed"
	}
	// Text and thinking after a timed-out receiver can be saved by a
	// confirmed stop. Keep that tail as unpublished recovery evidence.
	return content[start:], ""
}

func nativeSnapshotHasMessage(snapshot *nativeSourceSnapshot, id string) bool {
	for _, raw := range snapshot.Messages {
		var message struct {
			ID string `json:"uuid"`
		}
		if json.Unmarshal(raw, &message) == nil && message.ID == id {
			return true
		}
	}
	return false
}

func (m *NativeManager) recoverExpiredNativeResult(ctx context.Context, s *nativeSession, r NativeRequest, original NativeTurn, failure *NativeError, emit func(NativeEvent)) (NativeTurn, error) {
	if !m.recoveryPolicy.enabled || !m.recoveryPolicy.contextRecovery || r.CloseAfterTurn || len(r.Results) != 1 || len(s.pending) != 1 {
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
	tail, reason := s.verifyToolTimeout(snapshot, s.pendingCalls[id])
	// A closed SSE need not mean generation stopped. Once the original
	// receiver's exact timeout is visible, stop the scoped completion and
	// re-read its terminal snapshot, including any unobserved retry calls.
	// A late receipt explicitly rejected with 404 already triggers a scoped
	// stop on failure. Request that stop before verification if the assistant
	// has not been persisted yet. Only its terminal snapshot can prove expiry.
	awaitingPersistence := reason == nativeTimeoutSourceUnstored &&
		failure.Status == 404 && s.events != nil && time.Since(s.last) >= 4*time.Minute
	if aborter, ok := s.backend.(nativeCompletionAborter); ok && (reason == nativeTimeoutSourceActive || awaitingPersistence) {
		if awaitingPersistence {
			r.Observe.record(NativeObservation{Stage: "tool_timeout_snapshot_pending", Status: failure.Status})
		}
		stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		stopErr := aborter.Abort(stopCtx)
		cancel()
		if stopErr != nil {
			blockQuotaContext(failure, r.Observe, "source_stop_unconfirmed")
			return original, failure
		}
		s.closeStream()
		s.closedPending = true
		tail, reason = s.confirmStoppedTool(ctx, s.pendingCalls[id])
	}
	if reason != "" {
		blockQuotaContext(failure, r.Observe, reason)
		if reason == nativeTimeoutTerminalOutput {
			// The selected generation already ended. Detach its local stream
			// so session cleanup does not send another upstream stop.
			s.closeStream()
			failure = pauseNativeToolResult(failure)
			failure.Message = "The web tool receiver timed out. The original turn ended without accepting your late tool result. Check the original web conversation (" + reason + ")."
		}
		return original, failure
	}
	last := len(s.receipts) - 1
	if last < 0 || s.receipts[last].ID != id || (s.receipts[last].Source.Delivery != nativeReceiptUnconfirmed && s.receipts[last].Source.Delivery != nativeReceiptNotSubmitted) {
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
	if r.ResultSystem != "" {
		// The source receiver is proven expired. Carry the validated caller
		// instructions into evidence recovery without resending the receipt.
		s.applyResultSystem(r.ResultSystem)
	}
	cause := &NativeError{Status: 404, Code: "upstream_client_tool_timeout", NoRetry: true,
		ContinuationPhase: nativeContinuationToolTimeout,
		Message:           "The upstream snapshot confirms that its client-tool receiver timed out before this real result arrived. The completed local action will not be executed or submitted to that receiver again"}
	r.Observe.record(NativeObservation{Stage: "tool_timeout_verified"})
	out, resumed := m.recoverQuotaContext(ctx, s, original, cause, emit, r)
	if resumed {
		return out, nil
	}
	return out, cause
}

// A scoped stop can be acknowledged before the saved assistant message shows
// its terminal state. Re-read only while the exact same receiver is still
// verifiably expired on the selected branch. Never resend the stop or receipt.
func (s *nativeSession) confirmStoppedTool(ctx context.Context, call NativeBlock) ([]NativeBlock, string) {
	var tail []NativeBlock
	reason := s.waitForStoppedSnapshot(ctx, func(_ context.Context, snapshot *nativeSourceSnapshot) (string, bool) {
		var why string
		tail, why = s.verifyToolTimeout(snapshot, call)
		return why, why == nativeTimeoutSourceActive || why == nativeTimeoutSourceUnstored
	}, nil)
	return tail, reason
}

// A scoped stop can be acknowledged before the assistant is published.
// Only the verifier can identify a pending state. Never repeat the stop,
// the receipt, or a generation while waiting for the terminal snapshot.
func (s *nativeSession) waitForStoppedSnapshot(ctx context.Context, verify func(context.Context, *nativeSourceSnapshot) (string, bool), onLag func()) string {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	delays := [...]time.Duration{150, 300, 600, 1200, 2400, 2000}
	for attempt := 0; ; attempt++ {
		if ctx.Err() != nil {
			return "source_stop_unconfirmed"
		}
		snapshot, err := s.recoverySnapshot(ctx, true)
		if err != nil && err != errNativeLeafPending {
			return err.Error()
		}
		reason, pending := "source_stop_unconfirmed", true
		if err == nil {
			reason, pending = verify(ctx, snapshot)
		} else if onLag != nil {
			onLag()
		}
		if ctx.Err() != nil {
			return "source_stop_unconfirmed"
		}
		if !pending || attempt == len(delays) {
			return reason
		}
		select {
		case <-ctx.Done():
			return "source_stop_unconfirmed"
		case <-time.After(delays[attempt] * time.Millisecond):
		}
	}
}

// Only the source snapshot can establish the saved history. The caller's
// transcript supplies media only when it matches a recorded fingerprint.
func (m *NativeManager) prepareCompletedRecovery(ctx context.Context, s *nativeSession, account *repository.Account, saved *repository.NativeContinuation, r NativeRequest) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if s.backend == nil && saved != nil && m.resumeBackend != nil {
		backend, err := m.resumeBackend(ctx, account, saved)
		if err != nil {
			return errors.New("source_snapshot_unavailable")
		}
		s.backend = backend
	}
	snapshot, err := readNativeRecoverySnapshot(ctx, s)
	if err != nil {
		return err
	}
	return m.prepareRecoveryHistory(ctx, s, saved, r, snapshot)
}

// Incremental requests omit completed turns. Resolve their known parent only
// on handoff, without retaining another transcript or fetching one on the
// normal path. The current (possibly incomplete) turn is accounted for by
// observed blocks and receipts, never copied from the snapshot.
func (m *NativeManager) recoverIncrementalHistory(ctx context.Context, s *nativeSession, r NativeRequest) error {
	reader, ok := s.backend.(nativeSnapshotReader)
	if !ok {
		return errors.New("source_snapshot_unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	probe, stop := context.WithTimeout(ctx, 5*time.Second)
	snapshot, err := reader.sourceSnapshot(probe)
	stop()
	if err != nil || snapshot == nil || snapshot.ID == "" || snapshot.ID != s.conversationID() {
		return errors.New("source_snapshot_unavailable")
	}
	prior := &nativeSession{parent: s.recoveryParent, backend: s.backend}
	r.System, r.Text, r.Tools, r.Managed, r.Freeform = s.system, s.recoveryTask, s.tools, s.managed, s.freeform
	if err := m.prepareRecoveryHistory(ctx, prior, nil, r, snapshot); err != nil {
		return err
	}
	if reason := s.quotaWebHistoryReason(r.Observe); reason != "" {
		return errors.New(reason)
	}
	for _, record := range s.webHistory.Records {
		prior.webHistory.keep(record.Call)
		prior.webHistory.keep(*record.Result)
	}
	maps.Copy(prior.webCalls, s.webCalls)
	if reason := prior.quotaWebHistoryReason(r.Observe); reason != "" {
		return errors.New(reason)
	}
	if prior.toolHistory.actions == nil {
		prior.toolHistory.actions = s.toolHistory.actions
	} else {
		maps.Copy(prior.toolHistory.actions, s.toolHistory.actions)
	}
	if len(prior.toolHistory.actions) > nativePendingToolHistoryLimit {
		return errors.New("source_history_incomplete")
	}
	maps.Copy(prior.contextToolIDs, s.contextToolIDs)
	s.recoveryParent, s.recoveryHistory = "", prior.recoveryHistory
	s.contextToolIDs, s.toolHistory.actions = prior.contextToolIDs, prior.toolHistory.actions
	s.webHistory, s.webCalls = prior.webHistory, prior.webCalls
	return nil
}

func (m *NativeManager) prepareRecoveryHistory(ctx context.Context, s *nativeSession, saved *repository.NativeContinuation, r NativeRequest, snapshot *nativeSourceSnapshot) error {
	if snapshot.Upgraded || nativeHasContainer(snapshot.Project) && string(snapshot.Project) != `""` {
		return errors.New("source_state_not_portable")
	}
	branch, err := nativeSourceBranch(snapshot, s.parent)
	if err != nil {
		return errors.New("source_history_incomplete")
	}
	var stop string
	_ = json.Unmarshal(branch[len(branch)-1].Fields["stop_reason"], &stop)
	// tool_use_limit is a terminal response, not an outstanding tool call.
	// Accept a distinct follow-up only for a complete, closed transcript
	// with actual text after the last matched result. Never extend the turn.
	toolLimit := stop == "tool_use_limit"
	// A usage stop closes the upstream generation, even when the last
	// visible text was only a progress report. A separate user request
	// can use that history after verification, never replay its receipts.
	usageLimit := stop == "usage_limit"
	if !toolLimit && !usageLimit && stop != "end_turn" && stop != "stop_sequence" {
		return errors.New("source_turn_not_complete")
	}
	if usageLimit && (r.Continue || len(r.Results) != 0 || strings.TrimSpace(r.Text) == "" || len(branch) < 2) {
		return errors.New("source_usage_limit_incomplete")
	}
	var history []json.RawMessage
	seen, pending := map[string]struct{}{}, map[string]NativeBlock{}
	actions := nativePendingToolHistory{}
	checker := &nativeSession{system: r.System, tools: r.Tools, managed: r.Managed, freeform: r.Freeform}
	reader, _ := s.backend.(nativeRecoveryImageReader)
	media := &nativeSourceMedia{reader: reader, ingress: r.OriginalRequest}
	if saved != nil && saved.PromptState != nil && saved.Account == s.account && saved.Owner == s.owner &&
		saved.SessionID == s.id && saved.ConversationID == snapshot.ID && saved.ParentID == s.parent {
		media.receiptImages = saved.PromptState.ReceiptImages
	}
	webHistory := nativeWebToolHistory{}
	webCalls := map[string]bool{}
	var pages nativeRecoveryPageHistory
	recoveryBranch, total := false, 0
	for index, message := range branch {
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
		last := index == len(branch)-1
		var truncated bool
		flag := message.Fields["truncated"]
		if last && role != "assistant" || usageLimit && len(blocks) == 0 ||
			len(flag) > 0 && (json.Unmarshal(flag, &truncated) != nil || truncated) {
			return errors.New("source_history_incomplete")
		}
		if last && toolLimit && (r.Continue || len(r.Results) != 0 || strings.TrimSpace(r.Text) == "" || !closedToolLimit(blocks)) {
			return errors.New("source_tool_use_limit")
		}
		if index == 0 && role == "human" && len(blocks) == 1 && nativeRecoveryOpener(blocks[0]) {
			recoveryBranch = true
			continue
		}
		kept := blocks[:0]
		hasEvidence := false
		for i := range blocks {
			block := &blocks[i]
			switch block.Type {
			case "thinking", "redacted_thinking":
				// A closed generation's private reasoning and signatures are
				// not receipts or instructions for the next account.
				continue
			case "text":
				if recoveryBranch && !pages.complete() {
					// The recovery candidate did not deliver any of these blocks.
					continue
				}
				if nativeWebIncomplete(*block) {
					return errors.New("source_history_incomplete")
				}
				hasEvidence = hasEvidence || strings.TrimSpace(block.Text) != ""
			case "tool_use", "server_tool_use":
				web := checker.snapshotWebTool(*block)
				pageRead := recoveryBranch && index == 1 && !web && block.Type == "tool_use" && block.Name == nativeQuotaContextTool
				if role != "assistant" || nativeWebIncomplete(*block) || (!pageRead && !web && !checker.acceptsQuotaContextTool(*block)) || block.ID == "" || validateNativeToolArguments(block, nil) != nil {
					return errors.New("source_state_not_portable")
				}
				if recoveryBranch && !pages.complete() && (!pageRead || len(pending) != 0) {
					return errors.New("source_recovery_record_invalid")
				}
				if _, duplicate := seen[block.ID]; duplicate {
					return errors.New("source_history_incomplete")
				}
				block.WebInternal = web
				seen[block.ID], pending[block.ID] = struct{}{}, *block
				if pageRead || web {
					// Recovery pages and paired web records have their own evidence fields.
					continue
				}
				_ = checker.admitToolAction(&actions, *block)
			case "tool_result":
				id, _ := block.Field("tool_use_id").(string)
				call, exists := pending[id]
				if !exists || role != "assistant" || (block.Name != "" && block.Name != call.Name) || nativeWebIncomplete(*block) {
					return errors.New("source_history_incomplete")
				}
				delete(pending, id)
				if !call.WebInternal && block.Field("tool_origin") == "first_party" {
					return errors.New("source_history_incomplete")
				}
				if call.Name == nativeQuotaContextTool && recoveryBranch && index == 1 && !call.WebInternal {
					if err := pages.keep(ctx, call, *block, media); err != nil {
						return err
					}
					continue
				}
				hasEvidence = true
				if call.WebInternal {
					call.Type = "server_tool_use"
					block.WebInternal = true
					webHistory.keep(call)
					webHistory.keep(*block)
					webCalls[id] = true
					continue
				}
				if nativeClientToolTimedOut(call, *block) || len(block.Extra["content"]) == 0 {
					return errors.New("source_history_incomplete")
				}
				if err := media.result(ctx, block); err != nil {
					return err
				}
			default:
				return errors.New("source_media_not_portable")
			}
			kept = append(kept, *block)
		}
		if len(pending) != 0 {
			return errors.New("source_history_incomplete")
		}
		if recoveryBranch && index == 1 {
			if !pages.complete() {
				return errors.New("source_recovery_record_invalid")
			}
			if err := pages.restoreUnreadImages(media); err != nil {
				return err
			}
			record, err := pages.archivedRecord()
			if err != nil {
				return err
			}
			if err := checker.reserveRecoveredActions(record, seen, &actions, 0); err != nil {
				return err
			}
			prior, err := json.Marshal(map[string]any{"previous_recovery_record": record, "images": pages.images})
			if err != nil {
				return errors.New("source_recovery_record_invalid")
			}
			total += len(prior)
			history = append(history, prior)
		}
		// Timing metadata is useful when checking a synthetic timeout, but
		// need not be sent for every block in a long finished conversation.
		for i := range kept {
			delete(kept[i].Extra, "start_timestamp")
			delete(kept[i].Extra, "stop_timestamp")
		}
		entry := map[string]any{"role": role, "content": kept}
		if last && usageLimit {
			if !hasEvidence {
				return errors.New("source_usage_limit_incomplete")
			}
			entry["stop_reason"] = stop
		}
		raw, err := json.Marshal(entry)
		if err != nil {
			return errors.New("source_history_incomplete")
		}
		total += len(raw)
		if total > nativeQuotaContextLimit+nativeRecoveryEncodedMediaLimit {
			return errors.New("recovery_text_limit")
		}
		history = append(history, raw)
	}
	if actions.unavailable || (recoveryBranch && !pages.complete()) {
		return errors.New("source_history_incomplete")
	}
	checker.webHistory, checker.webCalls = webHistory, webCalls
	if reason := checker.quotaWebHistoryReason(r.Observe); reason != "" {
		return errors.New(reason)
	}
	s.recoveryHistory, s.recoveryTask = history, m.recoveryTask(r)
	s.webHistory, s.webCalls = webHistory, webCalls
	s.toolHistory = actions
	s.contextToolIDs = maps.Clone(s.contextToolIDs)
	if s.contextToolIDs == nil {
		s.contextToolIDs = map[string]struct{}{}
	}
	maps.Copy(s.contextToolIDs, seen)
	if usageLimit {
		r.Observe.record(NativeObservation{Stage: "source_usage_limit_verified"})
	}
	return nil
}

// Mirror live routing for unmarked website lookups. An exact client or
// managed registration wins. The result must still match this call's ID
// and pass the web history checks before any evidence can be transferred.
func (s *nativeSession) snapshotWebTool(b NativeBlock) bool {
	if b.Type == "server_tool_use" {
		// An explicit server block can never be a client call or a private
		// page read. Accept only known observations, still paired below.
		return webQueryTool(b.Name) && !ServerToolName(s.tools, b.Name)
	}
	if origin := b.Field("tool_origin"); origin != nil {
		return origin == "first_party"
	}
	if !webQueryTool(b.Name) || s.managed[b.Name] != nil {
		return false
	}
	for _, tool := range s.tools {
		if tool["name"] == b.Name {
			return false
		}
	}
	// A versioned regex/BM25 declaration aliases tool_search, but the
	// website can also consult its own distinct integration catalog.
	return b.Name == "tool_search" && b.Field("integration_name") == "Tool Search" || !ServerToolName(s.tools, b.Name)
}

func closedToolLimit(blocks []NativeBlock) bool {
	var sawReceipt, finalText bool
	for _, block := range blocks {
		switch block.Type {
		case "tool_use", "server_tool_use", "tool_result":
			if nativeWebIncomplete(block) {
				return false
			}
			sawReceipt, finalText = block.Type == "tool_result", false
		case "text":
			if nativeWebIncomplete(block) {
				return false
			}
			if strings.TrimSpace(block.Text) != "" {
				finalText = true
			}
		}
	}
	// The caller subsequently checks every call/result pair, including
	// native IDs and all existing restrictions on web sandbox state.
	return sawReceipt && finalText
}

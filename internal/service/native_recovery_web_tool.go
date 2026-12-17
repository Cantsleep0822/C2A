package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"claude2api/internal/repository"
)

const (
	nativeRecoveryWebToolBlocked = "native_recovery_web_tool_blocked"
	NativeWebToolResumeMode      = "same_conversation"
	webToolSnapshotPending       = "web_tool_snapshot_pending"
	webToolStopPending           = "web_tool_stop_pending"
)

func (s *nativeSession) stopBlockedWebTool(ctx context.Context) bool {
	aborter, ok := s.backend.(nativeCompletionAborter)
	if !ok {
		return false
	}
	preserveNativeSource(s.backend)
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := aborter.Abort(probe)
	s.closeStream()
	return err == nil
}

// Stop first, even when an incomplete stream makes continuation impossible.
// Before the first client call, the entire assistant message must match.
func (s *nativeSession) prepareRecoveryAfterBlockedWebTool(ctx context.Context, out NativeTurn, observe NativeObserver) string {
	if !s.stopBlockedWebTool(ctx) {
		return "source_stop_unconfirmed"
	}
	if !s.parentKnown || s.parent == "" || s.quotaContextReader != nil || len(s.pending) != 0 ||
		len(s.serverPending) != 0 || len(out.Blocks) == 0 || s.receiptsTruncated || s.retriedRecoveryWebTool ||
		nativeHasContainer(s.metadata["container"]) || s.webHistory.Invalid || s.webHistory.Truncated {
		return "web_tool_execution_unverified"
	}
	blocked := out.Blocks[len(out.Blocks)-1]
	if !blocked.ToolBlocked || blocked.ID == "" || slices.Contains(s.callIDs, blocked.ID) {
		return "web_tool_execution_unverified"
	}
	for _, i := range out.unfinishedOutput {
		if i < 0 || i >= len(out.Blocks)-1 || out.Blocks[i].Type != "text" || out.Blocks[i].WebInternal {
			return "unfinished_tool_output"
		}
	}
	var receipt nativeRecoveryReceipt
	if len(s.receipts) == 0 {
		if !s.clientWorkspace || s.quotaContextActive || out.toolResultAccepted || out.managedToolRan || !out.generationStarted {
			return "web_tool_execution_unverified"
		}
	} else {
		receipt = s.receipts[len(s.receipts)-1]
		delivery := receipt.Source
		if !out.toolResultAccepted || receipt.ID == "" || receipt.ID != s.lastClientCall || receipt.ToolCall == nil ||
			receipt.ToolCall.Type != "tool_use" || receipt.ToolCall.ID != receipt.ID || delivery.Delivery != nativeReceiptAccepted ||
			delivery.Account != s.account || delivery.ConversationID != s.conversationID() {
			return "web_tool_receipt_mismatch"
		}
	}
	text := visibleResumeText(out.Blocks[:len(out.Blocks)-1])
	var lastPending string
	reader, _ := s.backend.(nativeRecoveryImageReader)
	reason := s.waitForStoppedSnapshot(ctx, func(probe context.Context, snapshot *nativeSourceSnapshot) (string, bool) {
		reason := s.verifyBlockedWebToolSnapshot(probe, snapshot, receipt, blocked.ID, text, reader)
		pending := reason == webToolSnapshotPending || reason == webToolStopPending
		if pending && reason != lastPending {
			observe.record(NativeObservation{Stage: reason})
			lastPending = reason
		}
		return reason, pending
	}, func() {
		if lastPending != webToolSnapshotPending {
			observe.record(NativeObservation{Stage: webToolSnapshotPending})
			lastPending = webToolSnapshotPending
		}
	})
	if reason != "" {
		return reason
	}
	s.retriedRecoveryWebTool = true
	if s.contextToolIDs == nil {
		s.contextToolIDs = map[string]struct{}{}
	}
	s.contextToolIDs[blocked.ID] = struct{}{}
	if len(s.webHistory.Records) > 0 {
		observe.record(NativeObservation{Stage: "web_tool_history_verified"})
	}
	observe.record(NativeObservation{Stage: "web_tool_stop_verified"})
	return ""
}

// The accepted receipt and visible text are already in this conversation.
// Reopen at the verified, stopped assistant once, without replaying a receipt,
// re-uploading the recovery record or reserving a second completion slot.
func (m *NativeManager) resumeAfterBlockedWebTool(ctx context.Context, s *nativeSession, original NativeTurn, cause *NativeError, emit func(NativeEvent), r NativeRequest) (NativeTurn, bool) {
	fail := func(reason string) (NativeTurn, bool) {
		blockQuotaContext(cause, r.Observe, reason)
		return original, false
	}
	if ctx.Err() != nil {
		return fail("request_cancelled")
	}
	select {
	case <-m.stop:
		return fail("manager_stopped")
	default:
	}
	if limit := m.quotas.effectiveLimit(repository.Account{Email: s.account}, s.model, time.Now()); !limit.Until.IsZero() {
		if limit.Temporary {
			return fail("recovery_rate_limited")
		}
		return m.recoverQuotaContext(ctx, s, original, cause, emit, r)
	}
	history := quotaContextToolHistory(s)
	if history.unavailable {
		return fail("tool_history_unavailable")
	}
	// Continue suppresses duplicate system text on the retained branch. Only
	// the client's own tools are eligible, never the private record reader.
	request := NativeRequest{
		Owner: s.owner, Model: s.model, Thinking: s.thinking, Continue: true, Observe: r.Observe, ClaudeCode: s.clientWorkspace,
		Text: "Continue without repeating actions or text. Use only registered client tools, even for tests. Skip website tools.",
	}
	for _, tool := range s.tools {
		if quotaContextClientTool(s, tool) {
			request.Tools = append(request.Tools, tool)
		}
	}
	if len(request.Tools) == 0 {
		return fail("required_tools_unavailable")
	}
	parent := s.parent
	r.Observe.record(NativeObservation{Stage: "web_tool_resume_opening"})
	if emit != nil {
		emit(NativeEvent{Type: "handoff_progress", SessionID: s.id, ContinuationMode: NativeWebToolResumeMode,
			Handoff: NativeHandoffProgress{Stage: "web_tool_resume_opening", Attempt: 1}})
	}
	probe, cancel := context.WithTimeout(ctx, m.recoveryPolicy.budget)
	err := m.openNativeCandidate(probe, s, parent, request)
	cancel()
	if err != nil {
		var ne *NativeError
		// An ambiguous POST may already have started a generation. Only an
		// explicit pre-generation rejection permits the existing evidence path.
		if errors.As(err, &ne) && !ne.NoRetry && ctx.Err() == nil && (ne.IsUpstreamQuota() ||
			ne.Code == "native_upstream_rejected" && (ne.Status == http.StatusBadRequest || ne.Status == http.StatusNotFound)) {
			s.opening = false
			s.closeStream()
			if ne.IsUpstreamQuota() {
				original.UpstreamQuotaObserved = true
				m.cooldownAfter(s, ne)
				if ne.unscopedThrottle(s.model) {
					m.reportLimit(s, ne, r.Observe)
					return fail("recovery_rate_limited")
				}
			}
			r.Observe.record(NativeObservation{Stage: "web_tool_resume_rejected", Status: ne.Status})
			return m.recoverQuotaContext(ctx, s, original, cause, emit, r)
		}
		return fail("web_tool_resume_unconfirmed")
	}
	s.closedBlocks = map[int]string{}
	s.toolHistory = history
	s.quotaContextActive = true
	next, err := m.readTurn(ctx, s, NativeTurn{SessionID: s.id, Account: s.account, ConversationID: s.conversationID()}, nil, false, r.Observe)
	if err != nil {
		var ne *NativeError
		if errors.As(err, &ne) {
			if ne.Code == nativeRecoveryWebToolBlocked {
				// Stop a second selection immediately, before saving diagnostics.
				// This logical turn has already spent its single correction.
				if !s.stopBlockedWebTool(ctx) {
					return fail("source_stop_unconfirmed")
				}
				return fail("web_tool_retry_exhausted")
			}
			if ne.IsUpstreamQuota() {
				original.UpstreamQuotaObserved = true
				m.cooldownAfter(s, ne)
			}
			return fail(ne.Code)
		}
		return fail("web_tool_resume_unconfirmed")
	}
	if ctx.Err() != nil || !s.parentKnown || s.parent == parent || nativeHasContainer(next.Metadata["container"]) ||
		(next.StopReason != "end_turn" && next.StopReason != "tool_use") {
		return fail("web_tool_resume_unconfirmed")
	}
	overlap := repeatedResumePrefix(visibleResumeText(original.Blocks), next.Blocks)
	answers, err := nativeContinuationAnswer(next.Blocks, overlap)
	if err != nil {
		return fail("web_tool_resume_unconfirmed")
	}
	next.Blocks = append(slices.Clone(original.Blocks), answers...)
	next.ContinuationMode, next.ContinuationPhase = NativeWebToolResumeMode, nativeContinuationWebTool
	next.toolResultAccepted = original.toolResultAccepted
	r.Observe.record(NativeObservation{Stage: "web_tool_resumed"})
	emitNativeQuotaContext(next, original, emit)
	return next, true
}

func visibleResumeText(blocks []NativeBlock) string {
	if len(blocks) == 1 && blocks[0].Type == "text" && !blocks[0].WebInternal {
		return blocks[0].Text
	}
	var text strings.Builder
	for _, block := range blocks {
		if block.Type == "text" && !block.WebInternal {
			text.WriteString(block.Text)
		}
	}
	return text.String()
}

// A new generation can echo the interrupted sentence across several blocks.
// Require a complete byte match without allocating a copy of the new output.
func repeatedResumePrefix(text string, blocks []NativeBlock) string {
	rest := text
	for _, b := range blocks {
		if b.Type != "text" || b.WebInternal {
			continue
		}
		n := min(len(rest), len(b.Text))
		if rest[:n] != b.Text[:n] {
			break
		}
		rest = rest[n:]
		if rest == "" {
			return text
		}
	}
	return ""
}

// The stopped assistant can contain complete website queries before or
// after the last client receipt. Match both halves against the live stream
// before comparing the receipt and visible text. This only applies on the
// original branch. It never makes hosted state portable to another account.
func verifiedWorkspaceBlocks(blocks []NativeBlock, history []nativeWebToolRecord, blockedID string) ([]NativeBlock, string) {
	result := blocks[:0]
	next := 0
	var pending map[string]*nativeWebToolRecord
	completed := 0
	if len(history) != 0 {
		pending = make(map[string]*nativeWebToolRecord, len(history))
	}
	for _, b := range blocks {
		id, _ := b.Field("tool_use_id").(string)
		if b.ID == blockedID || id == blockedID {
			return nil, "web_tool_in_snapshot"
		}
		origin := b.Field("tool_origin")
		if _, duplicate := pending[b.ID]; duplicate {
			return nil, "web_tool_history_mismatch"
		}
		if next < len(history) && b.ID != "" && b.ID == history[next].Call.ID {
			record := &history[next]
			call := record.Call
			if record.Result == nil || !call.WebInternal || b.Type != "tool_use" && b.Type != "server_tool_use" ||
				origin != nil && origin != "first_party" || b.Name != call.Name || nativeWebIncomplete(b) ||
				nativeWebIncomplete(call) || !sameNativeRawJSON(b.Input, call.Input) {
				return nil, "web_tool_history_mismatch"
			}
			pending[b.ID] = record
			next++
			continue
		}
		if record, known := pending[id]; known {
			if record == nil {
				return nil, "web_tool_history_mismatch"
			}
			old := record.Result
			if !old.WebInternal || b.Type != old.Type || b.Name != "" && b.Name != record.Call.Name ||
				origin != nil && origin != "first_party" || old.Field("tool_use_id") != id ||
				nativeWebIncomplete(b) || nativeWebIncomplete(*old) || len(old.Extra["content"]) == 0 ||
				!sameNativeRawJSON(b.Extra["is_error"], old.Extra["is_error"]) ||
				!sameNativeRawJSON(b.Extra["content"], old.Extra["content"]) {
				return nil, "web_tool_history_mismatch"
			}
			pending[id] = nil
			completed++
			continue
		}
		if b.Type == "server_tool_use" || ServerResultType(b.Type) || origin == "first_party" {
			return nil, "web_tool_history_mismatch"
		}
		result = append(result, b)
	}
	if completed != len(history) {
		return nil, "web_tool_history_mismatch"
	}
	return result, ""
}

func (s *nativeSession) verifyBlockedWebToolSnapshot(ctx context.Context, snapshot *nativeSourceSnapshot, receipt nativeRecoveryReceipt, blockedID, text string, reader nativeRecoveryImageReader) string {
	parent := s.parent
	if snapshot.Upgraded || nativeHasContainer(snapshot.Project) && string(snapshot.Project) != `""` {
		return "source_state_not_portable"
	}
	branch, err := nativeSourceBranch(snapshot, parent)
	if err != nil {
		// The first read can still contain just the recovery opener. Once
		// the selected assistant exists, a broken chain is never transient.
		if len(snapshot.Messages) == 0 || waitingForAssistant(snapshot, parent) {
			return webToolSnapshotPending
		}
		return "source_history_incomplete"
	}
	last := branch[len(branch)-1]
	var sender, stop string
	var truncated bool
	_ = json.Unmarshal(last.Fields["sender"], &sender)
	_ = json.Unmarshal(last.Fields["stop_reason"], &stop)
	if sender != "assistant" || len(branch) < 2 || len(branch) != len(snapshot.Messages) ||
		(last.Fields["truncated"] != nil && (json.Unmarshal(last.Fields["truncated"], &truncated) != nil || truncated)) {
		return "source_history_incomplete"
	}
	if stop == "" && len(last.Fields["content"]) == 0 {
		return webToolSnapshotPending
	}
	var blocks []NativeBlock
	if json.Unmarshal(last.Fields["content"], &blocks) != nil || blocks == nil {
		return "source_history_incomplete"
	}
	if stop == "" || stop == "tool_use" || stop == "pause_turn" {
		return webToolStopPending
	}
	if stop != "user_canceled" {
		return "source_stop_unconfirmed"
	}
	var reason string
	blocks, reason = verifiedWorkspaceBlocks(blocks, s.webHistory.Records, blockedID)
	if reason != "" {
		return reason
	}
	first := receipt.ToolCall == nil
	sawCall, sawResult := first, first
	// An unmarked website tool must not slip through as an earlier client
	// call, even when it predates the last receipt. Only accept earlier IDs
	// already acknowledged on this exact account and conversation.
	prior := make(map[string]*nativeRecoveryReceipt, len(s.receipts))
	for i := range s.receipts {
		prev := &s.receipts[i]
		if prev.ID != receipt.ID && prev.Source == receipt.Source && prev.Source.Delivery == nativeReceiptAccepted {
			prior[prev.ID] = prev
		}
	}
	var preceding string
	var result NativeBlock
	for _, block := range blocks {
		id, _ := block.Field("tool_use_id").(string)
		switch {
		case !first && block.ID == receipt.ID:
			call := receipt.ToolCall
			if sawCall || preceding != "" || nativeWebIncomplete(block) || block.Type != call.Type || block.Name != call.Name ||
				!sameNativeRawJSON(block.Input, call.Input) {
				return "web_tool_receipt_mismatch"
			}
			sawCall = true
		case !first && id == receipt.ID:
			isError, valid := block.Field("is_error").(bool)
			if !sawCall || sawResult || block.Type != "tool_result" ||
				(block.Name != "" && block.Name != receipt.ToolCall.Name) || !valid || isError != receipt.IsError ||
				nativeWebIncomplete(block) || nativeClientToolTimedOut(*receipt.ToolCall, block) {
				return "web_tool_receipt_mismatch"
			}
			result, sawResult = block, true
		case !sawCall && block.Type == "tool_use":
			prev := prior[block.ID]
			if preceding != "" || prev == nil || prev.ToolCall == nil || prev.ToolCall.Name != block.Name ||
				nativeWebIncomplete(block) || !sameNativeRawJSON(prev.ToolCall.Input, block.Input) {
				return "web_tool_history_mismatch"
			}
			preceding = block.ID
		case !sawCall && block.Type == "tool_result":
			if preceding == "" || id != preceding || nativeWebIncomplete(block) ||
				(block.Name != "" && block.Name != prior[preceding].ToolCall.Name) {
				return "web_tool_history_mismatch"
			}
			delete(prior, preceding)
			preceding = ""
		case sawCall:
			switch block.Type {
			case "thinking", "redacted_thinking":
			case "text":
				if !sawResult || nativeWebIncomplete(block) || !strings.HasPrefix(text, block.Text) {
					return "web_tool_text_mismatch"
				}
				text = text[len(block.Text):]
			default:
				return "web_tool_execution_unverified"
			}
		}
	}
	if !sawResult || !first && !matchesStoppedReceipt(ctx, result, receipt, reader) {
		return "web_tool_receipt_mismatch"
	}
	if text != "" {
		return "web_tool_text_mismatch"
	}
	return ""
}

// While the stop is being committed a multi-turn conversation can still
// end at the preceding human message. Accept that shape for polling only.
// A different assistant, a sibling, a child or a broken chain never qualifies.
func waitingForAssistant(snapshot *nativeSourceSnapshot, parent string) bool {
	if parent == "" || len(snapshot.Messages) == 0 {
		return false
	}
	leaf := snapshot.Leaf
	if leaf == "" || leaf == parent {
		if nativeSnapshotHasMessage(snapshot, parent) {
			return false
		}
		var last struct {
			ID string `json:"uuid"`
		}
		if json.Unmarshal(snapshot.Messages[len(snapshot.Messages)-1], &last) != nil {
			return false
		}
		leaf = last.ID
	}
	branch, err := nativeSourceBranch(snapshot, leaf)
	if err != nil || string(branch[len(branch)-1].Fields["sender"]) != `"human"` {
		return false
	}
	if len(branch) == len(snapshot.Messages) {
		return !nativeSnapshotHasMessage(snapshot, parent)
	}
	// The assistant body may already be visible while the selected leaf
	// still refers to its direct parent. Require a fresh read in either case.
	full, err := nativeSourceBranch(snapshot, parent)
	return err == nil && len(full) == len(snapshot.Messages) && len(full) == len(branch)+1 &&
		full[len(full)-1].Parent == leaf && string(full[len(full)-1].Fields["sender"]) == `"assistant"`
}

// Compare the exact submitted receipt, including any user context. The web
// transport also accepts a plain string as a single text block.
func matchesStoppedReceipt(ctx context.Context, block NativeBlock, receipt nativeRecoveryReceipt, reader nativeRecoveryImageReader) bool {
	got := block.Extra["content"]
	if len(got) == 0 || string(got) == "null" || receipt.Content == nil {
		return false
	}
	want, err := json.Marshal(webNativeResultContent(receipt.Content))
	if err != nil {
		return false
	}
	if got[0] == '"' {
		var text string
		if json.Unmarshal(got, &text) != nil {
			return false
		}
		got, _ = json.Marshal(webNativeResultContent(text))
	}
	if sameNativeRawJSON(got, want) {
		return true
	}
	// A saved image may have been replaced by a file reference. Only read
	// it for an otherwise verified terminal snapshot and compare the bytes.
	if reader == nil || !bytes.Contains(got, []byte(`"file_uuid"`)) || !bytes.Contains(want, []byte(`"image"`)) {
		return false
	}
	media := nativeSourceMedia{reader: reader}
	if media.result(ctx, &block) != nil {
		return false
	}
	resolved, err := json.Marshal(webNativeResultContent(block.Field("content")))
	return err == nil && sameNativeRawJSON(resolved, want)
}

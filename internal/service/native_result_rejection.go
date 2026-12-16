package service

// PauseRejectedResults handles a receipt rejected at the adapter boundary.
// Match every call within the authenticated owner before touching a stream.
// An active consumer, an old receipt or an unknown call must remain untouched.
func (m *NativeManager) PauseRejectedResults(r NativeRequest, cause *NativeError) (NativeTurn, *NativeError) {
	if len(r.Results) == 0 {
		return NativeTurn{}, nil
	}
	m.mu.Lock()
	// A malformed retry can reach the parser before Run. Retain the same
	// terminal diagnosis even after its live call mappings have been released.
	if previous, ok := m.previousFailure(r.Owner, "call", r.Results[0].ID, true).(*NativeError); ok && previous.IsPaused() && previous.previousTurn != nil {
		turn := *previous.previousTurn
		matched := r.ResumeID == "" || r.ResumeID == turn.SessionID
		for _, result := range r.Results {
			other, ok := m.previousFailure(r.Owner, "call", result.ID, true).(*NativeError)
			matched = matched && ok && other.IsPaused() && other.previousTurn != nil && other.previousTurn.SessionID == turn.SessionID
		}
		if matched {
			m.mu.Unlock()
			return turn, previous
		}
	}
	id := m.calls[r.Owner+"\x00"+r.Results[0].ID]
	s := m.sessions[id]
	matched := s != nil && s.owner == r.Owner && (r.ResumeID == "" || r.ResumeID == id)
	for _, result := range r.Results {
		matched = matched && result.ID != "" && m.calls[r.Owner+"\x00"+result.ID] == id
	}
	m.mu.Unlock()
	if !matched || !s.mu.TryLock() {
		return NativeTurn{}, nil
	}
	defer s.mu.Unlock()
	if s.closed || r.PreviousResponseID != "" && r.PreviousResponseID != s.responseID {
		return NativeTurn{}, nil
	}
	for _, result := range r.Results {
		if !s.pending[result.ID] {
			return NativeTurn{}, nil
		}
	}

	failure := pauseNativeToolResult(cause)
	out := NativeTurn{SessionID: s.id, Account: s.account, ConversationID: s.conversationID(), StopReason: "tool_result_paused", NoModelUsage: true}
	preserveNativeSource(s.backend)
	s.recoveryRequestOmitted = len(r.OriginalRequest) > nativeRecoveryRequestLimit
	s.recoveryRequest = nil
	if !s.recoveryRequestOmitted {
		s.recoveryRequest = r.OriginalRequest
	}
	seen := make(map[string]bool, len(r.Results))
	for _, result := range r.Results {
		if !seen[result.ID] {
			s.keepReceipt(result, nativeReceiptNotSubmitted, s.pendingCalls[result.ID])
			seen[result.ID] = true
		}
	}
	// Persist the failed input and already accepted receipts before releasing
	// the session. drop sends the bounded, completion-scoped stop request.
	m.retainQuotaRecovery(s, s.id, failure)
	m.rememberFailure(s, failure, out.StopReason, r.RequestID)
	m.drop(s)
	return out, failure
}

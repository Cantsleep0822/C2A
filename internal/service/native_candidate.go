package service

import (
	"context"
	"maps"
	"time"

	"github.com/google/uuid"
)

func nativeCandidate(source *nativeSession, account string) *nativeSession {
	return &nativeSession{
		id: uuid.NewString(), owner: source.owner, account: account, model: source.model,
		reserved: true, pending: map[string]bool{}, closedBlocks: map[int]string{}, serverCalls: map[string]string{},
		toolCorrections: source.toolCorrections,
		recoveryReadIDs: maps.Clone(source.recoveryReadIDs),
	}
}

// The opening deadline does not own the live upstream completion. A verified
// tool can yield to the caller and receive its result in a later HTTP request.
func (m *NativeManager) openNativeCandidate(probe context.Context, s *nativeSession, parent string, r NativeRequest) error {
	streamCtx, cancel := context.WithCancel(context.Background())
	s.streamContext, s.cancel = streamCtx, cancel
	unlink := context.AfterFunc(probe, cancel)
	s.opening, s.generationStarted = true, time.Now()
	body, err := s.backend.Open(streamCtx, parent, r)
	s.stream = body
	if err != nil {
		unlink()
		return err
	}
	if body == nil {
		unlink()
		return forkError("generation_unconfirmed", "Candidate did not return a generation stream")
	}
	verified, err := verifyNativeForkStart(body, s.model)
	unlink()
	if err != nil {
		return err
	}
	s.stream = verified
	if probe.Err() != nil || streamCtx.Err() != nil {
		return forkError("generation_unconfirmed", "Candidate did not open a confirmed generation")
	}
	s.opening = false
	done := make(chan struct{})
	s.readerDone = done
	account, model := s.account, s.model
	s.events = readNativeEventsObserved(streamCtx, s.stream, done, func(event nativeWireEvent) {
		m.observeNativeQuota(account, model, event)
	})
	return nil
}

// Commit only after the candidate has yielded a usable turn. Transfer the
// reservation and the tool ID registrations before publishing a client call.
func (m *NativeManager) adoptNativeCandidate(s, candidate *nativeSession) {
	old, active := s.backend, s.opening || s.events != nil
	s.closeStream()
	m.releaseCompletion(s)
	m.mu.Lock()
	s.account, s.reserved = candidate.account, candidate.reserved
	for _, id := range candidate.callIDs {
		m.calls[s.owner+"\x00"+id] = s.id
	}
	s.callIDs = append(s.callIDs, candidate.callIDs...)
	m.mu.Unlock()

	s.backend, s.parent, s.parentKnown = candidate.backend, candidate.parent, candidate.parentKnown
	s.cancel, s.streamContext, s.readerDone = candidate.cancel, candidate.streamContext, candidate.readerDone
	s.stream, s.events, s.generationStarted = candidate.stream, candidate.events, candidate.generationStarted
	s.pending, s.pendingCalls, s.closedBlocks = candidate.pending, candidate.pendingCalls, candidate.closedBlocks
	s.metadata, s.serverCalls, s.serverPending, s.webCalls = candidate.metadata, candidate.serverCalls, candidate.serverPending, candidate.webCalls
	if !candidate.quotaContextActive {
		// A native branch starts a new completion with its own observations.
		s.webHistory = candidate.webHistory
	}
	// Evidence candidates can use only client tools. Keep the original web
	// records alongside the original receipts, without transferring a sandbox.
	s.paused, s.terminalToolPending = candidate.paused, candidate.terminalToolPending
	s.pendingForkTools, s.quotaContextActive = candidate.pendingForkTools, candidate.quotaContextActive
	s.contextToolIDs = candidate.contextToolIDs
	s.recoveryReadIDs = candidate.recoveryReadIDs
	s.toolCorrections = max(s.toolCorrections, candidate.toolCorrections)
	if candidate.lastClientCall != "" {
		s.lastClientCall = candidate.lastClientCall
	}
	if candidate.lastServerCall != "" {
		s.lastServerCall = candidate.lastServerCall
	}
	s.forkHeld, s.opening, s.restored, s.quotaFailure = false, false, false, nil
	s.closedPending = false
	s.last = time.Now()
	if old != nil {
		preserveNativeSource(old)
		m.cleanup.Add(1)
		go func() {
			defer m.cleanup.Done()
			closeNativeBackend(old, s.id, active)
		}()
	}
}

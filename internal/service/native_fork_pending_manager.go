package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"claude2api/internal/repository"
)

func (m *NativeManager) recoverNativePending(ctx context.Context, s *nativeSession, r NativeRequest, out NativeTurn, cause *NativeError, emit func(NativeEvent)) (NativeTurn, error) {
	if m.forkPending == nil || !m.forkPolicy.enabled || len(r.Results) != 1 || len(s.pendingCalls) != 1 ||
		r.ResultFollowup != "" || r.ResultContext != "" || len(out.Blocks) > 0 || len(s.metadata["container"]) > 0 || !s.parentKnown || len(s.serverPending) > 0 || ctx.Err() != nil {
		return out, cause
	}
	if _, ok := s.pendingCalls[r.Results[0].ID]; !ok {
		return out, cause
	}
	m.cooldownAfter(s, cause)
	started := time.Now()
	preserveNativeSource(s.backend)
	key := s.account + "\x00" + s.conversationID() + "\x00pending"
	m.mu.Lock()
	cached := time.Now().Before(m.forkCooldown[key])
	busy := m.forkActive >= 2
	if !cached && !busy {
		m.forkActive++
	}
	m.mu.Unlock()
	if cached || busy {
		return out, nativeForkUnavailable(cause, "pending_probe_deferred", 0, time.Since(started))
	}
	defer func() { m.mu.Lock(); m.forkActive--; m.mu.Unlock() }()
	probeCtx, cancel := context.WithTimeout(ctx, m.forkPolicy.budget)
	defer cancel()
	accounts, err := m.accounts(probeCtx)
	if err != nil {
		return out, nativeForkUnavailable(cause, "accounts_unavailable", 0, time.Since(started))
	}
	for _, a := range accounts {
		m.quotas.hydrate(a)
	}
	reason := "no_eligible_target"
	attempts := 0
	excluded := map[string]bool{s.account: true}
	for attempts < m.forkPolicy.attempts && probeCtx.Err() == nil {
		var eligible []repository.Account
		for _, a := range accounts {
			if !excluded[a.Email] {
				eligible = append(eligible, a)
			}
		}
		m.mu.Lock()
		accountID, chooseErr := m.chooseAccount(eligible, s.model, time.Now())
		if chooseErr == nil {
			m.busy[accountID]++
		}
		m.mu.Unlock()
		if chooseErr != nil {
			break
		}
		attempts++
		excluded[accountID] = true
		var target repository.Account
		for _, a := range eligible {
			if a.Email == accountID {
				target = a
				break
			}
		}
		candidate, parent, probeErr := m.forkPending(probeCtx, s.backend, target, s.parent, s.model, s.pendingCalls)
		submitted := false
		if probeErr == nil {
			if candidate == nil || parent == "" {
				probeErr = forkError("protocol", "Missing verified pending continuation")
			} else if reset := m.quotas.blocked(target, s.model, time.Now()); !reset.IsZero() {
				probeErr = quotaError(reset)
			} else {
				submitted = true
				probeErr = candidate.Submit(probeCtx, r.Results[0])
			}
		}
		if probeErr == nil && probeCtx.Err() != nil {
			probeErr = probeCtx.Err()
		}
		if probeErr == nil {
			old := s.backend
			s.closeStream()
			m.mu.Lock()
			if s.reserved {
				m.busy[s.account]--
				if m.busy[s.account] == 0 {
					delete(m.busy, s.account)
				}
			}
			s.account, s.backend, s.parent, s.reserved = accountID, candidate, parent, true
			m.notifyCapacity()
			m.mu.Unlock()
			s.quotaFailure = nil
			s.generationStarted = time.Now()
			s.parentKnown = true
			s.forkHeld = false
			s.terminalToolPending = false
			delete(s.pending, r.Results[0].ID)
			streamCtx, stop := context.WithCancel(context.Background())
			s.cancel = stop
			s.streamContext = streamCtx
			s.stream = candidate.Listen(streamCtx)
			done := make(chan struct{})
			s.readerDone = done
			openedAccount, openedModel := s.account, s.model
			s.events = readNativeEventsObserved(streamCtx, s.stream, done, func(e nativeWireEvent) {
				if e.Type == "message_limit" {
					m.quotas.observeMessageLimit(openedAccount, openedModel, e.MessageLimit, time.Now().UTC())
				}
			})
			s.closedBlocks = map[int]string{}
			m.cleanup.Add(1)
			go func() {
				defer m.cleanup.Done()
				if aborter, ok := old.(nativeCompletionAborter); ok {
					stopCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
					_ = aborter.Abort(stopCtx)
					stop()
				}
				old.Close()
			}()
			out.Account = accountID
			out.StopReason = ""
			out.ConversationID = s.conversationID()
			out.toolResultAccepted = true
			if emit != nil {
				emit(NativeEvent{Type: "ready", SessionID: s.id, Account: s.account, ConversationID: s.conversationID()})
			}
			slog.Info("[native] verified pending tool fork", "session", s.id, "attempts", attempts, "elapsed_ms", time.Since(started).Milliseconds())
			return m.readTurn(ctx, s, out, emit, true)
		}
		if candidate != nil {
			m.cleanup.Add(1)
			go func() {
				defer m.cleanup.Done()
				stopCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
				_ = candidate.Abort(stopCtx)
				stop()
				candidate.Close()
			}()
		}
		m.mu.Lock()
		m.busy[accountID]--
		if m.busy[accountID] == 0 {
			delete(m.busy, accountID)
		}
		m.notifyCapacity()
		m.mu.Unlock()
		var failure *NativeError
		if errors.As(probeErr, &failure) {
			reason = failure.Code
			if failure.Code == "upstream_rate_limited" {
				m.cooldownAfter(&nativeSession{account: accountID, model: s.model}, failure)
			}
		} else {
			reason = "timeout_or_interrupted"
		}
		// Any attempted submission may already have consumed the genuine result.
		// Never fan out another copy after an uncertain acknowledgement.
		if submitted {
			break
		}
	}
	m.mu.Lock()
	if m.forkCooldown == nil {
		m.forkCooldown = map[string]time.Time{}
	}
	if len(m.forkCooldown) >= 1024 {
		for k := range m.forkCooldown {
			delete(m.forkCooldown, k)
			break
		}
	}
	m.forkCooldown[key] = time.Now().Add(5 * time.Minute)
	m.mu.Unlock()
	slog.Info("[native] pending tool fork unavailable", "session", s.id, "reason", reason, "attempts", attempts, "elapsed_ms", time.Since(started).Milliseconds())
	return out, nativeForkUnavailable(cause, reason, attempts, time.Since(started))
}

package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"time"

	"claude2api/internal/repository"
)

func (m *NativeManager) recoverNativePending(ctx context.Context, s *nativeSession, r NativeRequest, out NativeTurn, cause *NativeError, emit func(NativeEvent)) (NativeTurn, error) {
	out.UpstreamQuotaObserved = cause.IsUpstreamQuota()
	if m.forkPending == nil || !m.forkPolicy.enabled || len(r.Results) != 1 || len(s.pendingCalls) != 1 ||
		r.ResultFollowup != "" || r.ResultContext != "" || len(out.Blocks) > 0 || nativeHasContainer(s.metadata["container"]) || !s.parentKnown || len(s.serverPending) > 0 || ctx.Err() != nil {
		return out, cause
	}
	if _, ok := s.pendingCalls[r.Results[0].ID]; !ok {
		return out, cause
	}
	m.cooldownAfter(s, cause)
	started := time.Now()
	preserveNativeSource(s.backend)
	if s.pendingForkTools.unavailable || !s.pendingForkTools.observed {
		return out, nativeForkUnavailable(cause, "tool_history_unavailable", 0, time.Since(started))
	}
	key := s.account + "\x00" + s.conversationID() + "\x00pending"
	m.mu.Lock()
	cached := time.Now().Before(m.forkCooldown[key].until)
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
	var receipt *nativeReceiptDelivery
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
		if probeErr == nil {
			if candidate == nil || parent == "" {
				probeErr = forkError("protocol", "Missing verified pending continuation")
			} else if reset := m.quotas.blocked(target, s.model, time.Now()); !reset.IsZero() {
				probeErr = quotaError(reset)
			} else {
				receipt = &nativeReceiptDelivery{Account: accountID, ConversationID: candidate.ConversationID(), Delivery: nativeReceiptUnconfirmed}
				probeErr = candidate.Submit(probeCtx, r.Results[0])
				if probeErr == nil {
					receipt.Delivery = nativeReceiptAccepted
				}
				s.keepCandidateReceipt(r.Results[0].ID, receipt)
			}
		}
		var streamCtx context.Context
		var stopStream context.CancelFunc
		var stream io.ReadCloser
		var events <-chan nativePacket
		var prefix []nativePacket
		if probeErr == nil {
			probeErr = probeCtx.Err()
		}
		if probeErr == nil {
			streamCtx, stopStream = context.WithCancel(context.Background())
			stream = candidate.Listen(streamCtx)
			openedAccount, openedModel := accountID, s.model
			events = readNativeEventsObserved(streamCtx, stream, nil, func(event nativeWireEvent) {
				if event.Type == "message_limit" {
					m.quotas.observeMessageLimit(openedAccount, openedModel, event.MessageLimit, time.Now().UTC())
				}
			})
			prefix, probeErr = m.awaitNativePendingOutput(probeCtx, s, candidate, parent, events)
			if probeErr == nil {
				probeErr = probeCtx.Err()
			}
		}
		if probeErr == nil {
			cancel() // The admitted stream has its own lifetime after the probe.
			out.QuotaSourceAccount, out.QuotaSourceConversationID, out.QuotaPhase = s.account, s.conversationID(), cause.QuotaPhase
			if out.QuotaPhase == "" {
				out.QuotaPhase = nativeQuotaToolResultUnconfirmed
			}
			out.ContinuationMode = "native_pending_fork"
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
			s.pendingForkTools.enforced = true
			delete(s.pending, r.Results[0].ID)
			delete(s.pendingCalls, r.Results[0].ID)
			s.cancel = stopStream
			s.streamContext = streamCtx
			s.stream = stream
			done := make(chan struct{})
			s.readerDone = done
			s.events = replayNativePendingOutput(streamCtx, prefix, events, done)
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
			out.generationStarted = true
			if emit != nil {
				emit(NativeEvent{Type: "ready", SessionID: s.id, Account: s.account, ConversationID: s.conversationID(), ContinuationMode: out.ContinuationMode})
			}
			out, readErr := m.readTurn(ctx, s, out, emit, true, r.Observe)
			if readErr == nil && ctx.Err() == nil {
				slog.Info("[native] verified pending tool fork", "session", s.id, "attempts", attempts, "stop_reason", out.StopReason, "elapsed_ms", time.Since(started).Milliseconds())
			}
			return out, readErr
		}
		if stopStream != nil {
			stopStream()
			_ = stream.Close()
		}
		if candidate != nil {
			if receipt != nil {
				preserveNativeSource(candidate)
			}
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
		// A failed confirmation can follow an accepted or ambiguous submission.
		// The receipt belongs to that attempt and must never be sent again.
		if receipt != nil {
			break
		}
	}
	m.mu.Lock()
	if m.forkCooldown == nil {
		m.forkCooldown = map[string]nativeForkCooldown{}
	}
	if len(m.forkCooldown) >= 1024 {
		for k := range m.forkCooldown {
			delete(m.forkCooldown, k)
			break
		}
	}
	m.forkCooldown[key] = nativeForkCooldown{until: time.Now().Add(5 * time.Minute), reason: reason}
	m.mu.Unlock()
	slog.Info("[native] pending tool fork unavailable", "session", s.id, "reason", reason, "attempts", attempts, "elapsed_ms", time.Since(started).Milliseconds())
	failure := nativeForkUnavailable(cause, reason, attempts, time.Since(started))
	failure.candidateReceipt = receipt
	if receipt != nil && receipt.Delivery == nativeReceiptAccepted {
		failure.Message += "; a candidate accepted the tool result before new output could be confirmed"
	}
	return out, failure
}

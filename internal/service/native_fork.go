package service

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"
	"strconv"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"github.com/google/uuid"
)

type nativeForkFactory func(context.Context, NativeBackend, *repository.NativeContinuation, repository.Account, string, string) (NativeBackend, string, error)

type nativeForkPolicy struct {
	enabled         bool
	contextRecovery bool
	budget          time.Duration
	attempts        int
	quotaAttempts   int // Only for private evidence reads stopped by a confirmed quota limit.
}

type nativeForkCooldown struct {
	until  time.Time
	reason string
}

func loadNativeForkPolicy() nativeForkPolicy {
	p := nativeForkPolicy{
		enabled: true, contextRecovery: os.Getenv("NATIVE_QUOTA_CONTEXT_RECOVERY") != "false",
		budget: 8 * time.Second, attempts: 2, quotaAttempts: 4,
	}
	if os.Getenv("NATIVE_QUOTA_FORK") == "false" {
		p.enabled = false
	}
	if n, err := strconv.Atoi(os.Getenv("NATIVE_QUOTA_FORK_TIMEOUT_MS")); err == nil && n >= 250 && n <= 30000 {
		p.budget = time.Duration(n) * time.Millisecond
	}
	if n, err := strconv.Atoi(os.Getenv("NATIVE_QUOTA_FORK_ATTEMPTS")); err == nil && n >= 1 && n <= 4 {
		p.attempts, p.quotaAttempts = n, n
	}
	return p
}

func (m *NativeManager) canFork(s *nativeSession) bool {
	return m.forkBackend != nil && m.forkPolicy.enabled && s.events == nil && len(s.pending) == 0 &&
		len(s.serverPending) == 0 && !s.paused && (s.parentKnown || s.completed != nil) && s.parent != ""
}

func newNativeForkBackend(ctx context.Context, original NativeBackend, saved *repository.NativeContinuation, target repository.Account, parent, model string) (NativeBackend, string, error) {
	source, ok := original.(*claudeNativeBackend)
	if wrapped, yes := original.(*nativePendingBackend); yes {
		source, ok = wrapped.claudeNativeBackend, true
	}
	if !ok {
		if saved == nil {
			return nil, "", forkError("source", "Source conversation is unavailable")
		}
		account, err := AccountByEmailContext(ctx, saved.Account)
		if err != nil || account == nil || !AccountUsable(account) || account.OrgUUID != saved.OrganizationID {
			return nil, "", forkError("source", "Cannot authenticate the retained source conversation")
		}
		client := newClaudeAI(SessionKey(account), config.Get().Proxy, account.Email, 0, account.OrgUUID)
		defer client.client.CloseIdleConnections()
		source = &claudeNativeBackend{client: client, conversation: saved.ConversationID}
	}
	if target.OrgUUID == "" {
		return nil, "", forkError("organization", "Target account organization has not been synchronized")
	}
	client := newClaudeAI(SessionKey(&target), config.Get().Proxy, target.Email, 0, target.OrgUUID)
	// Do not create an empty legacy conversation first: PerformAction creates
	// this UUID itself. No warm-up/model probe is added to every normal turn.
	candidate := &claudeNativeBackend{client: client, conversation: uuid.NewString(), deleteChat: config.Get().ChatDelete}
	leaf, err := candidate.copyNativeBranch(ctx, source, parent)
	if err != nil {
		// A timeout may mean the server is still copying. Do not race it with
		// DELETE; leave the candidate for upstream diagnostics, close transport.
		client.client.CloseIdleConnections()
		slog.Info("[native] fork candidate not committed", "candidate_account", target.Email, "candidate_conversation", candidate.conversation)
		return nil, "", err
	}
	// Reapply declared tool settings on Open. A fork's model is not inherited;
	// Open always explicitly supplies the original canonical model.
	return candidate, leaf, nil
}

// The source checkpoint is already claimed. Verify the candidate's first
// usable turn before binding it or publishing any of its events.
func (m *NativeManager) forkCompletion(ctx context.Context, s *nativeSession, saved *repository.NativeContinuation, r NativeRequest, cause *NativeError, emit func(NativeEvent)) (NativeTurn, error) {
	started := time.Now()
	s.forkHeld = true
	preserveNativeSource(s.backend)
	failed := NativeTurn{SessionID: s.id, Account: s.account, ConversationID: s.conversationID(), StopReason: nativeQuotaPausedStop,
		UpstreamQuotaObserved: cause.IsUpstreamQuota()}
	if cause.QuotaPhase == "" {
		cause.QuotaPhase = nativeQuotaBeforeGeneration
	}
	forkCtx, cancel := context.WithTimeout(ctx, m.forkPolicy.budget)
	defer cancel()
	key := s.account + "\x00" + s.conversationID() + "\x00" + s.model
	if saved != nil {
		key = s.account + "\x00" + saved.ConversationID + "\x00" + s.model
	}
	m.mu.Lock()
	cached := m.forkCooldown[key]
	until := cached.until
	busy := m.forkActive >= 2
	if !busy && !time.Now().Before(until) {
		m.forkActive++
	}
	m.mu.Unlock()
	if time.Now().Before(until) {
		return failed, pauseNativeQuota(nativeForkUnavailable(cause, cached.reason, 0, time.Since(started)))
	}
	if busy {
		return failed, pauseNativeQuota(nativeForkUnavailable(cause, "migration_capacity", 0, time.Since(started)))
	}
	defer func() { m.mu.Lock(); m.forkActive--; m.mu.Unlock() }()
	accounts, err := m.accounts(forkCtx)
	if err != nil {
		return failed, pauseNativeQuota(nativeForkUnavailable(cause, "accounts_unavailable", 0, time.Since(started)))
	}
	for _, a := range accounts {
		m.quotas.hydrate(a)
	}
	attempts := 0
	reason := "no_eligible_target"
	excluded := map[string]bool{s.account: true}
	for attempts < m.forkPolicy.attempts && forkCtx.Err() == nil {
		m.mu.Lock()
		var eligible []repository.Account
		for _, a := range accounts {
			if !excluded[a.Email] {
				eligible = append(eligible, a)
			}
		}
		accountID, chooseErr := m.chooseAccount(eligible, s.model, time.Now(), nativeAccountUse{extended: r.Thinking.Explicit, recovery: true})
		if chooseErr == nil {
			m.busy[accountID]++
		}
		m.mu.Unlock()
		if chooseErr != nil {
			break
		}
		excluded[accountID] = true
		attempts++
		var target repository.Account
		for _, a := range eligible {
			if a.Email == accountID {
				target = a
				break
			}
		}
		candidate := nativeCandidate(s, accountID)
		backend, parent, copyErr := m.forkBackend(forkCtx, s.backend, saved, target, s.parent, s.model)
		candidate.backend, candidate.parent = backend, parent
		candidate.system, candidate.tools, candidate.managed, candidate.freeform = r.System, r.Tools, r.Managed, r.Freeform
		candidate.contextToolIDs = s.contextToolIDs
		if copyErr == nil {
			if backend == nil || parent == "" {
				copyErr = forkError("protocol", "Native fork returned no verified parent")
			} else if reset := m.quotas.blocked(target, s.model, time.Now()); !reset.IsZero() {
				copyErr = quotaError(reset)
			} else {
				copyErr = m.openNativeCandidate(forkCtx, candidate, parent, r)
			}
		}
		if copyErr == nil {
			cancel() // Opening is verified; generation has the usual turn deadline.
			turn, readErr := m.readForkTurn(ctx, s, candidate, r, cause, emit)
			if readErr == nil {
				turn.UpstreamQuotaObserved = failed.UpstreamQuotaObserved
				slog.Info("[native] verified server-side branch fork", "session", s.id, "attempts", attempts,
					"elapsed_ms", time.Since(started).Milliseconds(), "stop_reason", turn.StopReason, "thinking_validation", "exported_fields_only")
				return turn, nil
			}
			m.drop(candidate)
			// A generation began on B. Never submit the same turn to another
			// candidate automatically, even when its first response was unusable.
			reason = "candidate_turn_unconfirmed"
			var failure *NativeError
			if errors.As(readErr, &failure) {
				reason = failure.Code
				failed.UpstreamQuotaObserved = failed.UpstreamQuotaObserved || failure.IsUpstreamQuota()
				m.cooldownAfter(candidate, failure)
			}
			break
		}
		m.drop(candidate)
		var failure *NativeError
		if errors.As(copyErr, &failure) {
			reason = failure.Code
			failed.UpstreamQuotaObserved = failed.UpstreamQuotaObserved || failure.IsUpstreamQuota()
			if failure.IsUpstreamQuota() || failure.setupDenial != "" {
				m.cooldownAfter(&nativeSession{account: accountID, model: s.model}, failure)
			}
			if (failure.NoRetry && failure.setupDenial == "") || failure.Code == "upstream_connection_error" || failure.Code == "native_protocol_error" || failure.Code == "native_fork_generation_unconfirmed" {
				break
			}
		} else {
			reason = "timeout_or_interrupted"
			break
		}
	}
	// Negative cache is per source conversation/model, bounded in size. A
	// repeated SDK retry never fans out across the whole account pool.
	m.mu.Lock()
	if m.forkCooldown == nil {
		m.forkCooldown = map[string]nativeForkCooldown{}
	}
	if len(m.forkCooldown) >= 1024 {
		for k, v := range m.forkCooldown {
			if time.Now().After(v.until) {
				delete(m.forkCooldown, k)
			}
		}
		if len(m.forkCooldown) >= 1024 {
			for k := range m.forkCooldown {
				delete(m.forkCooldown, k)
				break
			}
		}
	}
	m.forkCooldown[key] = nativeForkCooldown{until: time.Now().Add(5 * time.Minute), reason: reason}
	m.mu.Unlock()
	s.forkHeld = true
	preserveNativeSource(s.backend)
	slog.Info("[native] source retained after unavailable native fork", "session", s.id, "reason", reason, "attempts", attempts, "elapsed_ms", time.Since(started).Milliseconds())
	return failed, pauseNativeQuota(nativeForkUnavailable(cause, reason, attempts, time.Since(started)))
}

func (m *NativeManager) readForkTurn(ctx context.Context, s, candidate *nativeSession, r NativeRequest, cause *NativeError, emit func(NativeEvent)) (NativeTurn, error) {
	var buffered []NativeEvent
	var buffer func(NativeEvent)
	if emit != nil {
		buffer = func(event NativeEvent) {
			event.Block.Extra = maps.Clone(event.Block.Extra)
			event.Metadata = maps.Clone(event.Metadata)
			buffered = append(buffered, event)
		}
	}
	out := NativeTurn{SessionID: s.id, Account: candidate.account, ConversationID: candidate.conversationID()}
	if annotated, ok := candidate.backend.(interface{ omittedNativeTools() []string }); ok {
		out.OmittedTools = annotated.omittedNativeTools()
	}
	out, err := m.readTurn(ctx, candidate, out, buffer, false, r.Observe)
	s.toolCorrections = max(s.toolCorrections, candidate.toolCorrections)
	if err != nil || ctx.Err() != nil || !nativeHasAnswer(out.Blocks) {
		if out.managedToolRan || len(candidate.webCalls) != 0 || len(candidate.serverCalls) != 0 {
			// B may already have performed hosted work. Keep its evidence
			// available and do not advertise the original turn for replay.
			preserveNativeSource(candidate.backend)
			candidate.recoveryRequest, candidate.recoveryRequestOmitted = s.recoveryRequest, s.recoveryRequestOmitted
			evidenceCause := *cause
			evidenceCause.QuotaPhase = nativeQuotaToolResultUnconfirmed
			if out.toolResultAccepted {
				evidenceCause.QuotaPhase = nativeQuotaAfterToolResult
			}
			m.retainQuotaRecovery(candidate, s.id, &evidenceCause, out.Blocks...)
		}
		if err == nil {
			err = forkError("generation_unconfirmed", "Candidate ended without a usable turn")
		}
		return out, err
	}
	out.ContinuationMode = "native_fork"
	out.QuotaSourceAccount, out.QuotaSourceConversationID, out.QuotaPhase = s.account, s.conversationID(), cause.QuotaPhase
	m.adoptNativeCandidate(s, candidate)
	s.system, s.tools, s.managed, s.freeform, s.thinking = r.System, r.Tools, r.Managed, r.Freeform, r.Thinking
	s.priorSystems, s.lastResultSystemBytes = nil, 0
	s.nextTools = nil
	s.receipts, s.receiptBytes, s.receiptToolBytes, s.receiptsTruncated =
		candidate.receipts, candidate.receiptBytes, candidate.receiptToolBytes, candidate.receiptsTruncated
	s.recoveryTask = m.recoveryTask(r)
	if emit != nil {
		emit(NativeEvent{Type: "ready", SessionID: s.id, Account: s.account, ConversationID: s.conversationID(),
			ContinuationMode: out.ContinuationMode, OmittedTools: out.OmittedTools})
		for _, event := range buffered {
			emit(event)
		}
	}
	return out, nil
}

func preserveNativeSource(backend NativeBackend) {
	if b, ok := backend.(*claudeNativeBackend); ok {
		b.deleteChat = false
	}
	if b, ok := backend.(*nativePendingBackend); ok {
		b.deleteChat = false
	}
}

func nativeForkUnavailable(cause *NativeError, reason string, attempts int, elapsed time.Duration) *NativeError {
	copy := *cause
	copy.RecoveryBlockedReason = reason
	copy.Message += "; native fork unavailable (" + reason + "); original conversation retained, no history prompt was sent"
	copy.Details = map[string]int{"native_fork_attempts": attempts, "native_fork_elapsed_ms": int(elapsed.Milliseconds())}
	return &copy
}

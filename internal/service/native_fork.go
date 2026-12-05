package service

import (
	"context"
	"errors"
	"io"
	"log/slog"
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
}

func loadNativeForkPolicy() nativeForkPolicy {
	p := nativeForkPolicy{
		enabled: true, contextRecovery: os.Getenv("NATIVE_QUOTA_CONTEXT_RECOVERY") != "false",
		budget: 8 * time.Second, attempts: 2,
	}
	if os.Getenv("NATIVE_QUOTA_FORK") == "false" {
		p.enabled = false
	}
	if n, err := strconv.Atoi(os.Getenv("NATIVE_QUOTA_FORK_TIMEOUT_MS")); err == nil && n >= 250 && n <= 30000 {
		p.budget = time.Duration(n) * time.Millisecond
	}
	if n, err := strconv.Atoi(os.Getenv("NATIVE_QUOTA_FORK_ATTEMPTS")); err == nil && n >= 1 && n <= 3 {
		p.attempts = n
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

// forkCompletion is called only after an explicit quota rejection at a stable
// turn boundary. The source checkpoint has already been claimed. Neither the
// session binding nor the public call-ID map changes until B opens successfully.
func (m *NativeManager) forkCompletion(ctx context.Context, s *nativeSession, saved *repository.NativeContinuation, r NativeRequest, cause *NativeError) (io.ReadCloser, error) {
	started := time.Now()
	s.forkHeld = true
	preserveNativeSource(s.backend)
	forkCtx, cancel := context.WithTimeout(ctx, m.forkPolicy.budget)
	defer cancel()
	key := s.account + "\x00" + s.conversationID() + "\x00" + s.model
	if saved != nil {
		key = s.account + "\x00" + saved.ConversationID + "\x00" + s.model
	}
	m.mu.Lock()
	until := m.forkCooldown[key]
	busy := m.forkActive >= 2
	if !busy && !time.Now().Before(until) {
		m.forkActive++
	}
	m.mu.Unlock()
	if time.Now().Before(until) {
		return nil, nativeForkUnavailable(cause, "cached_unavailable", 0, time.Since(started))
	}
	if busy {
		return nil, nativeForkUnavailable(cause, "migration_capacity", 0, time.Since(started))
	}
	defer func() { m.mu.Lock(); m.forkActive--; m.mu.Unlock() }()
	accounts, err := m.accounts(forkCtx)
	if err != nil {
		return nil, nativeForkUnavailable(cause, "accounts_unavailable", 0, time.Since(started))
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
		accountID, chooseErr := m.chooseAccount(eligible, s.model, time.Now())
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
		candidate, parent, copyErr := m.forkBackend(forkCtx, s.backend, saved, target, s.parent, s.model)
		var body io.ReadCloser
		if copyErr == nil {
			if candidate == nil || parent == "" {
				copyErr = forkError("protocol", "Native fork returned no verified parent")
			} else if reset := m.quotas.blocked(target, s.model, time.Now()); !reset.IsZero() {
				copyErr = quotaError(reset)
			} else {
				// The migration budget bounds connection establishment, not the
				// lifetime of B's generation or its later local tool executions.
				openCtx, openCancel := context.WithCancel(ctx)
				stopDeadline := context.AfterFunc(forkCtx, openCancel)
				body, copyErr = candidate.Open(openCtx, parent, r)
				if copyErr == nil {
					opened := body
					body, copyErr = verifyNativeForkStart(opened, r.Model)
					if copyErr != nil {
						opened.Close()
					}
				}
				stopDeadline()
				if copyErr == nil && forkCtx.Err() != nil {
					copyErr = forkCtx.Err()
				}
				if copyErr == nil && openCtx.Err() != nil {
					copyErr = openCtx.Err()
				}
				if copyErr == nil {
					body = &nativeForkBody{ReadCloser: body, cancel: openCancel, attempts: attempts, elapsed: time.Since(started)}
				} else {
					openCancel()
				}
			}
		}
		if copyErr == nil {
			old := s.backend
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
			if old != nil {
				preserveNativeSource(old)
				m.cleanup.Add(1)
				go func() { defer m.cleanup.Done(); old.Close() }()
			}
			s.forkHeld = false
			return body, nil
		}
		if body != nil {
			body.Close()
		}
		if candidate != nil {
			// Open may have reached the server despite a transport error. Stop
			// only its own completion asynchronously, never retry that send.
			m.cleanup.Add(1)
			go func(b NativeBackend) {
				defer m.cleanup.Done()
				if aborter, ok := b.(nativeCompletionAborter); ok {
					stopCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
					_ = aborter.Abort(stopCtx)
					stop()
				}
				b.Close()
			}(candidate)
		}
		m.mu.Lock()
		m.busy[accountID]--
		if m.busy[accountID] == 0 {
			delete(m.busy, accountID)
		}
		m.notifyCapacity()
		m.mu.Unlock()
		var failure *NativeError
		if errors.As(copyErr, &failure) {
			reason = failure.Code
			if failure.Code == "upstream_rate_limited" {
				m.cooldownAfter(&nativeSession{account: accountID, model: s.model}, failure)
			}
			if failure.Code == "upstream_connection_error" || failure.Code == "native_protocol_error" || failure.Code == "native_fork_generation_unconfirmed" {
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
		m.forkCooldown = map[string]time.Time{}
	}
	if len(m.forkCooldown) >= 1024 {
		for k, v := range m.forkCooldown {
			if time.Now().After(v) {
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
	m.forkCooldown[key] = time.Now().Add(5 * time.Minute)
	m.mu.Unlock()
	s.forkHeld = true
	preserveNativeSource(s.backend)
	slog.Info("[native] source retained after unavailable native fork", "session", s.id, "reason", reason, "attempts", attempts, "elapsed_ms", time.Since(started).Milliseconds())
	return nil, nativeForkUnavailable(cause, reason, attempts, time.Since(started))
}

type nativeForkBody struct {
	io.ReadCloser
	cancel   context.CancelFunc
	attempts int
	elapsed  time.Duration
}

func (b *nativeForkBody) Close() error { b.cancel(); return b.ReadCloser.Close() }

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
	copy.Message += "; native fork unavailable (" + reason + "); original conversation retained, no history prompt was sent"
	copy.Details = map[string]int{"native_fork_attempts": attempts, "native_fork_elapsed_ms": int(elapsed.Milliseconds())}
	return &copy
}

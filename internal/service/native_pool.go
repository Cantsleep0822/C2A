package service

import (
	"context"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
)

// Refresh stale metadata on demand, at most once per account per minute.
// Never change credentials, mark an account expired or replay a generation.
func refreshNativeModels(ctx context.Context, account repository.Account) bool {
	client := NewClaudeAI(SessionKey(&account), config.Get().Proxy, account.Email, account.OrgUUID)
	client.requestContext = ctx
	defer client.client.CloseIdleConnections()
	info, err := client.GetUserInfo()
	if err != nil || info == nil || info.Email != account.Email || len(info.Models) == 0 {
		return false
	}
	now := time.Now().UTC()
	return repository.SaveAccountValidation(ctx, account, repository.Account{Status: "active", OrgUUID: info.OrgUUID,
		SubscriptionPlan: info.SubscriptionPlan, Models: info.Models, ModelsUpdatedAt: &now}, false)
}

func (m *NativeManager) refreshMissingModels(ctx context.Context, accounts []repository.Account, model string) ([]repository.Account, error) {
	if m.refreshModels == nil {
		return accounts, nil
	}
	for _, a := range accounts {
		if AccountUsable(&a) && AccountSupportsModel(&a, model) {
			return accounts, nil
		}
	}
	refreshCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	refreshed, attempts := false, 0
	for _, a := range accounts {
		if !AccountUsable(&a) || (a.ModelsUpdatedAt != nil && time.Since(*a.ModelsUpdatedAt) < 5*time.Minute) {
			continue
		}
		m.mu.Lock()
		if m.lastRefresh == nil {
			m.lastRefresh = map[string]time.Time{}
		}
		due := time.Since(m.lastRefresh[a.Email]) >= time.Minute
		if due {
			m.lastRefresh[a.Email] = time.Now()
		}
		m.mu.Unlock()
		if !due {
			continue
		}
		refreshed = m.refreshModels(refreshCtx, a) || refreshed
		attempts++
		if attempts >= 2 || refreshCtx.Err() != nil {
			break
		}
	}
	if refreshed {
		updated, err := m.accounts(ctx)
		if err != nil {
			return nil, &NativeError{Status: 503, Code: "native_database_unavailable", Message: "Cannot reload account model records after refresh", RetryAfter: 5}
		}
		return updated, nil
	}
	return accounts, nil
}

// Official quota deadlines remain valid until reset, including after restart.
func nativeQuotaReset(a repository.Account, now time.Time) time.Time {
	var reset time.Time
	if a.UsageUpdatedAt == nil {
		return reset
	}
	for _, limit := range usageLimits(a.Usage, *a.UsageUpdatedAt, now) {
		if limit.Scope == "all" && limit.Until.After(reset) {
			reset = limit.Until
		}
	}
	return reset
}

func (m *NativeManager) accountReason(a repository.Account, model string, now time.Time) (string, time.Time) {
	if !AccountUsable(&a) {
		return "unusable", time.Time{}
	}
	if a.SubscriptionPlan == "" || len(AccountModels(&a)) == 0 {
		return "models_unknown", time.Time{}
	}
	if model != "" && !AccountSupportsModel(&a, model) {
		return "model_unavailable", time.Time{}
	}
	if reset := m.quotas.blocked(a, model, now); !reset.IsZero() {
		return "quota", reset
	}
	if until := m.cooldown[a.Email]; now.Before(until) {
		return "cooldown", until
	}
	if m.busy[a.Email] >= m.maxPerAccount {
		return "busy", now.Add(2 * time.Second)
	}
	return "ready", time.Time{}
}

func (m *NativeManager) cooldownAfter(s *nativeSession, e *NativeError) {
	if e.setupDenial != "" {
		m.rememberSetupDenial(s.account, e.setupDenial, time.Now(), e.setupAccountRevision)
		return
	}
	if e.Code == "upstream_rate_limited" {
		now := time.Now().UTC()
		if e.quotaUsage != nil {
			m.quotas.observeUsage(s.account, e.quotaUsage, now)
		}
		hints := e.quotaHints
		if len(hints) == 0 && e.RetryAfter > 0 {
			hints = []repository.AccountRateLimit{{Scope: "all", Until: now.Add(time.Duration(e.RetryAfter) * time.Second), ObservedAt: now, Source: "retry_after"}}
		}
		until := m.quotas.observeLimit(s.account, s.model, hints, now)
		e.RetryAfter = max(1, int(until.Sub(now).Seconds()+0.999))
		e.QuotaRetryAt = until
		e.Message += "; this account may be eligible again at " + until.UTC().Format(time.RFC3339)
		return
	}
	if e.Code == "native_continuation_database_unavailable" ||
		(e.Status != 429 && e.Status != 529 && e.Status != 503 && e.Code != "upstream_connection_error") {
		return
	}
	if e.RetryAfter <= 0 {
		e.RetryAfter = 5
		if e.Status == 429 {
			e.RetryAfter = 60
		}
	}
	until := time.Now().Add(time.Duration(e.RetryAfter) * time.Second)
	m.mu.Lock()
	if until.After(m.cooldown[s.account]) {
		m.cooldown[s.account] = until
	}
	m.mu.Unlock()
}

// A delay is not proof of account exhaustion. Only use a scoped provider
// window or an explicit usage stop as evidence for that distinction.
func (e *NativeError) limitSource(model string) string {
	if e.limitStage == "usage_limit" || e.upstreamLabel == "message_limit_error" ||
		e.upstreamLabel == "usage_limit" || e.upstreamLabel == "usage_limit_error" {
		return "usage_limit"
	}
	if u := e.quotaUsage; u != nil && !u.OverageInUse && u.Type != "within_limit" {
		if u.Type == "exceeded_limit" && len(u.Windows) == 0 {
			return "usage_limit"
		}
		for key, w := range u.Windows {
			if scope, known := quotaScope(key); known && quotaApplies(scope, model) && w.Status == "exceeded_limit" {
				return "usage_window"
			}
		}
	}
	source := "fallback"
	for _, hint := range e.quotaHints {
		if quotaApplies(hint.Scope, model) {
			if hint.Source == "usage_window" {
				return "usage_window"
			}
			if hint.Source == "official_reset" || hint.Source == "retry_after" && source == "fallback" {
				source = hint.Source
			}
		}
	}
	return source
}

func (e *NativeError) unscopedThrottle(model string) bool {
	if !e.IsUpstreamQuota() {
		return false
	}
	source := e.limitSource(model)
	return source != "usage_limit" && source != "usage_window"
}

// Retry once on this same unopened conversation only for a definite HTTP
// refusal with a short explicit delay, inside the existing opening budget.
// No retry of a tool submission, SSE error, quota stop or network failure.
func (m *NativeManager) waitForRejectedOpening(ctx context.Context, s *nativeSession, e *NativeError, reader *nativeQuotaContextReader) bool {
	if e.NoRetry || e.limitStage != "completion" || !e.unscopedThrottle(s.model) ||
		e.limitSource(s.model) != "retry_after" || e.RetryAfter < 1 || e.RetryAfter > 2 ||
		s.stream != nil || reader.calls != 0 || reader.receiptAccepted || ctx.Err() != nil {
		return false
	}
	delay := time.Duration(e.RetryAfter) * time.Second
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) < delay+time.Second {
		return false
	}
	// The HTTP refusal left no stream. Release only that opening context.
	// The indexed originals still belong to this candidate's first turn.
	if s.cancel != nil {
		s.cancel()
		s.cancel, s.streamContext = nil, nil
	}
	s.opening = false
	m.cooldownAfter(s, e)
	reader.observe.record(NativeObservation{Stage: "recovery_throttle_wait", Attempt: reader.attempt,
		LimitStage: e.limitStage, LimitSource: "retry_after", RetrySeconds: e.RetryAfter, Status: e.Status})
	select {
	case <-ctx.Done():
		return false
	case <-m.stop:
		return false
	case <-time.After(delay):
		return ctx.Err() == nil && m.quotas.blocked(repository.Account{Email: s.account}, s.model, time.Now()).IsZero()
	}
}

func (m *NativeManager) observeNativeQuota(account, model string, e nativeWireEvent) {
	now := time.Now().UTC()
	if e.Type == "message_limit" {
		m.quotas.observeMessageLimit(account, model, e.MessageLimit, now)
	}
	if nativeStopError(e.stopReason()) != nil {
		m.quotas.observeLimit(account, model, e.quotaHints, now)
	}
	if e.Type == "error" {
		if failure, ok := nativeStreamError(e.Error.Type).(*NativeError); ok && failure.IsUpstreamQuota() {
			if e.quotaUsage != nil {
				m.quotas.observeUsage(account, e.quotaUsage, now)
			}
			m.quotas.observeLimit(account, model, e.quotaHints, now)
		}
	}
}

type nativeAccountUse struct {
	create, extended, recovery bool
}

type nativeSetupWindow struct {
	create, extended time.Time
	accountRevision  time.Time
}

func (d nativeSetupWindow) forRevision(revision time.Time) nativeSetupWindow {
	if !d.accountRevision.IsZero() && !d.accountRevision.Equal(revision) {
		return nativeSetupWindow{}
	}
	return d
}

func (d nativeSetupWindow) until(use nativeAccountUse) time.Time {
	if use.create && (!use.extended || d.create.After(d.extended)) {
		return d.create
	}
	if use.extended {
		return d.extended
	}
	return time.Time{}
}

func (m *NativeManager) pruneSetupDenials(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for account, denial := range m.setupDenied {
		if !denial.create.After(now) && !denial.extended.After(now) {
			delete(m.setupDenied, account)
		}
	}
}

func (m *NativeManager) rememberSetupDenial(account string, stage nativeSetupStage, now, revision time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.setupDenied == nil {
		m.setupDenied = make(map[string]nativeSetupWindow)
	}
	denial := m.setupDenied[account].forRevision(revision)
	denial.accountRevision = revision
	// A short, operation-specific memory stops concurrent workflows from
	// repeating a denial. Existing branches and quota data stay independent.
	until := now.Add(5 * time.Minute)
	if stage == nativeConversationSetup {
		denial.create = until
	} else {
		denial.extended = until
	}
	m.setupDenied[account] = denial
}

// chooseAccount is called with m.mu held; no database or network I/O here.
func (m *NativeManager) chooseAccount(accounts []repository.Account, model string, now time.Time, use nativeAccountUse) (string, error) {
	counts := map[string]int{"total": len(accounts)}
	chosen := ""
	chosenIndex := -1
	var bestShare float64
	var earliest time.Time
	for offset := range accounts {
		index := (m.nextAccount + offset) % len(accounts)
		account := accounts[index]
		reason, until := m.accountReason(account, model, now)
		if reason == "ready" || reason == "busy" {
			if deniedUntil := m.setupDenied[account.Email].forRevision(account.UpdatedAt).until(use); deniedUntil.After(now) {
				reason, until = "setup_denied", time.Time{}
			}
		}
		counts[reason]++
		if !until.IsZero() && (earliest.IsZero() || until.Before(earliest)) {
			earliest = until
		}
		if reason != "ready" {
			continue
		}
		var share float64
		if use.recovery {
			// Spread parallel recoveries across the remaining quota. A busy
			// slot can consume it before the next usage snapshot arrives.
			share = (1 - m.quotas.recoveryUtilization(account, model, now)) / float64(1+m.busy[account.Email])
		}
		if chosen == "" || share > bestShare || share == bestShare && m.busy[account.Email] < m.busy[chosen] {
			chosen = account.Email
			chosenIndex = index
			bestShare = share
		}
	}
	if chosen != "" {
		// Rotate equal-load candidates so short sequential requests do not
		// repeatedly drain the first account. Existing sessions stay pinned.
		m.nextAccount = (chosenIndex + 1) % len(accounts)
		return chosen, nil
	}
	e := &NativeError{Status: 503, Code: "native_accounts_missing", Message: "No accounts are stored in the database; import an account in the dashboard", Details: counts}
	switch {
	case len(accounts) == 0:
	case counts["busy"] > 0:
		e.Status, e.Code, e.Message = 429, "native_accounts_busy", "Eligible account completion slots are occupied by active generation or pending tool results; finish those calls or retry shortly"
	case counts["cooldown"] > 0:
		e.Status, e.Code, e.Message = 429, "native_accounts_cooling_down", "Eligible accounts are temporarily cooling down after an upstream error; this does not mean their session keys expired"
	case counts["quota"] > 0:
		e.Status, e.Code, e.Message = 429, "native_quota_exceeded", "Eligible accounts are temporarily rate limited; retry after the indicated reset or backoff deadline"
	case counts["setup_denied"] > 0:
		e.Status, e.Code, e.Message, e.NoRetry = 403, "native_account_setup_denied", "Claude.ai denied the required setup operation for the eligible accounts", true
	case counts["models_unknown"] > 0:
		e.Code, e.Message = "native_models_unsynced", "Account model records are missing; refresh accounts in the dashboard to synchronize available models"
	case counts["model_unavailable"] > 0:
		e.Status, e.Code, e.Message = 404, "native_model_unavailable", "Requested model is not listed for this pool; use GET /v1/models or refresh account model records"
	default:
		e.Code, e.Message = "native_accounts_unusable", "Stored accounts have no session key or are marked expired; refresh their account records"
	}
	if !earliest.IsZero() {
		e.RetryAfter = max(1, int(earliest.Sub(now).Seconds()+0.999))
	}
	return "", e
}

func nativeAccountSetupDenials(account repository.Account, now time.Time) map[nativeSetupStage]time.Time {
	nativeManagerMu.Lock()
	manager := defaultNativeManager
	nativeManagerMu.Unlock()
	if manager == nil {
		return nil
	}
	manager.mu.Lock()
	denial := manager.setupDenied[account.Email].forRevision(account.UpdatedAt)
	manager.mu.Unlock()
	if !denial.create.After(now) && !denial.extended.After(now) {
		return nil
	}
	operations := make(map[nativeSetupStage]time.Time, 2)
	if denial.create.After(now) {
		operations[nativeConversationSetup] = denial.create
	}
	if denial.extended.After(now) {
		operations[nativeThinkingSetup] = denial.extended
	}
	return operations
}

type NativePoolStatus struct {
	Sessions          int `json:"sessions"`
	MaxSessions       int `json:"max_sessions"`
	MaxPerAccount     int `json:"max_per_account"`
	Reclaimable       int `json:"reclaimable"`
	IdleSeconds       int `json:"idle_seconds"`
	WaitSeconds       int `json:"wait_seconds"`
	ActiveCompletions int `json:"active_completions"`
	WaitingTools      int `json:"waiting_tools"`
	WaitingReceipts   int `json:"waiting_receipts"`
	StaleToolWaits    int `json:"stale_tool_waits"`
}

// Status is for the authenticated admin only. No cookies, tool arguments or
// credentials are returned, and busy sessions never block dashboard navigation.
func (m *NativeManager) Status() NativePoolStatus {
	now := time.Now()
	m.expire(now)
	m.mu.Lock()
	out := NativePoolStatus{
		Sessions: len(m.sessions), MaxSessions: m.maxSessions, MaxPerAccount: m.maxPerAccount,
		IdleSeconds: int(m.ttl / time.Second), WaitSeconds: int(m.waitTimeout / time.Second),
	}
	for _, n := range m.busy {
		out.ActiveCompletions += n
	}
	sessions := make([]*nativeSession, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.mu.Unlock()
	for _, s := range sessions {
		if s.mu.TryLock() {
			if s.reclaimable() {
				out.Reclaimable++
			}
			if !s.closed && len(s.pending) > 0 {
				if s.closedPending || s.quotaFailure != nil {
					out.WaitingReceipts++
				} else {
					out.WaitingTools++
					if now.Sub(s.last) >= nativePendingQuiesceAfter {
						out.StaleToolWaits++
					}
				}
			}
			s.mu.Unlock()
		}
	}
	return out
}

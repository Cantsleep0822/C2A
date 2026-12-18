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

func (m *NativeManager) accountReason(a repository.Account, model string, now time.Time) (string, time.Time) {
	if !AccountUsable(&a) {
		return "unusable", time.Time{}
	}
	listed, supported := modelAvailability(&a, model)
	if !listed {
		return "models_unknown", time.Time{}
	}
	if !supported {
		return "model_unavailable", time.Time{}
	}
	if limit := m.quotas.effectiveLimit(a, model, now); !limit.Until.IsZero() {
		if limit.Temporary {
			return "cooldown", limit.Until
		}
		return "quota", limit.Until
	}
	if until := m.cooldown[a.Email]; now.Before(until) {
		return "cooldown", until
	}
	if m.atCapacity(a.Email) {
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
		if !e.QuotaRetryAt.IsZero() {
			return
		}
		now := time.Now().UTC()
		if e.limitEvidence != nil && e.limitStage != "stream_error" && e.limitStage != "usage_limit" {
			e.limitEvidence.PriorUsage = m.quotas.recentLimitUsage(s.account, s.model, now)
		}
		limit := m.quotas.observeRejection(s.account, s.model, e, now)
		until := limit.Until
		e.RetryAfter = max(1, int(until.Sub(now).Seconds()+0.999))
		e.QuotaRetryAt = until
		e.cooldownSource = limit.Source
		if e.unscopedThrottle(s.model) {
			if e.throttleKind == "" {
				e.throttleKind = "unspecified"
			}
			e.Message += "; throttle=" + e.throttleKind + "; no confirmed usage window exhaustion"
		} else {
			e.throttleKind = ""
		}
		if limit.Source == "fallback" {
			e.Message += "; gateway backoff until "
		} else {
			e.Message += "; retry no earlier than "
		}
		e.Message += until.UTC().Format(time.RFC3339)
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

// Collect only counts, only when an upstream limit actually occurs. Never
// wait on another session while holding the pool lock. Pending is a lower
// bound when another request is concurrently submitting a receipt.
func (m *NativeManager) accountLoad(s *nativeSession) *repository.NativeAccountLoad {
	m.mu.Lock()
	defer m.mu.Unlock()
	load := &repository.NativeAccountLoad{Other: m.busy[s.account], Stopping: m.stopping[s.account]}
	if s.reserved && load.Other > 0 {
		load.Other--
	}
	for _, session := range m.sessions {
		if session == s || session.account != s.account || !session.mu.TryLock() {
			continue
		}
		if session.reserved && len(session.pending) > 0 && session.events != nil {
			load.Pending++
		}
		session.mu.Unlock()
	}
	return load
}

func (m *NativeManager) reportLimit(s *nativeSession, e *NativeError, observe NativeObserver) {
	if observe == nil {
		return
	}
	observe.record(NativeObservation{Stage: "quota_observed", LimitStage: e.limitStage,
		UpstreamError: e.upstreamLabel,
		LimitSource:   e.limitSource(s.model), RetrySeconds: e.RetryAfter, Status: e.Status, LimitEvidence: e.limitEvidence,
		CooldownSource: e.cooldownSource, ThrottleKind: e.throttleKind, Concurrent: m.accountLoad(s)})
}

// A delay is not proof of account exhaustion. Only use a scoped provider
// window or an explicit usage stop as evidence for that distinction.
func (e *NativeError) limitSource(model string) string {
	if e.limitStage == "usage_limit" || e.upstreamLabel == "message_limit_error" ||
		e.upstreamLabel == "usage_limit" || e.upstreamLabel == "usage_limit_error" {
		return "usage_limit"
	}
	if u := e.quotaUsage; u != nil && !u.OverageInUse && u.Type != "within_limit" {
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
	if e.Code == "native_account_rate_limited" {
		return e.throttleKind != ""
	}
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
		LimitStage: e.limitStage, LimitSource: "retry_after", RetrySeconds: e.RetryAfter, Status: e.Status,
		LimitEvidence: e.limitEvidence, ThrottleKind: e.throttleKind, CooldownSource: e.cooldownSource, Concurrent: m.accountLoad(s)})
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
	if e.limitEvidence != nil {
		// The reader owns the packet until it is enqueued. Pin the earlier
		// reading before observing the very windows carried by this event.
		e.limitEvidence.PriorUsage = m.quotas.recentLimitUsage(account, model, now)
	}
	// A completed answer can carry the last usable window. Record it for
	// dispatch of the next turn without changing this turn's stop reason.
	if len(e.MessageLimit) != 0 && (e.Type == "message_limit" || e.Type == "message_delta" || e.Type == "message_stop") {
		m.quotas.observeMessageLimit(account, model, e.MessageLimit, now)
	}
	if nativeStopError(e.stopReason()) != nil {
		m.quotas.observeLimit(account, model, e.quotaHints, now, false)
	}
	if e.Type == "error" {
		if failure, ok := nativeStreamError(e.Error.Type).(*NativeError); ok && failure.IsUpstreamQuota() {
			failure.upstreamLabel = e.Error.Type
			failure.quotaUsage, failure.quotaHints = e.quotaUsage, e.quotaHints
			m.quotas.observeRejection(account, model, failure, now)
		}
	}
}

type nativeAccountUse struct {
	create, extended, recovery, review bool
}

// When the last slot is contested, let an in-flight permission check
// finish first. Two outstanding client tools can be waiting on those checks.
// Never queue a receipt or block the only review behind the tools it reviews.
func (m *NativeManager) reviewInLastSlot(account string) bool {
	if m.busy[account]+1 < m.maxPerAccount {
		return false
	}
	for _, s := range m.sessions {
		if s.account == account && s.permissionCheck && s.reserved {
			return true
		}
	}
	return false
}

// Retry only an independent review explicitly rejected before generation.
// The website can authorize a retry without specifying a delay. One short
// wait on the same account avoids consuming the entire CLI review deadline
// with the general one-minute fallback. A second rejection uses normal limits.
func (m *NativeManager) waitForReviewRetry(ctx context.Context, s *nativeSession, r NativeRequest, e *NativeError) bool {
	if !r.PermissionCheck || s.parent != "" || r.Continue || r.HasToolHistory || len(r.Results) != 0 ||
		len(r.Tools) != 0 || len(r.Managed) != 0 || len(r.Images) != 0 || e.NoRetry ||
		e.Status != 429 || e.Code != "upstream_rate_limited" || e.limitStage != "completion" ||
		!e.unscopedThrottle(s.model) || e.limitEvidence == nil || e.limitEvidence.ShouldRetry == nil ||
		!*e.limitEvidence.ShouldRetry || ctx.Err() != nil {
		return false
	}
	source := e.limitSource(s.model)
	delay := e.RetryAfter
	switch {
	case source == "fallback" && !e.limitEvidence.RetryAfterPresent && delay == 0 && len(e.quotaHints) == 0:
		delay = 1
	case source == "retry_after" && delay >= 1 && delay <= 2:
	default:
		return false
	}
	wait := time.Duration(delay) * time.Second
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < wait+time.Second {
		return false
	}
	if source == "retry_after" {
		// Honor the provider's delay for other new work on this account too.
		m.cooldownAfter(s, e)
	} else {
		e.limitEvidence.PriorUsage = m.quotas.recentLimitUsage(s.account, s.model, time.Now())
	}
	r.Observe.record(NativeObservation{Stage: "review_retry_wait", LimitStage: e.limitStage,
		LimitSource: source, RetrySeconds: delay, Status: e.Status, UpstreamError: e.upstreamLabel,
		LimitEvidence: e.limitEvidence, ThrottleKind: e.throttleKind, Concurrent: m.accountLoad(s)})
	select {
	case <-ctx.Done():
		return false
	case <-m.stop:
		return false
	case <-time.After(wait):
		return ctx.Err() == nil && m.quotas.blocked(repository.Account{Email: s.account}, s.model, time.Now()).IsZero()
	}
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
func (m *NativeManager) chooseAccount(accounts []repository.Account, model string, now time.Time, use nativeAccountUse) (*repository.Account, error) {
	counts := map[string]int{"total": len(accounts)}
	chosen := ""
	chosenIndex := -1
	var bestShare float64
	var earliest time.Time
	for offset := range accounts {
		index := (m.nextAccount + offset) % len(accounts)
		account := accounts[index]
		reason, until := m.accountReason(account, model, now)
		if use.review && reason == "ready" && m.reviewInLastSlot(account.Email) {
			reason, until = "busy", now.Add(time.Second)
		}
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
		return &accounts[chosenIndex], nil
	}
	e := &NativeError{Status: 503, Code: "native_accounts_missing", Message: "No accounts are stored in the database; import an account in the dashboard", Details: counts}
	switch {
	case len(accounts) == 0:
	case counts["busy"] > 0:
		e.Status, e.Code, e.Message = 429, "native_accounts_busy", "Eligible account completion slots are occupied by active generation or pending tool results; finish those calls or retry shortly"
	case counts["cooldown"] > 0:
		e.Status, e.Code, e.Message = 429, "native_accounts_cooling_down", "New generations are temporarily on hold after an upstream limit or service error. Retry after the indicated delay"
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
	return nil, e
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
	StoppingCompletions int `json:"stopping_completions,omitempty"`
	Sessions            int `json:"sessions"`
	MaxSessions         int `json:"max_sessions"`
	MaxPerAccount       int `json:"max_per_account"`
	Reclaimable         int `json:"reclaimable"`
	IdleSeconds         int `json:"idle_seconds"`
	WaitSeconds         int `json:"wait_seconds"`
	ActiveCompletions   int `json:"active_completions"`
	WaitingTools        int `json:"waiting_tools"`
	WaitingReceipts     int `json:"waiting_receipts"`
	StaleToolWaits      int `json:"stale_tool_waits"`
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
	for _, n := range m.stopping {
		out.StoppingCompletions += n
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

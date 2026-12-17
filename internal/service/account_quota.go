package service

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"sort"
	"sync"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	fhttp "github.com/bogdanfinn/fhttp"
)

type quotaEntry struct {
	limits         map[string]repository.AccountRateLimit
	updated        time.Time
	usage          *repository.AccountUsage
	usageAt        time.Time
	dirty, refresh bool
	lastRefresh    time.Time
	lastModel      string
}

// The request path only updates metadata under a short lock. Separate workers
// coalesce persistence and optional read-only probes, so a slow probe cannot
// delay saving another account's exclusion.
type accountQuotaTracker struct {
	mu        sync.RWMutex
	entries   map[string]*quotaEntry
	wake      chan struct{}
	probeWake chan struct{}
	cancel    context.CancelFunc
	done      chan struct{}
}

func newAccountQuotaTracker() *accountQuotaTracker {
	return &accountQuotaTracker{entries: map[string]*quotaEntry{}, wake: make(chan struct{}, 1), probeWake: make(chan struct{}, 1)}
}

var accountQuotas = newAccountQuotaTracker()

func (q *accountQuotaTracker) entry(email string) *quotaEntry {
	e := q.entries[email]
	if e == nil {
		e = &quotaEntry{limits: map[string]repository.AccountRateLimit{}}
		q.entries[email] = e
	}
	return e
}

func (q *accountQuotaTracker) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
	select {
	case q.probeWake <- struct{}{}:
	default:
	}
}

func quotaLimitKey(limit repository.AccountRateLimit) string {
	if limit.Window != "" {
		return "usage:" + limit.Window
	}
	return limit.Scope
}

func (q *accountQuotaTracker) hydrate(a repository.Account) {
	q.mu.Lock()
	defer q.mu.Unlock()
	e := q.entry(a.Email)
	if a.Quota != nil && a.QuotaUpdatedAt != nil && a.QuotaUpdatedAt.After(e.updated) {
		e.limits = map[string]repository.AccountRateLimit{}
		for scope, limit := range a.Quota.Limits {
			e.limits[scope] = limit
		}
		e.updated = *a.QuotaUpdatedAt
	}
	if a.UsageUpdatedAt != nil && a.UsageUpdatedAt.After(e.usageAt) {
		e.usage, e.usageAt = a.Usage, *a.UsageUpdatedAt
	}
}

func cloneQuota(e *quotaEntry) *repository.AccountQuota {
	copy := &repository.AccountQuota{Limits: make(map[string]repository.AccountRateLimit, len(e.limits))}
	for scope, limit := range e.limits {
		copy.Limits[scope] = limit
	}
	return copy
}

func (q *accountQuotaTracker) limits(a repository.Account, model string, now time.Time) []repository.AccountRateLimit {
	byScope := map[string]repository.AccountRateLimit{}
	add := func(limit repository.AccountRateLimit) {
		if quotaApplies(limit.Scope, model) && limit.Until.After(now) && laterLimit(limit, byScope[limit.Scope]) {
			byScope[limit.Scope] = limit
		}
	}
	q.mu.RLock()
	q.visit(a, now, add)
	q.mu.RUnlock()
	out := make([]repository.AccountRateLimit, 0, len(byScope))
	for _, limit := range byScope {
		out = append(out, limit)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Scope < out[j].Scope })
	return out
}

func (q *accountQuotaTracker) blocked(a repository.Account, model string, now time.Time) time.Time {
	return q.effectiveLimit(a, model, now).Until
}

func (q *accountQuotaTracker) effectiveLimit(a repository.Account, model string, now time.Time) repository.AccountRateLimit {
	var current repository.AccountRateLimit
	q.mu.RLock()
	q.visit(a, now, func(limit repository.AccountRateLimit) {
		if quotaApplies(limit.Scope, model) && limit.Until.After(now) && laterLimit(limit, current) {
			current = limit
		}
	})
	q.mu.RUnlock()
	return current
}

func laterLimit(a, b repository.AccountRateLimit) bool {
	if !a.Until.Equal(b.Until) {
		return a.Until.After(b.Until)
	}
	if a.Temporary != b.Temporary {
		return !a.Temporary
	}
	return a.Source == "usage_window" && b.Source != "usage_window"
}

// Until a window resets, an older high reading is still a useful warning.
// Never treat an old low reading as proof that plenty of quota remains.
// Only the standard quota and capacity checks can exclude an account.
func (q *accountQuotaTracker) recoveryUtilization(a repository.Account, model string, now time.Time) float64 {
	q.mu.RLock()
	defer q.mu.RUnlock()
	usage, at := a.Usage, time.Time{}
	if a.UsageUpdatedAt != nil {
		at = *a.UsageUpdatedAt
	}
	if entry := q.entries[a.Email]; entry != nil && !at.After(entry.usageAt) {
		usage, at = entry.usage, entry.usageAt
	}
	highest, stale := -1.0, -1.0
	if usage != nil {
		for key, window := range usage.Windows {
			scope, known := quotaScope(key)
			if !known || !quotaApplies(scope, model) || window.Utilization == nil || window.ResetsAt <= now.Unix() {
				continue
			}
			seen := usageWindowTime(window, at)
			if window.UtilizationAt != nil {
				seen = *window.UtilizationAt
			}
			if !seen.Before(now.Add(-15 * time.Minute)) {
				highest = max(highest, *window.Utilization)
			} else {
				stale = max(stale, *window.Utilization)
			}
		}
	}
	if highest < 0 {
		highest = 0.5
	}
	return min(1, max(highest, stale))
}

// Called under q.mu. Prefer newer in-memory observations over a stale SELECT,
// including an empty snapshot which cleared expired backoff after success.
func (q *accountQuotaTracker) visit(a repository.Account, now time.Time, add func(repository.AccountRateLimit)) {
	var limits map[string]repository.AccountRateLimit
	var limitsAt time.Time
	if a.Quota != nil {
		limits = a.Quota.Limits
		if a.QuotaUpdatedAt != nil {
			limitsAt = *a.QuotaUpdatedAt
		}
	}
	usage, at := a.Usage, time.Time{}
	if a.UsageUpdatedAt != nil {
		at = *a.UsageUpdatedAt
	}
	if e := q.entries[a.Email]; e != nil {
		if a.QuotaUpdatedAt == nil || !a.QuotaUpdatedAt.After(e.updated) {
			limits, limitsAt = e.limits, e.updated
		}
		if !at.After(e.usageAt) {
			usage, at = e.usage, e.usageAt
		}
	}
	for _, limit := range limits {
		add(limit)
	}
	// Older database rows may have usage but no corresponding quota record.
	// Current records already store limits from each window independently.
	if limitsAt.IsZero() || at.After(limitsAt) {
		visitUsageLimits(usage, at, now, add)
	}
}

func (q *accountQuotaTracker) observeUsage(email string, usage *repository.AccountUsage, at time.Time) {
	if email == "" || usage == nil {
		return
	}
	q.mu.Lock()
	e := q.entry(email)
	merged, accepted, changed := mergeUsageWindows(e.usage, e.usageAt, usage, at)
	if len(accepted) > 0 || at.After(e.usageAt) {
		if e.updated.IsZero() || e.usageAt.After(e.updated) {
			for _, old := range usageLimits(e.usage, e.usageAt, at) {
				key := quotaLimitKey(old)
				if old.Until.After(e.limits[key].Until) {
					e.limits[key] = old
					changed = true
				}
			}
		}
		// Clear a window only when this observation reports that window's
		// status. Keep newer rejections and windows the reply did not include.
		observed := &repository.AccountUsage{Type: usage.Type, OverageInUse: usage.OverageInUse, Windows: accepted}
		freshLimits := make(map[string]repository.AccountRateLimit)
		for _, limit := range usageLimits(observed, at, time.Now()) {
			freshLimits[limit.Window] = limit
			if old := e.limits["all"]; old.Source == "fallback" && at.After(old.ObservedAt) && (limit.Scope == "all" || e.lastModel != "" && quotaApplies(limit.Scope, e.lastModel)) {
				delete(e.limits, "all")
				changed = true
			}
		}
		for key, window := range accepted {
			limitKey := "usage:" + key
			old, exists := e.limits[limitKey]
			if !at.After(old.ObservedAt) {
				continue
			}
			if limit, limited := freshLimits[key]; limited {
				e.limits[limitKey] = limit
				changed = changed || !exists || old.Until != limit.Until || old.Scope != limit.Scope
			} else if exists && (window.Status == "within_limit" || usage.Type == "within_limit" || usage.OverageInUse) {
				delete(e.limits, limitKey)
				changed = true
			}
		}
		e.usage = merged
		if at.After(e.usageAt) {
			e.usageAt = at
		}
		e.dirty = e.dirty || changed
		e.updated = quotaUpdatedAfter(e.updated, at)
	}
	q.mu.Unlock()
	if changed {
		q.signal()
	}
}

func usageWindowTime(window repository.UsageWindow, fallback time.Time) time.Time {
	if window.ObservedAt != nil {
		return *window.ObservedAt
	}
	return fallback
}

func mergeUsageWindows(previous *repository.AccountUsage, previousAt time.Time, incoming *repository.AccountUsage, at time.Time) (*repository.AccountUsage, map[string]repository.UsageWindow, bool) {
	merged := *incoming
	merged.Windows = make(map[string]repository.UsageWindow)
	changed := previous == nil
	if previous != nil {
		maps.Copy(merged.Windows, previous.Windows)
		for key, window := range merged.Windows {
			if window.ObservedAt == nil && !previousAt.IsZero() {
				window.ObservedAt = &previousAt
				// Older synthetic limit notices stored missing percentages as 0.
				if window.Status == "exceeded_limit" && window.Utilization != nil && *window.Utilization == 0 {
					window.Utilization = nil
				}
				merged.Windows[key] = window
			}
		}
		if !at.After(previousAt) {
			merged.Type, merged.OverageInUse = previous.Type, previous.OverageInUse
		}
		changed = merged.Type != previous.Type || merged.OverageInUse != previous.OverageInUse
	}
	accepted := make(map[string]repository.UsageWindow, len(incoming.Windows))
	for key, window := range incoming.Windows {
		old, exists := merged.Windows[key]
		if exists && !at.After(usageWindowTime(old, previousAt)) {
			continue
		}
		window.ObservedAt = &at
		if window.Utilization == nil && old.Utilization != nil && window.ResetsAt > 0 && window.ResetsAt == old.ResetsAt {
			window.Utilization = old.Utilization
			recorded := usageWindowTime(old, previousAt)
			if old.UtilizationAt != nil {
				recorded = *old.UtilizationAt
			}
			window.UtilizationAt = &recorded
		}
		accepted[key], merged.Windows[key] = window, window
		sameRatio := window.Utilization == nil && old.Utilization == nil || window.Utilization != nil && old.Utilization != nil && *window.Utilization == *old.Utilization
		changed = changed || !exists || window.ResetsAt != old.ResetsAt || window.Status != old.Status || !sameRatio
	}
	return &merged, accepted, changed
}

func (q *accountQuotaTracker) observeMessageLimit(email, model string, data []byte, at time.Time) {
	usage := parseMessageLimit(data, at)
	if usage == nil {
		return
	}
	if usage.Type == "exceeded_limit" && len(usage.Windows) == 0 && !usage.OverageInUse {
		q.observeLimit(email, model, responseQuotaHints("", data, at), at, true)
		return
	}
	q.observeUsage(email, usage, at)
	if usage.OverageInUse || usage.Type == "within_limit" {
		return
	}
	for key, window := range usage.Windows {
		if scope, known := quotaScope(key); known && quotaApplies(scope, model) && window.Status == "exceeded_limit" {
			q.observeLimit(email, model, nil, at, false)
			break
		}
	}
}

func (q *accountQuotaTracker) observeLimit(email, model string, hints []repository.AccountRateLimit, now time.Time, temporary bool) repository.AccountRateLimit {
	if email == "" {
		return repository.AccountRateLimit{}
	}
	q.mu.Lock()
	e := q.entry(email)
	e.lastModel = model
	// A preceding message_limit can already identify the exact affected model.
	if len(hints) == 0 && (e.updated.IsZero() || e.usageAt.After(e.updated)) {
		hints = usageLimits(e.usage, e.usageAt, now)
	}
	var effective repository.AccountRateLimit
	for _, hint := range hints {
		if !hint.Until.After(now) {
			continue
		}
		hint.Temporary = temporary && hint.Source != "usage_window"
		key := quotaLimitKey(hint)
		old := e.limits[key]
		if old.Source != "fallback" && laterLimit(old, hint) {
			hint = old
		}
		e.limits[key] = hint
		if fallback := e.limits["all"]; fallback.Source == "fallback" && !hint.ObservedAt.Before(fallback.ObservedAt) && quotaApplies(hint.Scope, model) {
			delete(e.limits, "all")
		}
	}
	// All applicable windows must reset before this model can be used again.
	for _, limit := range e.limits {
		if quotaApplies(limit.Scope, model) && laterLimit(limit, effective) && limit.Until.After(now) {
			effective = limit
		}
	}
	if effective.Until.IsZero() {
		// Concurrent failures from already-in-flight work never extend a block.
		old := e.limits["all"]
		attempts := 1
		if old.Source == "fallback" && !temporary && !old.Temporary && now.Sub(old.Until) < time.Hour {
			attempts = min(6, old.Attempts+1)
		}
		until := now.Add(min(30*time.Minute, time.Minute*time.Duration(1<<uint(attempts-1))))
		effective = repository.AccountRateLimit{Scope: "all", Until: until, ObservedAt: now, Source: "fallback", Attempts: attempts, Temporary: temporary}
		e.limits["all"] = effective
	}
	e.updated, e.dirty = quotaUpdatedAfter(e.updated, now), true
	if e.limits["all"].Source == "fallback" && now.Sub(e.lastRefresh) >= time.Minute {
		e.refresh = true
	}
	q.mu.Unlock()
	q.signal()
	return effective
}

func (q *accountQuotaTracker) success(email, model string, started time.Time) {
	q.mu.Lock()
	if e := q.entries[email]; e != nil {
		for scope, limit := range e.limits {
			if quotaApplies(limit.Scope, model) && !started.Before(limit.Until) {
				delete(e.limits, scope)
				e.updated, e.dirty = quotaUpdatedAfter(e.updated, time.Now().UTC()), true
			}
		}
	}
	q.mu.Unlock()
	q.signal()
}

func quotaUpdatedAfter(previous, observed time.Time) time.Time {
	if !observed.After(previous) {
		return previous.Add(time.Nanosecond)
	}
	return observed
}

// RecordMirrorLimit shares classification with native HTTP and SSE errors.
// Only a redacted, typed milestone is propagated to the admin audit trail.
func RecordMirrorLimit(email, model, stage string, headers limitHeaders, data []byte) *repository.NativeLogDiagnostics {
	now := time.Now().UTC()
	e := upstreamHTTPRejection(429, stage, data, headers).(*NativeError)
	e.limitEvidence.PriorUsage = accountQuotas.recentLimitUsage(email, model, now)
	if stage == "stream_error" || stage == "usage_limit" {
		e.limitStage = stage
	}
	limit := accountQuotas.observeRejection(email, model, e, now)
	kind := e.throttleKind
	if !e.unscopedThrottle(model) {
		kind = ""
	} else if kind == "" {
		kind = "unspecified"
	}
	return &repository.NativeLogDiagnostics{Timeline: []repository.NativeLogMilestone{{
		Stage: "quota_observed", Status: 429, LimitStage: e.limitStage, LimitSource: e.limitSource(model), UpstreamError: e.upstreamLabel,
		ThrottleKind: kind, CooldownSource: limit.Source, RetrySeconds: max(0, int(limit.Until.Sub(now).Seconds()+0.999)), LimitEvidence: e.limitEvidence,
	}}}
}

func (q *accountQuotaTracker) observeRejection(email, model string, e *NativeError, now time.Time) repository.AccountRateLimit {
	// Do not replace a real usage snapshot with an empty throttle envelope.
	if u := e.quotaUsage; u != nil && len(u.Windows) > 0 {
		q.observeUsage(email, u, now)
	}
	hints := e.quotaHints
	if len(hints) == 0 && e.RetryAfter > 0 {
		hints = []repository.AccountRateLimit{{Scope: "all", Until: now.Add(time.Duration(e.RetryAfter) * time.Second), ObservedAt: now, Source: "retry_after"}}
	}
	return q.observeLimit(email, model, hints, now, e.unscopedThrottle(model))
}

// AccountRateLimitUntil shares the dispatcher's current quota view with mirror
// admission. Credential validity alone says nothing about remaining quota.
// An empty model conservatively checks every scope; reads never need this gate.
func AccountRateLimitUntil(account *repository.Account, model string) time.Time {
	if account == nil {
		return time.Time{}
	}
	accountQuotas.hydrate(*account)
	return accountQuotas.blocked(*account, model, time.Now())
}

func quotaError(limit repository.AccountRateLimit) *NativeError {
	until := limit.Until
	e := &NativeError{
		Status: 429, Code: "native_account_rate_limited", cooldownSource: limit.Source,
		Message:      "Account is temporarily excluded from API dispatch until " + until.UTC().Format(time.RFC3339),
		RetryAfter:   max(1, int(time.Until(until).Seconds()+0.999)),
		QuotaRetryAt: until,
	}
	if limit.Temporary {
		e.throttleKind = "unspecified"
	}
	return e
}

func StartAccountQuotaMonitor() {
	q := accountQuotas
	accounts := repository.LoadAccounts()
	for _, a := range accounts {
		q.hydrate(a)
	}
	q.mu.Lock()
	if q.cancel != nil {
		q.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	q.cancel, q.done = cancel, make(chan struct{})
	q.mu.Unlock()
	go q.run(ctx)
	// An official deadline needs no probe. Retry only unresolved backoff records.
	for _, a := range accounts {
		unresolved := false
		for _, limit := range q.limits(a, "", time.Now()) {
			unresolved = unresolved || limit.Source == "fallback"
		}
		if unresolved {
			q.mu.Lock()
			q.entry(a.Email).refresh = true
			q.mu.Unlock()
			q.signal()
		}
	}
}

func CloseAccountQuotaMonitor() {
	q := accountQuotas
	q.mu.Lock()
	cancel, done := q.cancel, q.done
	if cancel != nil {
		cancel()
	}
	q.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (q *accountQuotaTracker) run(ctx context.Context) {
	defer close(q.done)
	probesDone := make(chan struct{})
	go func() { defer close(probesDone); q.probe(ctx) }()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			<-probesDone
			flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			q.flush(flushCtx)
			cancel()
			return
		case <-q.wake:
		case <-ticker.C:
		}
		q.flush(ctx)
	}
}

func (q *accountQuotaTracker) flush(ctx context.Context) {
	q.mu.RLock()
	emails := make([]string, 0, len(q.entries))
	for email, e := range q.entries {
		if e.dirty {
			emails = append(emails, email)
		}
	}
	q.mu.RUnlock()
	for _, email := range emails {
		if ctx.Err() != nil {
			return
		}
		q.mu.Lock()
		e := q.entries[email]
		quota, at, usage, usageAt, dirty := cloneQuota(e), e.updated, e.usage, e.usageAt, e.dirty
		e.dirty = false
		q.mu.Unlock()
		if dirty {
			err := repository.UpdateAccountQuotaContext(ctx, email, quota, at)
			if usage != nil {
				if usageErr := repository.UpdateAccountUsageContext(ctx, email, usage, usageAt); usageErr != nil {
					err = usageErr
				}
			}
			if err != nil {
				slog.Warn("[账号限额] 保存失败，将在后台重试", "email", email)
				q.mu.Lock()
				q.entry(email).dirty = true
				q.mu.Unlock()
			}
		}
	}
}

func (q *accountQuotaTracker) probe(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-q.probeWake:
		}
		q.mu.Lock()
		var emails []string
		for email, e := range q.entries {
			if e.refresh {
				emails = append(emails, email)
				e.refresh = false
			}
		}
		q.mu.Unlock()
		for _, email := range emails {
			if ctx.Err() != nil {
				return
			}
			q.mu.Lock()
			e := q.entry(email)
			now := time.Now()
			backoff := e.limits["all"]
			due := backoff.Source == "fallback" && now.Before(backoff.Until) && now.Sub(e.lastRefresh) >= time.Minute
			if due {
				e.lastRefresh = now
			}
			q.mu.Unlock()
			if due {
				q.refreshUsage(ctx, email)
			}
		}
	}
}

func (q *accountQuotaTracker) refreshUsage(parent context.Context, email string) {
	ctx, cancel := context.WithTimeout(parent, 8*time.Second)
	defer cancel()
	account, err := repository.AccountByEmailContext(ctx, email)
	if err != nil || !AccountUsable(account) || account.OrgUUID == "" {
		return
	}
	client := NewClaudeAI(SessionKey(account), config.Get().Proxy, account.Email, account.OrgUUID)
	defer client.client.CloseIdleConnections()
	client.requestContext = ctx
	observed := time.Now().UTC()
	usage, err := client.fetchAccountUsage(claudeAIBaseURL)
	if err == nil && usage != nil {
		q.observeUsage(email, usage, observed)
	}
}

func (c *ClaudeAI) fetchAccountUsage(base string) (*repository.AccountUsage, error) {
	req, err := c.request(fhttp.MethodGet, fmt.Sprintf("%s/api/organizations/%s/usage", base, c.orgUUID), nil)
	if err != nil {
		return nil, err
	}
	resp, err := doUpstream(c.client, req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("usage read HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	return parseAccountUsage(data, time.Now()), nil
}

package service

import (
	"context"
	"fmt"
	"io"
	"log/slog"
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
		if quotaApplies(limit.Scope, model) && limit.Until.After(now) && limit.Until.After(byScope[limit.Scope].Until) {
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
	var until time.Time
	q.mu.RLock()
	q.visit(a, now, func(limit repository.AccountRateLimit) {
		if quotaApplies(limit.Scope, model) && limit.Until.After(now) && limit.Until.After(until) {
			until = limit.Until
		}
	})
	q.mu.RUnlock()
	return until
}

// Called under q.mu. Prefer newer in-memory observations over a stale SELECT,
// including an empty snapshot which cleared expired backoff after success.
func (q *accountQuotaTracker) visit(a repository.Account, now time.Time, add func(repository.AccountRateLimit)) {
	var limits map[string]repository.AccountRateLimit
	if a.Quota != nil {
		limits = a.Quota.Limits
	}
	usage, at := a.Usage, time.Time{}
	if a.UsageUpdatedAt != nil {
		at = *a.UsageUpdatedAt
	}
	if e := q.entries[a.Email]; e != nil {
		if a.QuotaUpdatedAt == nil || !a.QuotaUpdatedAt.After(e.updated) {
			limits = e.limits
		}
		if !at.After(e.usageAt) {
			usage, at = e.usage, e.usageAt
		}
	}
	for _, limit := range limits {
		add(limit)
	}
	visitUsageLimits(usage, at, now, add)
}

func (q *accountQuotaTracker) observeUsage(email string, usage *repository.AccountUsage, at time.Time) {
	if email == "" || usage == nil {
		return
	}
	q.mu.Lock()
	e := q.entry(email)
	if at.After(e.usageAt) {
		for _, old := range usageLimits(e.usage, e.usageAt, at) {
			key := quotaLimitKey(old)
			if old.Until.After(e.limits[key].Until) {
				e.limits[key] = old
			}
		}
		e.usage, e.usageAt, e.dirty = usage, at, true
		// A fresh quota snapshot can supersede an older usage observation, but
		// cannot clear a later HTTP 429 from an in-flight generation.
		for key, old := range e.limits {
			_, present := usage.Windows[old.Window]
			if old.Source == "usage_window" && present && at.After(old.ObservedAt) {
				delete(e.limits, key)
			}
		}
		for _, limit := range usageLimits(usage, at, at) {
			if old := e.limits["all"]; old.Source == "fallback" && at.After(old.ObservedAt) && (limit.Scope == "all" || e.lastModel != "" && quotaApplies(limit.Scope, e.lastModel)) {
				delete(e.limits, "all")
			}
			key := quotaLimitKey(limit)
			if old := e.limits[key]; limit.Until.After(old.Until) || old.Source == "fallback" {
				e.limits[key] = limit
			}
		}
		e.updated = quotaUpdatedAfter(e.updated, at)
	}
	q.mu.Unlock()
	q.signal()
}

func (q *accountQuotaTracker) observeMessageLimit(email, model string, data []byte, at time.Time) {
	usage := parseMessageLimit(data, at)
	if usage == nil {
		return
	}
	q.observeUsage(email, usage, at)
	if usage.OverageInUse || usage.Type == "within_limit" {
		return
	}
	exceeded := usage.Type == "exceeded_limit" && len(usage.Windows) == 0
	for key, window := range usage.Windows {
		if scope, known := quotaScope(key); known && quotaApplies(scope, model) && window.Status == "exceeded_limit" {
			exceeded = true
		}
	}
	if exceeded {
		q.observeLimit(email, model, nil, at)
	}
}

func (q *accountQuotaTracker) observeLimit(email, model string, hints []repository.AccountRateLimit, now time.Time) time.Time {
	if email == "" {
		return time.Time{}
	}
	q.mu.Lock()
	e := q.entry(email)
	e.lastModel = model
	// A preceding message_limit can already identify the exact affected model.
	if len(hints) == 0 {
		hints = usageLimits(e.usage, e.usageAt, now)
	}
	var until time.Time
	for _, hint := range hints {
		if !hint.Until.After(now) {
			continue
		}
		key := quotaLimitKey(hint)
		old := e.limits[key]
		if old.Source != "fallback" && old.Until.After(hint.Until) {
			hint = old
		}
		e.limits[key] = hint
		if fallback := e.limits["all"]; fallback.Source == "fallback" && !hint.ObservedAt.Before(fallback.ObservedAt) && quotaApplies(hint.Scope, model) {
			delete(e.limits, "all")
		}
		if quotaApplies(hint.Scope, model) && hint.Until.After(until) {
			until = hint.Until
		}
	}
	// All applicable windows must reset before this model can be used again.
	for _, limit := range e.limits {
		if quotaApplies(limit.Scope, model) && limit.Until.After(until) && limit.Until.After(now) {
			until = limit.Until
		}
	}
	if until.IsZero() {
		// Concurrent failures from already-in-flight work never extend a block.
		old := e.limits["all"]
		attempts := 1
		if old.Source == "fallback" && now.Sub(old.Until) < time.Hour {
			attempts = min(6, old.Attempts+1)
		}
		until = now.Add(min(30*time.Minute, time.Minute*time.Duration(1<<uint(attempts-1))))
		e.limits["all"] = repository.AccountRateLimit{Scope: "all", Until: until, ObservedAt: now, Source: "fallback", Attempts: attempts}
	}
	e.updated, e.dirty = quotaUpdatedAfter(e.updated, now), true
	if e.limits["all"].Source == "fallback" && now.Sub(e.lastRefresh) >= time.Minute {
		e.refresh = true
	}
	q.mu.Unlock()
	q.signal()
	return until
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

func RecordAccountRateLimit(email, model, retryAfter string, data []byte) {
	now := time.Now().UTC()
	// The web 429 envelope carries the same snapshot as SSE message_limit.
	// Retain its windows for the dashboard as well as its exclusion deadline.
	if usage := responseAccountUsage(data, now); usage != nil {
		accountQuotas.observeUsage(email, usage, now)
	}
	accountQuotas.observeLimit(email, model, responseQuotaHints(retryAfter, data, now), now)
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

func quotaError(until time.Time) *NativeError {
	return &NativeError{
		Status: 429, Code: "upstream_rate_limited",
		Message:      "Account is temporarily excluded from API dispatch until " + until.UTC().Format(time.RFC3339),
		RetryAfter:   max(1, int(time.Until(until).Seconds()+0.999)),
		QuotaRetryAt: until,
	}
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
			due := e.limits["all"].Source == "fallback" && time.Now().Before(e.limits["all"].Until) && time.Since(e.lastRefresh) >= time.Minute
			if due {
				e.lastRefresh = time.Now()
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
	a, err := repository.AccountByEmailContext(ctx, email)
	if err != nil || !AccountUsable(a) || a.OrgUUID == "" {
		return
	}
	client := NewClaudeAI(SessionKey(a), config.Get().Proxy, a.Email, a.OrgUUID)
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

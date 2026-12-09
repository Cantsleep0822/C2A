package service

import (
	"context"
	"io"
	"sort"
	"sync"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
)

const (
	liveUsageInterval = 10 * time.Second
	liveUsageRetry    = 30 * time.Second
	maxUsageQueries   = 3
)

type usageQuery struct {
	done chan struct{}
}

// LiveAccountUsage reports observations and query timing separately. A query
// that returned no proportion leaves the last observed values available.
type LiveAccountUsage struct {
	ActiveCalls    int                      `json:"active_calls"`
	Usage          *repository.AccountUsage `json:"usage,omitempty"`
	UsageUpdatedAt *time.Time               `json:"usage_updated_at,omitempty"`
	QueryStatus    string                   `json:"query_status,omitempty"`
	QueriedAt      *time.Time               `json:"queried_at,omitempty"`
	NextQueryAt    *time.Time               `json:"next_query_at,omitempty"`
}

func AccountLiveUsage() map[string]LiveAccountUsage {
	q := accountQuotas
	q.mu.RLock()
	defer q.mu.RUnlock()
	since := time.Now().Add(-2 * time.Minute)
	states := make(map[string]LiveAccountUsage)
	for email, e := range q.entries {
		if e.activeCalls > 0 || e.query != nil || e.queriedAt.After(since) || e.usageAt.After(since) {
			states[email] = e.liveUsage()
		}
	}
	return states
}

func (e *quotaEntry) liveUsage() LiveAccountUsage {
	state := LiveAccountUsage{ActiveCalls: e.activeCalls, Usage: e.usage, QueryStatus: e.queryStatus}
	if e.query != nil {
		state.QueryStatus = "querying"
	}
	if at := e.usageAt; !at.IsZero() {
		state.UsageUpdatedAt = &at
	}
	if at := e.queriedAt; !at.IsZero() {
		state.QueriedAt = &at
	}
	if at := e.nextQueryAt; !at.IsZero() {
		state.NextQueryAt = &at
	}
	return state
}

// TrackAccountGeneration is shared by the native, legacy and mirror paths.
// Usage traffic uses a separate client and cannot delay admission or output.
func TrackAccountGeneration(email string) func() {
	return accountQuotas.trackGeneration(email)
}

func (q *accountQuotaTracker) trackGeneration(email string) func() {
	if email == "" {
		return func() {}
	}
	q.mu.Lock()
	e := q.entry(email)
	e.activeCalls++
	q.mu.Unlock()
	q.wakeProbe()
	return sync.OnceFunc(func() {
		q.mu.Lock()
		e.activeCalls--
		q.mu.Unlock()
	})
}

type trackedGeneration struct {
	io.ReadCloser
	finish func()
}

func (body *trackedGeneration) Read(p []byte) (int, error) {
	n, err := body.ReadCloser.Read(p)
	if err != nil {
		body.finish()
	}
	return n, err
}

func (body *trackedGeneration) Close() error {
	defer body.finish()
	return body.ReadCloser.Close()
}

// QueryAccountUsage waits for the shared read when one is allowed. The request
// context only cancels this waiter. Other callers can still use the result.
func QueryAccountUsage(ctx context.Context, account *repository.Account) (LiveAccountUsage, error) {
	q := accountQuotas
	q.hydrate(*account)
	q.mu.Lock()
	e := q.entry(account.Email)
	query, reason := q.startUsageQuery(account.Email, e, account, time.Now())
	if query == nil {
		state := e.liveUsage()
		q.mu.Unlock()
		if reason != "" {
			state.QueryStatus = reason
		}
		return state, nil
	}
	q.mu.Unlock()
	select {
	case <-ctx.Done():
		return LiveAccountUsage{}, ctx.Err()
	case <-query.done:
		q.mu.RLock()
		defer q.mu.RUnlock()
		return e.liveUsage(), nil
	}
}

// startUsageQuery is called with q.mu held, including the shutdown check.
func (q *accountQuotaTracker) startUsageQuery(email string, e *quotaEntry, account *repository.Account, now time.Time) (*usageQuery, string) {
	if e.query != nil {
		return e.query, ""
	}
	if q.ctx == nil || q.ctx.Err() != nil {
		return nil, "unavailable"
	}
	if now.Before(e.nextQueryAt) {
		return nil, ""
	}
	if q.inFlight >= maxUsageQueries {
		return nil, "busy"
	}
	query := &usageQuery{done: make(chan struct{})}
	e.query, e.lastRefresh = query, now
	q.inFlight++
	q.queries.Add(1)
	go q.runUsageQuery(q.ctx, email, e, account, query)
	return query, ""
}

func (q *accountQuotaTracker) probe(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-q.probeWake:
		case <-ticker.C:
		}
		q.queryActiveAccounts(time.Now())
	}
}

func (q *accountQuotaTracker) queryActiveAccounts(now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var due []string
	for email, e := range q.entries {
		if e.query != nil || now.Before(e.nextQueryAt) {
			continue
		}
		fallback := e.limits["all"]
		backoffDue := e.refresh && fallback.Source == "fallback" && now.Before(fallback.Until) && now.Sub(e.lastRefresh) >= time.Minute
		activeDue := e.activeCalls > 0
		if backoffDue || activeDue {
			due = append(due, email)
		}
	}
	sort.Slice(due, func(i, j int) bool {
		return q.entries[due[i]].lastRefresh.Before(q.entries[due[j]].lastRefresh)
	})
	for _, email := range due {
		if q.inFlight >= maxUsageQueries {
			break
		}
		e := q.entries[email]
		if query, _ := q.startUsageQuery(email, e, nil, now); query != nil {
			e.refresh = false
		}
	}
}

func (q *accountQuotaTracker) runUsageQuery(parent context.Context, email string, e *quotaEntry, account *repository.Account, query *usageQuery) {
	defer q.queries.Done()
	ctx, cancel := context.WithTimeout(parent, 8*time.Second)
	defer cancel()
	status, retryAt := q.readLiveUsage(ctx, email, account)
	now := time.Now().UTC()
	delay := liveUsageInterval
	if status != "updated" {
		delay = liveUsageRetry
	}
	if retryAt.Before(now.Add(delay)) {
		retryAt = now.Add(delay)
	}
	q.mu.Lock()
	e.query, e.queryStatus, e.queriedAt, e.nextQueryAt = nil, status, now, retryAt
	q.inFlight--
	close(query.done)
	q.mu.Unlock()
	q.wakeProbe()
}

func (q *accountQuotaTracker) readLiveUsage(ctx context.Context, email string, account *repository.Account) (string, time.Time) {
	if account == nil {
		var err error
		account, err = AccountByEmailContext(ctx, email)
		if err != nil {
			return "failed", time.Time{}
		}
	}
	if !AccountUsable(account) || account.OrgUUID == "" {
		return "unavailable", time.Time{}
	}
	q.hydrate(*account)
	client := NewClaudeAI(SessionKey(account), config.Get().Proxy, account.Email, account.OrgUUID)
	defer client.client.CloseIdleConnections()
	client.requestContext = ctx
	observed := time.Now().UTC()
	usage, retryAt, err := client.fetchAccountUsage(claudeAIBaseURL)
	if !retryAt.IsZero() {
		return "limited", retryAt
	}
	if err != nil {
		return "failed", time.Time{}
	}
	q.observeUsage(email, usage, observed)
	if usage != nil {
		for _, window := range usage.Windows {
			if window.Utilization != nil {
				return "updated", time.Time{}
			}
		}
	}
	return "no_data", time.Time{}
}

package service

import (
	"context"
	"fmt"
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
	return repository.UpdateAccountContext(ctx, account.Email, func(a *repository.Account) {
		now := time.Now().UTC()
		a.OrgUUID, a.SubscriptionPlan = info.OrgUUID, info.SubscriptionPlan
		a.Models, a.ModelsUpdatedAt = info.Models, &now
	})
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

// Usage is an observation from an earlier web completion, not a live quota
// check. Only recent, global, explicitly exhausted windows can block a request.
// Model-specific limits must never disable unrelated models or overage access.
func nativeQuotaReset(a repository.Account, now time.Time) time.Time {
	if a.Usage == nil || a.Usage.OverageInUse || a.Usage.Type == "within_limit" || a.UsageUpdatedAt == nil || now.Sub(*a.UsageUpdatedAt) > 5*time.Minute {
		return time.Time{}
	}
	var reset time.Time
	for _, key := range []string{"5h", "7d"} {
		w := a.Usage.Windows[key]
		if w.Status != "exceeded_limit" || w.Utilization < 1 || w.ResetsAt <= now.Unix() {
			continue
		}
		if end := time.Unix(w.ResetsAt, 0); end.After(reset) {
			reset = end
		}
	}
	// Revalidate old observations with upstream after five minutes, even when
	// the estimated reset lies further away (plans/overage may have changed).
	if freshUntil := a.UsageUpdatedAt.Add(5 * time.Minute); reset.After(freshUntil) {
		reset = freshUntil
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
	if reset := nativeQuotaReset(a, now); !reset.IsZero() {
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

// chooseAccount is called with m.mu held; no database or network I/O here.
func (m *NativeManager) chooseAccount(accounts []repository.Account, model string, now time.Time) (string, error) {
	counts := map[string]int{"total": len(accounts)}
	chosen := ""
	var earliest time.Time
	for _, account := range accounts {
		reason, until := m.accountReason(account, model, now)
		counts[reason]++
		if !until.IsZero() && (earliest.IsZero() || until.Before(earliest)) {
			earliest = until
		}
		if reason == "ready" && (chosen == "" || m.busy[account.Email] < m.busy[chosen]) {
			chosen = account.Email
		}
	}
	if chosen != "" {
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
		e.Status, e.Code, e.Message = 429, "native_quota_exceeded", "Recent upstream usage reported an exhausted global quota; retry after the observation is revalidated or the quota resets"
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

type NativeAccountStatus struct {
	Email             string `json:"email"`
	Reason            string `json:"reason"`
	Message           string `json:"message"`
	ActiveCompletions int    `json:"active_completions"`
	RetryAfter        int    `json:"retry_after,omitempty"`
}

type NativePoolStatus struct {
	Sessions          int                   `json:"sessions"`
	MaxSessions       int                   `json:"max_sessions"`
	MaxPerAccount     int                   `json:"max_per_account"`
	ActiveCompletions int                   `json:"active_completions"`
	WaitingTools      int                   `json:"waiting_tools"`
	Accounts          []NativeAccountStatus `json:"accounts"`
}

// Status is for the authenticated admin only. No cookies, tool arguments or
// credentials are returned, and busy sessions never block dashboard navigation.
func (m *NativeManager) Status(accounts []repository.Account) NativePoolStatus {
	now := time.Now()
	m.expire(now)
	m.mu.Lock()
	out := NativePoolStatus{Sessions: len(m.sessions), MaxSessions: m.maxSessions, MaxPerAccount: m.maxPerAccount, Accounts: []NativeAccountStatus{}}
	for _, n := range m.busy {
		out.ActiveCompletions += n
	}
	labels := map[string]string{"ready": "可用", "unusable": "缺少凭据或记录为失效，请刷新", "models_unknown": "模型记录未同步，请刷新", "quota": "最近记录显示全局额度耗尽", "cooldown": "上游错误后的短暂冷却", "busy": "并发名额已占满"}
	for _, a := range accounts {
		reason, until := m.accountReason(a, "", now)
		row := NativeAccountStatus{Email: a.Email, Reason: reason, Message: labels[reason], ActiveCompletions: m.busy[a.Email]}
		if !until.IsZero() {
			row.RetryAfter = max(1, int(until.Sub(now).Seconds()+0.999))
			row.Message += fmt.Sprintf("，约 %d 秒后重试", row.RetryAfter)
		}
		out.Accounts = append(out.Accounts, row)
	}
	sessions := make([]*nativeSession, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.mu.Unlock()
	for _, s := range sessions {
		if s.mu.TryLock() {
			if !s.closed && len(s.pending) > 0 {
				out.WaitingTools++
			}
			s.mu.Unlock()
		}
	}
	return out
}

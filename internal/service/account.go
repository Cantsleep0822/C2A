package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"gorm.io/gorm"
)

// PublicAccount 是前端账号视图。
type PublicAccount struct {
	Email            string                        `json:"email"`
	OrgUUID          string                        `json:"org_uuid"`
	Status           string                        `json:"status,omitempty"`
	CredentialStatus string                        `json:"credential_status,omitempty"`
	SubscriptionPlan string                        `json:"subscription_plan"`
	CreatedAt        time.Time                     `json:"created_at"`
	UpdatedAt        time.Time                     `json:"updated_at"`
	HasSession       bool                          `json:"has_session"`
	Usage            *repository.AccountUsage      `json:"usage"`
	UsageUpdatedAt   *time.Time                    `json:"usage_updated_at"`
	Models           []repository.AccountModel     `json:"models"`
	ModelsUpdatedAt  *time.Time                    `json:"models_updated_at"`
	RateLimits       []repository.AccountRateLimit `json:"rate_limits"`
}

func SessionKey(account *repository.Account) string {
	if account == nil || account.Cookies == nil {
		return ""
	}
	return account.Cookies["sessionKey"]
}

func AccountUsable(account *repository.Account) bool {
	return SessionKey(account) != "" && account.Status != "expired"
}

func AccountByEmail(email string) *repository.Account {
	account, _ := AccountByEmailContext(context.Background(), email)
	return account
}

// Missing/unusable accounts and failed database reads are different outcomes.
// In particular, a transient Turso failure must never clear a browser's account.
func AccountByEmailContext(ctx context.Context, email string) (*repository.Account, error) {
	if email == "" {
		return nil, nil
	}
	account, err := repository.AccountByEmailContext(ctx, email)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !AccountUsable(account) {
		return nil, nil
	}
	return account, nil
}

func PublicAccountView(account *repository.Account) *PublicAccount {
	if account == nil {
		return nil
	}
	return accountQuotas.publicView(account, time.Now())
}

func (q *accountQuotaTracker) publicView(account *repository.Account, now time.Time) *PublicAccount {
	limits := q.limits(*account, "", now)
	status := account.Status
	if status != "expired" && len(limits) > 0 {
		status = "limited"
	}
	usage, usageAt := account.Usage, account.UsageUpdatedAt
	q.mu.RLock()
	if e := q.entries[account.Email]; e != nil && !e.usageAt.IsZero() && (usageAt == nil || !usageAt.After(e.usageAt)) {
		at := e.usageAt
		usage, usageAt = e.usage, &at
	}
	q.mu.RUnlock()
	return &PublicAccount{
		Email:            account.Email,
		OrgUUID:          account.OrgUUID,
		Status:           status,
		CredentialStatus: account.Status,
		SubscriptionPlan: account.SubscriptionPlan,
		CreatedAt:        account.CreatedAt,
		UpdatedAt:        account.UpdatedAt,
		HasSession:       SessionKey(account) != "",
		Usage:            usage,
		UsageUpdatedAt:   usageAt,
		Models:           AccountModels(account),
		ModelsUpdatedAt:  account.ModelsUpdatedAt,
		RateLimits:       limits,
	}
}

// PublicAccounts 返回前端账号列表。
func PublicAccounts() []PublicAccount {
	src := repository.LoadAccounts()
	out := make([]PublicAccount, 0, len(src))
	for i := range src {
		out = append(out, *PublicAccountView(&src[i]))
	}
	return out
}

func StartAccountStatusMonitor() {
	go func() {
		for {
			time.Sleep(time.Duration(config.Get().StatusCheckIntervalSeconds) * time.Second)
			checkAccountStatuses()
		}
	}()
}

func RefreshAccount(email string) (*repository.Account, bool) {
	account := repository.AccountByEmail(email)
	sessionKey := SessionKey(account)
	if sessionKey == "" {
		return nil, false
	}

	client := NewClaudeAI(sessionKey, config.Get().Proxy, email)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	defer client.client.CloseIdleConnections()
	client.requestContext = ctx
	info, err := client.GetUserInfo()
	if repository.AccountByEmail(account.Email) == nil {
		return nil, false
	}
	if err != nil || info == nil || info.Email == "" {
		if err != nil && strings.Contains(err.Error(), "account_session_invalid") {
			if config.Get().RemoveInvalidAccount {
				repository.DeleteAccount(account.Email)
				slog.Warn("[账号刷新] 会话失效，已移除账号", "email", account.Email)
				return nil, true
			}
			repository.UpdateAccount(account.Email, func(a *repository.Account) { a.Status = "expired" })
			return repository.AccountByEmail(account.Email), false
		}
		repository.UpdateAccount(account.Email, func(a *repository.Account) { a.Status = "error" })
		slog.Warn("[账号刷新] 查询失败，保留账号", "email", account.Email, "err", err)
		return repository.AccountByEmail(account.Email), false
	}

	repository.UpdateAccount(account.Email, func(a *repository.Account) {
		a.Email, a.OrgUUID, a.Status = info.Email, info.OrgUUID, "active"
		a.SubscriptionPlan = info.SubscriptionPlan
		now := time.Now().UTC()
		a.Models, a.ModelsUpdatedAt = info.Models, &now
	})
	return repository.AccountByEmail(info.Email), false
}

// AccountModels 按套餐筛选目录；Free 仅开放 Sonnet 和 Haiku。
func AccountModels(account *repository.Account) []repository.AccountModel {
	models := []repository.AccountModel{}
	if account.SubscriptionPlan == "" {
		return models
	}
	for _, model := range account.Models {
		if account.SubscriptionPlan == "claude_free" && !strings.HasPrefix(model.ID, "claude-sonnet-") && !strings.HasPrefix(model.ID, "claude-haiku-") {
			continue
		}
		models = append(models, model)
	}
	return models
}

func AccountSupportsModel(account *repository.Account, model string) bool {
	base := strings.TrimSuffix(model, "-thinking")
	for _, available := range AccountModels(account) {
		if CanonicalModel(available.ID) == CanonicalModel(base) && (base == model || available.Thinking) {
			return true
		}
	}
	return false
}

// AccountSelectionLimit returns when any listed model becomes available if the
// mirror user has not picked one yet. Actual generations check their own model.
func AccountSelectionLimit(account *repository.Account, model string) time.Time {
	if account == nil {
		return time.Time{}
	}
	if model != "" {
		return AccountRateLimitUntil(account, model)
	}
	models := AccountModels(account)
	if len(models) == 0 {
		return AccountRateLimitUntil(account, "")
	}
	now := time.Now()
	accountQuotas.hydrate(*account)
	limits := accountQuotas.limits(*account, "", now)
	var earliest time.Time
	for _, candidate := range models {
		var until time.Time
		for _, limit := range limits {
			if quotaApplies(limit.Scope, candidate.ID) && limit.Until.After(until) {
				until = limit.Until
			}
		}
		if until.IsZero() {
			return time.Time{}
		}
		if earliest.IsZero() || until.Before(earliest) {
			earliest = until
		}
	}
	return earliest
}

func checkAccountStatuses() {
	for _, account := range repository.LoadAccounts() {
		if SessionKey(&account) == "" {
			continue
		}
		RefreshAccount(account.Email)
	}
}

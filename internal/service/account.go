package service

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"gorm.io/gorm"
)

// PublicAccount 是前端账号视图。
type PublicAccount struct {
	ID                 uint                           `json:"id"`
	Disabled           bool                           `json:"disabled"`
	Email              string                         `json:"email"`
	OrgUUID            string                         `json:"org_uuid"`
	Status             string                         `json:"status,omitempty"`
	CredentialStatus   string                         `json:"credential_status,omitempty"`
	StatusReason       string                         `json:"status_reason,omitempty"`
	SubscriptionPlan   string                         `json:"subscription_plan"`
	CreatedAt          time.Time                      `json:"created_at"`
	UpdatedAt          time.Time                      `json:"updated_at"`
	HasSession         bool                           `json:"has_session"`
	Usage              *repository.AccountUsage       `json:"usage"`
	UsageUpdatedAt     *time.Time                     `json:"usage_updated_at"`
	Models             []repository.AccountModel      `json:"models"`
	ModelsUpdatedAt    *time.Time                     `json:"models_updated_at"`
	RateLimits         []repository.AccountRateLimit  `json:"rate_limits"`
	NativeSetupDenials map[nativeSetupStage]time.Time `json:"native_setup_denials,omitempty"`
}

func SessionKey(account *repository.Account) string {
	if account == nil || account.Cookies == nil {
		return ""
	}
	return account.Cookies["sessionKey"]
}

const (
	accountOrganizationUnavailable = "organization_unavailable"
	accountIdentityMismatch        = "identity_mismatch"
)

func AccountUsable(account *repository.Account) bool {
	return account != nil && !account.Disabled && account.Status == "active" && SessionKey(account) != ""
}

func IsRejectedAccountSession(err error) bool {
	var failure *NativeError
	return errors.As(err, &failure) && failure.Status == http.StatusUnauthorized && failure.Code == "upstream_session_expired"
}

func accountStatusFromCheck(reason string) string {
	switch reason {
	case "account_check_session_rejected":
		return "expired"
	case "account_check_identity_mismatch":
		return accountIdentityMismatch
	case "account_check_organization_missing":
		return accountOrganizationUnavailable
	default:
		return ""
	}
}

// Store a bounded diagnosis only. Never persist a raw upstream response or URL.
func accountLookupReason(err error) string {
	var failure *NativeError
	var network net.Error
	var syntax *json.SyntaxError
	var shape *json.UnmarshalTypeError
	switch {
	case err == nil:
		return "missing_identity"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.As(err, &failure):
		if failure.Code == "upstream_redirect" {
			return "redirect"
		}
		if failure.Status >= 400 && failure.Status <= 599 {
			return "http_" + strconv.Itoa(failure.Status)
		}
	case errors.As(err, &syntax), errors.As(err, &shape):
		return "invalid_response"
	case errors.As(err, &network):
		if network.Timeout() {
			return "timeout"
		}
		return "connection_failed"
	}
	return "lookup_failed"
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
	now := time.Now()
	view := accountQuotas.publicView(account, now)
	view.NativeSetupDenials = nativeAccountSetupDenials(*account, now)
	return view
}

func (q *accountQuotaTracker) publicView(account *repository.Account, now time.Time) *PublicAccount {
	limits := q.limits(*account, "", now)
	status := account.Status
	if account.Disabled {
		status = "disabled"
	} else if !AccountUsable(account) {
		// One dashboard group, but preserve the evidence for refresh and automatic cleanup.
		status = "expired"
	} else if len(limits) > 0 {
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
		ID:               account.ID,
		Disabled:         account.Disabled,
		Email:            account.Email,
		OrgUUID:          account.OrgUUID,
		Status:           status,
		CredentialStatus: account.Status,
		StatusReason:     account.StatusReason,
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

func RefreshAccount(email string) (*repository.Account, bool, error) {
	account, err := repository.AccountByEmailContext(context.Background(), email)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, nil
	}
	if err != nil || account.Disabled {
		return account, false, err
	}
	if SessionKey(account) == "" {
		return nil, false, nil
	}

	client := NewClaudeAI(SessionKey(account), config.Get().Proxy, email)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	defer client.client.CloseIdleConnections()
	client.requestContext = ctx
	observed, lookupErr := client.lookupAccount(ctx)
	result := accountValidationResult(*account, observed, lookupErr)
	remove := IsRejectedAccountSession(lookupErr) && config.Get().RemoveInvalidAccount
	// The lookup may have exhausted its timeout. Saving the observation gets
	// its own bounded database deadline, including when the lookup timed out.
	if !repository.SaveAccountValidation(context.Background(), *account, result, remove) {
		return nil, false, errors.New("account validation could not be saved")
	}
	if remove {
		return nil, true, nil
	}
	updated, err := repository.AccountByEmailContext(context.Background(), email)
	return updated, false, err
}

func accountValidationResult(account repository.Account, observed *ClaudeAccount, err error) repository.Account {
	check := nativeSetupAccountCheck(account, account.OrgUUID, observed, err)
	if status := accountStatusFromCheck(check); status != "" {
		return repository.Account{Status: status, StatusReason: check}
	}
	if err == nil && observed != nil && observed.EmailAddress != "" {
		info := observed.userInfoForOrganization(account.OrgUUID)
		if info.OrgUUID != "" {
			now := time.Now().UTC()
			return repository.Account{Status: "active", OrgUUID: info.OrgUUID,
				SubscriptionPlan: info.SubscriptionPlan, Models: info.Models, ModelsUpdatedAt: &now}
		}
		check = "missing_organization"
	} else {
		check = accountLookupReason(err)
	}
	// An inconclusive read does not invalidate a prior, more specific finding.
	switch account.Status {
	case "expired", accountIdentityMismatch, accountOrganizationUnavailable:
		return repository.Account{Status: account.Status, StatusReason: account.StatusReason}
	}
	return repository.Account{Status: "error", StatusReason: check}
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
		if account.Disabled || SessionKey(&account) == "" {
			continue
		}
		RefreshAccount(account.Email)
	}
}

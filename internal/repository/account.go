package repository

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"gorm.io/gorm/clause"
)

// Account 是一条账号记录。
type Account struct {
	ID               uint              `json:"-" gorm:"primaryKey"`
	Email            string            `json:"email" gorm:"uniqueIndex;not null"`
	OrgUUID          string            `json:"org_uuid" gorm:"column:org_uuid"`
	Cookies          map[string]string `json:"-" gorm:"serializer:json"`
	Status           string            `json:"status,omitempty"`
	StatusReason     string            `json:"status_reason,omitempty"`
	Disabled         bool              `json:"disabled" gorm:"not null;default:false"`
	SubscriptionPlan string            `json:"subscription_plan"`
	CreatedAt        time.Time         `json:"created_at"`
	UpdatedAt        time.Time         `json:"updated_at"`
	Usage            *AccountUsage     `json:"usage" gorm:"serializer:json;type:text"`
	UsageUpdatedAt   *time.Time        `json:"usage_updated_at"`
	Models           []AccountModel    `json:"models" gorm:"serializer:json;type:text"`
	ModelsUpdatedAt  *time.Time        `json:"models_updated_at"`
	Quota            *AccountQuota     `json:"-" gorm:"serializer:json;type:text"`
	QuotaUpdatedAt   *time.Time        `json:"-"`
}

// Quota is independent of credential status. Expired deadlines need no write
// to become usable again; observations survive process restarts.
type AccountQuota struct {
	Limits map[string]AccountRateLimit `json:"limits"`
}

type AccountRateLimit struct {
	Scope      string    `json:"scope"`
	Until      time.Time `json:"until"`
	ObservedAt time.Time `json:"observed_at"`
	Source     string    `json:"source"`
	Attempts   int       `json:"attempts,omitempty"`
	Window     string    `json:"window,omitempty"`
}

type AccountModel struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Thinking      bool   `json:"thinking"`
	ContextWindow int    `json:"context_window"`
}

// AccountUsage 保存每个额度窗口最近收到的数据。
type AccountUsage struct {
	Type         string                 `json:"type,omitempty"`
	OverageInUse bool                   `json:"overageInUse,omitempty"`
	Windows      map[string]UsageWindow `json:"windows"`
}

type UsageWindow struct {
	Status        string     `json:"status"`
	ResetsAt      int64      `json:"resets_at,omitempty"`
	Utilization   *float64   `json:"utilization,omitempty"`
	ObservedAt    *time.Time `json:"observed_at,omitempty"`
	UtilizationAt *time.Time `json:"utilization_at,omitempty"`
}

// LoadAccounts 读取全部账号。
func LoadAccounts() []Account {
	out, err := LoadAccountsContext(context.Background())
	if err != nil {
		slog.Warn("[账号] 数据库读取失败")
	}
	return out
}

// Keep a database failure distinct from an empty pool, and honor cancellation.
func LoadAccountsContext(parent context.Context) ([]Account, error) {
	if db == nil {
		return nil, fmt.Errorf("account database unavailable")
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	out := []Account{}
	err := readWithRetry(ctx, func() error {
		out = []Account{}
		return db.WithContext(ctx).Order("id ASC").Find(&out).Error
	})
	return out, err
}

// AccountByEmail 按邮箱取账号。
func AccountByEmail(email string) *Account {
	account, _ := AccountByEmailContext(context.Background(), email)
	return account
}

func AccountByEmailContext(parent context.Context, email string) (*Account, error) {
	if email == "" || db == nil {
		return nil, fmt.Errorf("account database or identifier unavailable")
	}
	var a Account
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	if err := readWithRetry(ctx, func() error {
		a = Account{}
		return db.WithContext(ctx).Where("email = ?", email).First(&a).Error
	}); err != nil {
		return nil, err
	}
	return &a, nil
}

// UpsertAccount 写入或更新账号。
func UpsertAccount(a *Account) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db := db.WithContext(ctx)
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "email"}},
		DoUpdates: clause.AssignmentColumns([]string{"org_uuid", "cookies", "status", "status_reason", "subscription_plan", "updated_at", "models", "models_updated_at"}),
	}).Create(a).Error
}

// UpdateAccount 修改指定账号。
func UpdateAccount(email string, mutate func(*Account)) bool {
	return UpdateAccountContext(context.Background(), email, mutate)
}

func UpdateAccountContext(parent context.Context, email string, mutate func(*Account)) bool {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	db := db.WithContext(ctx)
	a, err := AccountByEmailContext(ctx, email)
	if err != nil {
		return false
	}
	mutate(a)
	// Never recreate a deleted account or overwrite an administrator's decision.
	out := db.Model(&Account{}).Where("id = ? AND updated_at = ? AND disabled = ?", a.ID, a.UpdatedAt, false).
		Select("*").Omit("ID", "Disabled", "Usage", "UsageUpdatedAt", "Quota", "QuotaUpdatedAt").Updates(a)
	return out.Error == nil && out.RowsAffected == 1
}

// Apply only the account revision whose credentials were checked upstream.
// Quota and usage updates have their own timestamps and are never overwritten.
func SaveAccountValidation(parent context.Context, checked, result Account, remove bool) bool {
	if db == nil || checked.ID == 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	query := db.WithContext(ctx).Model(&Account{}).Where("id = ? AND updated_at = ? AND disabled = ?", checked.ID, checked.UpdatedAt, false)
	if remove {
		if result.Status != "expired" {
			return false
		}
		out := query.Delete(&Account{})
		return out.Error == nil && out.RowsAffected == 1
	}
	fields := []string{"Status", "StatusReason", "UpdatedAt"}
	if result.Status == "active" {
		fields = append(fields, "OrgUUID", "SubscriptionPlan", "Models", "ModelsUpdatedAt")
	}
	result.UpdatedAt = time.Now().UTC()
	out := query.Select(fields).Updates(&result)
	return out.Error == nil && out.RowsAffected == 1
}

func UpdateAccountQuota(email string, quota *AccountQuota, capturedAt time.Time) error {
	return UpdateAccountQuotaContext(context.Background(), email, quota, capturedAt)
}

func UpdateAccountQuotaContext(parent context.Context, email string, quota *AccountQuota, capturedAt time.Time) error {
	if db == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	return db.WithContext(ctx).Model(&Account{}).
		Where("email = ? AND (quota_updated_at IS NULL OR quota_updated_at < ?)", email, capturedAt).
		Select("Quota", "QuotaUpdatedAt").
		UpdateColumns(&Account{Quota: quota, QuotaUpdatedAt: &capturedAt}).Error
}

// UpdateAccountUsage 只更新额度，避免与账号刷新互相覆盖。
func UpdateAccountUsage(email string, usage *AccountUsage, capturedAt time.Time) error {
	return UpdateAccountUsageContext(context.Background(), email, usage, capturedAt)
}

func UpdateAccountUsageContext(parent context.Context, email string, usage *AccountUsage, capturedAt time.Time) error {
	if db == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	return db.WithContext(ctx).Model(&Account{}).
		Where("email = ? AND (usage_updated_at IS NULL OR usage_updated_at < ?)", email, capturedAt).
		Select("Usage", "UsageUpdatedAt").
		UpdateColumns(&Account{Usage: usage, UsageUpdatedAt: &capturedAt}).Error
}

// DeleteAccount 删除账号。
func DeleteAccount(email string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db := db.WithContext(ctx)
	res := db.Where("email = ?", email).Delete(&Account{})
	if res.Error != nil {
		return 0
	}
	return int(res.RowsAffected)
}

// ChangeAccounts applies a single statement to the selected database rows.
// A manual hold is independent of credential checks, imports and usage updates.
func ChangeAccounts(parent context.Context, ids []uint, action string) (int64, error) {
	if db == nil || len(ids) == 0 {
		return 0, fmt.Errorf("missing database or account selection")
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	query := db.WithContext(ctx).Model(&Account{}).Where("id IN ?", ids)
	switch action {
	case "disable", "restore":
		disable := action == "disable"
		query = query.Where("disabled = ?", !disable).UpdateColumn("disabled", disable)
	case "delete":
		query = query.Delete(&Account{})
	case "delete_expired":
		query = query.Where("status = ? AND disabled = ?", "expired", false).Delete(&Account{})
	default:
		return 0, fmt.Errorf("invalid account action")
	}
	return query.RowsAffected, query.Error
}

// Keep the legacy cleanup endpoint confined to currently expired, enabled rows.
func DeleteExpiredAccounts(parent context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	var rows []Account
	err := db.WithContext(ctx).Clauses(clause.Returning{Columns: []clause.Column{{Name: "email"}}}).
		Where("status = ? AND disabled = ?", "expired", false).Delete(&rows).Error
	emails := make([]string, 0, len(rows))
	for _, row := range rows {
		emails = append(emails, row.Email)
	}
	return emails, err
}

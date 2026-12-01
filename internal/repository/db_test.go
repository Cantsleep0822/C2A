package repository

import (
	"context"
	"errors"
	"net/url"
	"os"
	"testing"
	"time"

	"claude2api/internal/config"
	"github.com/glebarez/sqlite"
)

func TestDatabasePersistsAccountsKeysAndSettings(t *testing.T) {
	t.Setenv("TURSO_DATABASE_URL", "")
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv("ADMIN_PASSWORD", "test-password")
	config.Load()
	if err := InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { CloseDB() })
	if err := ConfigureSettings(); err != nil {
		t.Fatal(err)
	}
	if err := UpsertAccount(&Account{Email: "test@example.test", OrgUUID: "org", Cookies: map[string]string{"sessionKey": "test-only"}, Status: "active"}); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateAPIKey("test", "test-api-key"); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Update(map[string]any{"retry_count": 3, "admin_password": "ui-value"}); err != nil {
		t.Fatal(err)
	}
	if err := CloseDB(); err != nil {
		t.Fatal(err)
	}
	config.Load()
	if err := InitDB(); err != nil {
		t.Fatal(err)
	}
	if err := ConfigureSettings(); err != nil {
		t.Fatal(err)
	}
	if a := AccountByEmail("test@example.test"); a == nil || a.Cookies["sessionKey"] != "test-only" {
		t.Fatal("account not persisted")
	}
	if !ValidateAPIKey("test-api-key") || config.Get().RetryCount != 3 || config.Get().AdminPassword != "test-password" {
		t.Fatal("key/settings not restored or env precedence lost")
	}
	if err := Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestAccountQuotaPersistsWithoutCredentialRefreshClobber(t *testing.T) {
	t.Setenv("TURSO_DATABASE_URL", "")
	t.Setenv("DATA_DIR", t.TempDir())
	config.Load()
	if err := InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { CloseDB() })
	a := &Account{Email: "quota@example.test", Status: "active"}
	if err := UpsertAccount(a); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	until := now.Add(7 * 24 * time.Hour)
	quota := &AccountQuota{Limits: map[string]AccountRateLimit{"all": {Scope: "all", Until: until, ObservedAt: now, Source: "official_reset"}}}
	if err := UpdateAccountQuota(a.Email, quota, now); err != nil {
		t.Fatal(err)
	}
	if !UpdateAccount(a.Email, func(a *Account) { a.SubscriptionPlan = "refreshed" }) {
		t.Fatal("refresh failed")
	}
	if err := UpdateAccountQuota(a.Email, &AccountQuota{}, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	CloseDB()
	if err := InitDB(); err != nil {
		t.Fatal(err)
	}
	saved := AccountByEmail(a.Email)
	if saved.Quota == nil || !saved.Quota.Limits["all"].Until.Equal(until) || saved.Status != "active" || saved.SubscriptionPlan != "refreshed" {
		t.Fatalf("quota lost on refresh or restart: %+v", saved)
	}
}

func TestTursoCredentialsEncodedAndNoInsecureURL(t *testing.T) {
	dsn, err := tursoDSN("libsql://db.example.test", "a+b&c")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(dsn)
	if u.Scheme != "https" || u.Query().Get("authToken") != "a+b&c" {
		t.Fatal("token encoding failed")
	}
	for _, target := range []string{"file:local.db", "http://example.test", "https://user@example.test"} {
		if _, err = tursoDSN(target, "token"); err == nil {
			t.Fatalf("unsafe URL accepted: %s", target)
		}
	}
}

func TestAccountAndLogDatabaseFailuresAreNotEmptySuccesses(t *testing.T) {
	if err := initDatabase(sqlite.Open(":memory:"), nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { CloseDB() })
	accounts, err := LoadAccountsContext(context.Background())
	if err != nil || len(accounts) != 0 {
		t.Fatalf("empty pool: %v %v", accounts, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := LoadAccountsContext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
	if _, _, err := LoadAPILogs(ctx, 10, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("log cancellation lost: %v", err)
	}
	if valid, err := ValidateAPIKeyContext(context.Background(), "missing"); valid || err != nil {
		t.Fatal("missing key must be an authentication failure")
	}
	if _, err := ValidateAPIKeyContext(ctx, "missing"); !errors.Is(err, context.Canceled) {
		t.Fatalf("key check cancellation lost: %v", err)
	}
	CloseDB()
	if _, err := ValidateAPIKeyContext(context.Background(), "missing"); err == nil {
		t.Fatal("offline database looked like an invalid API key")
	}
	if _, err := LoadAccountsContext(context.Background()); err == nil {
		t.Fatal("offline database looked like empty pool")
	}
	if _, _, err := LoadAPILogs(context.Background(), 10, 0); err == nil {
		t.Fatal("offline database looked like empty logs")
	}
}

// Opt-in verification against a dedicated Turso database; uses the same
// migrations and repository writes as deployment. Never runs in offline CI.
func TestLiveTurso(t *testing.T) {
	if os.Getenv("RUN_LIVE_TURSO_TESTS") != "1" {
		t.Skip("set RUN_LIVE_TURSO_TESTS=1 with a dedicated test Turso database")
	}
	if os.Getenv("TURSO_DATABASE_URL") == "" {
		t.Fatal("TURSO_DATABASE_URL is required")
	}
	config.Load()
	if err := InitDB(); err != nil {
		t.Fatal(err)
	}
	defer CloseDB()
	if err := ConfigureSettings(); err != nil {
		t.Fatal(err)
	}
	if err := Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	key, err := CreateAPIKey("live-database-probe", "")
	if err != nil {
		t.Fatal(err)
	}
	defer DeleteAPIKey(key.ID)
	if !ValidateAPIKey(key.Key) {
		t.Fatal("Turso read-after-write failed")
	}
}

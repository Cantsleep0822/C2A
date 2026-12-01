package service

import (
	"context"
	"testing"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"gopkg.in/yaml.v3"
)

func TestNativeRechecksQuotaAfterWarmupBeforeGeneration(t *testing.T) {
	before, _ := yaml.Marshal(config.Get())
	t.Cleanup(func() { _ = config.ConfigurePersistence(before, nil) })
	if err := config.ConfigurePersistence([]byte("retry_count: 1\n"), nil); err != nil {
		t.Fatal(err)
	}
	m, backends := nativeFixture(t, 2)
	original := m.backend
	m.backend = func(ctx context.Context, account, model string) (NativeBackend, error) {
		if account == "account-0" {
			m.quotas.observeLimit(account, model, nil, time.Now())
		}
		return original(ctx, account, model)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go backends["account-1"].send(t, finalEvents...)
	out, err := m.Run(ctx, nativeReq(), nil)
	if err != nil || out.Account != "account-1" {
		t.Fatalf("fresh request did not select an eligible account: %+v %v", out, err)
	}
	backends["account-0"].mu.Lock()
	opens := backends["account-0"].opens
	backends["account-0"].mu.Unlock()
	if opens != 0 || m.Status(nil).ActiveCompletions != 0 {
		t.Fatal("blocked generation started or leaked a slot")
	}
}

func TestNativeWarmupQuotaPreservesRestoredConversation(t *testing.T) {
	before, _ := yaml.Marshal(config.Get())
	t.Cleanup(func() { _ = config.ConfigurePersistence(before, nil) })
	t.Setenv("TURSO_DATABASE_URL", "")
	t.Setenv("DATA_DIR", t.TempDir())
	if err := config.ConfigurePersistence([]byte("delete_chat: false\n"), nil); err != nil {
		t.Fatal(err)
	}
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.CloseDB() })
	m, backends := nativeFixture(t, 1)
	saved := &repository.NativeContinuation{SessionID: "ns_warmup_saved", Owner: "tenant-a", Account: "account-0", Model: nativeReq().Model, ParentID: "retained-parent", ConversationID: "retained-conversation"}
	if err := repository.SaveNativeContinuation(context.Background(), saved); err != nil {
		t.Fatal(err)
	}
	resumes := 0
	m.resumeBackend = func(_ context.Context, state *repository.NativeContinuation) (NativeBackend, error) {
		resumes++
		m.quotas.observeLimit(state.Account, state.Model, nil, time.Now())
		return backends[state.Account], nil
	}
	r := nativeReq()
	r.ResumeID = saved.SessionID
	_, err := m.Run(context.Background(), r, nil)
	requireNativeError(t, err, "native_account_rate_limited")
	if backends[saved.Account].opens != 0 || m.Status(nil).ActiveCompletions != 0 {
		t.Fatal("warm-up quota opened a generation or retained a slot")
	}
	if retained, err := repository.LoadNativeContinuation(context.Background(), r.Owner, r.ResumeID, ""); err != nil || retained == nil || retained.ParentID != saved.ParentID {
		t.Fatalf("warm-up quota consumed the saved continuation: %v", err)
	}
	m.quotas.mu.Lock()
	m.quotas.entries[saved.Account].limits = map[string]repository.AccountRateLimit{}
	m.quotas.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go backends[saved.Account].send(t, finalEvents...)
	out, err := m.Run(ctx, r, nil)
	if err != nil || out.SessionID != saved.SessionID || resumes != 1 || len(backends[saved.Account].parents) != 1 || backends[saved.Account].parents[0] != saved.ParentID {
		t.Fatalf("warm-up quota lost the pinned conversation: %+v %v", out, err)
	}
}

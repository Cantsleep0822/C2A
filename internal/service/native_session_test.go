package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"gopkg.in/yaml.v3"
)

type fakeNative struct {
	mu       sync.Mutex
	writer   *io.PipeWriter
	opens    int
	parents  []string
	requests []NativeRequest
	results  []NativeResult
	closed   chan struct{}
	once     sync.Once
}

func (f *fakeNative) Open(ctx context.Context, parent string, r NativeRequest) (io.ReadCloser, error) {
	reader, writer := io.Pipe()
	f.mu.Lock()
	f.writer = writer
	f.opens++
	f.parents = append(f.parents, parent)
	f.requests = append(f.requests, r)
	f.mu.Unlock()
	go func() { <-ctx.Done(); writer.CloseWithError(ctx.Err()) }()
	return reader, nil
}
func (f *fakeNative) Submit(_ context.Context, r NativeResult) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results = append(f.results, r)
	return nil
}
func (f *fakeNative) Close()                 { f.once.Do(func() { close(f.closed) }) }
func (f *fakeNative) ConversationID() string { return "fixture-conversation" }
func (f *fakeNative) send(t *testing.T, events ...string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var writer *io.PipeWriter
	for writer == nil {
		f.mu.Lock()
		writer = f.writer
		f.mu.Unlock()
		if time.Now().After(deadline) {
			t.Error("stream was not opened")
			return
		}
		time.Sleep(time.Millisecond)
	}
	for _, event := range events {
		if _, err := fmt.Fprintf(writer, "event: ignored\r\ndata: %s\r\n\r\n", event); err != nil {
			return
		}
	}
}

func nativeFixture(t *testing.T, n int) (*NativeManager, map[string]*fakeNative) {
	t.Helper()
	accounts := []repository.Account{}
	backends := map[string]*fakeNative{}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("account-%d", i)
		accounts = append(accounts, repository.Account{Email: id, Status: "active", SubscriptionPlan: "claude_free", Cookies: map[string]string{"sessionKey": "test-only"}, Models: []repository.AccountModel{{ID: "claude-sonnet-test"}}})
		backends[id] = &fakeNative{closed: make(chan struct{})}
	}
	m := NewNativeManager(func() []repository.Account { return accounts }, func(_ context.Context, id, model string) (NativeBackend, error) { return backends[id], nil })
	t.Cleanup(m.Close)
	return m, backends
}
func nativeReq() NativeRequest {
	return NativeRequest{Owner: "tenant-a", Model: "claude-sonnet-test", Text: "use echo", Tools: []map[string]any{{"name": "echo", "input_schema": map[string]any{"type": "object", "properties": map[string]any{"nested": map[string]any{"type": "object"}}}}}}
}

func TestAccountQuotaDeadlineBackoffAndConcurrency(t *testing.T) {
	q := newAccountQuotaTracker()
	now := time.Now().UTC().Truncate(time.Second)
	a := repository.Account{Email: "quota-fixture"}
	until := q.observeLimit(a.Email, "claude-sonnet-test", nil, now)
	if until != now.Add(time.Minute) {
		t.Fatal("incorrect first fallback")
	}
	var workers sync.WaitGroup
	for i := 0; i < 32; i++ {
		workers.Add(1)
		go func() { defer workers.Done(); q.observeLimit(a.Email, "claude-sonnet-test", nil, now.Add(time.Second)) }()
	}
	workers.Wait()
	if end := q.blocked(a, "claude-haiku-test", now); end != until {
		t.Fatal("concurrent failures extended fallback")
	}
	until = q.observeLimit(a.Email, "claude-sonnet-test", nil, until.Add(time.Second))
	if until.Sub(now) != 181*time.Second {
		t.Fatal("new failed probe did not back off")
	}
	// A failed old stream's later success cannot release the current block.
	q.success(a.Email, "claude-sonnet-test", now)
	if q.blocked(a, "claude-sonnet-test", now).IsZero() {
		t.Fatal("inflight success cleared quota")
	}
	q.success(a.Email, "claude-sonnet-test", until)
	if !q.blocked(a, "claude-sonnet-test", until).IsZero() {
		t.Fatal("expired block survived success")
	}
	if got := q.observeLimit(a.Email, "claude-sonnet-test", nil, until.Add(time.Second)); got != until.Add(61*time.Second) {
		t.Fatal("successful recovery did not reset backoff")
	}
}

func TestAccountQuotaOfficialWindowsSurviveRestartAndRespectModels(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	old := now.Add(-time.Hour)
	a := repository.Account{Email: "persist-fixture", UsageUpdatedAt: &old, Usage: &repository.AccountUsage{Windows: map[string]repository.UsageWindow{
		"5h": {Status: "exceeded_limit", ResetsAt: now.Add(time.Hour).Unix()},
		"7d": {Status: "exceeded_limit", ResetsAt: now.Add(3 * 24 * time.Hour).Unix()},
	}}}
	q := newAccountQuotaTracker()
	q.hydrate(a)
	if end := q.blocked(a, "claude-sonnet-test", now); end != now.Add(3*24*time.Hour) {
		t.Fatalf("longest blocking official window lost: %v", end)
	}
	q.observeUsage(a.Email, a.Usage, now)
	if end := q.observeLimit(a.Email, "claude-sonnet-test", []repository.AccountRateLimit{{Scope: "all", Until: now.Add(time.Minute), ObservedAt: now, Source: "retry_after"}}, now); end != now.Add(3*24*time.Hour) {
		t.Fatal("short Retry-After hid a longer active quota window")
	}
	if !q.blocked(a, "claude-sonnet-test", now.Add(3*24*time.Hour)).IsZero() {
		t.Fatal("expiry required a write or probe")
	}
	hints := []repository.AccountRateLimit{{Scope: "opus", Until: now.Add(2 * time.Hour), ObservedAt: now, Source: "official_reset"}}
	b := repository.Account{Email: "model-fixture"}
	q.observeLimit(b.Email, "claude-opus-test", hints, now)
	if q.blocked(b, "claude-opus-test", now).IsZero() || !q.blocked(b, "claude-sonnet-test", now).IsZero() {
		t.Fatal("model-scoped quota spilled into unrelated model")
	}
	q.mu.RLock()
	b.Quota = cloneQuota(q.entries[b.Email])
	at := q.entries[b.Email].updated
	q.mu.RUnlock()
	b.QuotaUpdatedAt = &at
	restarted := newAccountQuotaTracker()
	restarted.hydrate(b)
	if restarted.blocked(b, "claude-opus-test", now) != now.Add(2*time.Hour) {
		t.Fatal("persisted HTTP quota lost")
	}
}

func TestQuotaProbePromotesFallbackWithoutBlockingDispatch(t *testing.T) {
	q := newAccountQuotaTracker()
	now := time.Now().UTC().Truncate(time.Second)
	a := repository.Account{Email: "probe-fixture"}
	q.observeLimit(a.Email, "claude-sonnet-test", nil, now)
	q.mu.RLock()
	a.Quota = cloneQuota(q.entries[a.Email])
	at := q.entries[a.Email].updated
	q.mu.RUnlock()
	a.QuotaUpdatedAt = &at
	usage := &repository.AccountUsage{Windows: map[string]repository.UsageWindow{"5h": {Status: "exceeded_limit", ResetsAt: now.Add(30 * time.Second).Unix()}}}
	q.observeUsage(a.Email, usage, now.Add(time.Second))
	if end := q.blocked(a, "claude-sonnet-test", now.Add(31*time.Second)); !end.IsZero() {
		t.Fatalf("stale database fallback overrode official shorter reset: %v", end)
	}
	q.hydrate(a)
	if !q.blocked(a, "claude-sonnet-test", now.Add(31*time.Second)).IsZero() {
		t.Fatal("stale SELECT reintroduced fallback")
	}
}

func TestNativeLongRunningToolKeepsOriginalStream(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	f := backends["account-0"]
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go f.send(t, toolEvents("long-local-tool")...)
	first, err := m.Run(ctx, nativeReq(), nil)
	if err != nil {
		t.Fatal(err)
	}
	m.expire(time.Now().Add(10 * time.Minute))
	// Another generation on the same account may hit quota while this tool
	// is local. Its real receipt still belongs on the already-open stream.
	m.quotas.observeLimit(first.Account, nativeReq().Model, nil, time.Now())
	r := nativeReq()
	r.Results = []NativeResult{{ID: "long-local-tool", Content: "finished after ten minutes"}}
	go f.send(t, finalEvents...)
	out, err := m.Run(ctx, r, nil)
	if err != nil || out.SessionID != first.SessionID || f.opens != 1 || len(f.results) != 1 {
		t.Fatalf("long tool stream not preserved: %+v %v", out, err)
	}
}

func TestQuotaPartialUsagePreservesUnreportedWindows(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	q := newAccountQuotaTracker()
	a := repository.Account{Email: "partial"}
	q.observeUsage(a.Email, &repository.AccountUsage{Windows: map[string]repository.UsageWindow{
		"5h":      {Status: "exceeded_limit", ResetsAt: now.Add(time.Hour).Unix()},
		"7d":      {Status: "exceeded_limit", ResetsAt: now.Add(3 * 24 * time.Hour).Unix()},
		"7d_opus": {Status: "exceeded_limit", ResetsAt: now.Add(7 * 24 * time.Hour).Unix()},
	}}, now)
	q.observeUsage(a.Email, &repository.AccountUsage{Windows: map[string]repository.UsageWindow{
		"5h": {Status: "within_limit", ResetsAt: now.Add(time.Hour).Unix()},
	}}, now.Add(time.Second))
	if got := q.blocked(a, "claude-sonnet-test", now); got != now.Add(3*24*time.Hour) {
		t.Fatalf("partial snapshot cleared weekly global block: %v", got)
	}
	if got := q.blocked(a, "claude-opus-test", now); got != now.Add(7*24*time.Hour) {
		t.Fatalf("partial snapshot cleared model block: %v", got)
	}
	q.observeUsage(a.Email, &repository.AccountUsage{Windows: map[string]repository.UsageWindow{
		"7d": {Status: "within_limit", ResetsAt: now.Add(3 * 24 * time.Hour).Unix()},
	}}, now.Add(2*time.Second))
	if !q.blocked(a, "claude-sonnet-test", now).IsZero() || q.blocked(a, "claude-opus-test", now).IsZero() {
		t.Fatal("explicit recovery cleared wrong windows")
	}
}

func TestQuotaObservationOrderNeverRegressesPersistence(t *testing.T) {
	q := newAccountQuotaTracker()
	now := time.Now()
	q.observeLimit("ordered", "claude-sonnet-test", nil, now)
	q.observeLimit("ordered", "claude-sonnet-test", nil, now.Add(-time.Second))
	q.mu.RLock()
	defer q.mu.RUnlock()
	if !q.entries["ordered"].updated.After(now) {
		t.Fatal("late old observation regressed the persistence timestamp")
	}
}

func TestQuotaMessageLimitWithoutResetUsesBackoff(t *testing.T) {
	q := newAccountQuotaTracker()
	now := time.Now()
	a := repository.Account{Email: "no-reset"}
	q.observeMessageLimit(a.Email, "claude-sonnet-test", []byte(`{"type":"exceeded_limit"}`), now)
	if got := q.blocked(a, "claude-sonnet-test", now); got != now.Add(time.Minute) {
		t.Fatalf("explicit exhausted quota without reset was ignored: %v", got)
	}
	b := repository.Account{Email: "other-model"}
	data := fmt.Sprintf(`{"type":"exceeded_limit","windows":{"7d_opus":{"status":"exceeded_limit","resets_at":%d}}}`, now.Add(time.Hour).Unix())
	q.observeMessageLimit(b.Email, "claude-sonnet-test", []byte(data), now)
	if !q.blocked(b, "claude-sonnet-test", now).IsZero() || q.blocked(b, "claude-opus-test", now).IsZero() {
		t.Fatal("unrelated model quota blocked a valid stream")
	}
}

func TestFreeQuotaSSEAndClosedToolRetryKeepOfficialDeadline(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	f := backends["account-0"]
	reset := time.Now().UTC().Truncate(time.Second).Add(4 * time.Hour)
	go f.send(t, toolEvents("free-quota-tool")...)
	r := nativeReq()
	first, err := m.Run(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	go f.send(t, `{"type":"message_limit","message_limit":`+freeQuotaSnapshot(reset)+`}`, `{"type":"message_delta","delta":{"stop_reason":"usage_limit"}}`, `{"type":"message_stop"}`)
	accounts, _ := m.accounts(context.Background())
	deadline := time.Now().Add(2 * time.Second)
	for m.quotas.publicView(&accounts[0], time.Now()).Status != "limited" {
		if time.Now().After(deadline) {
			t.Fatal("limit waited for the next tool result")
		}
		time.Sleep(time.Millisecond)
	}
	r.Results = []NativeResult{{ID: "free-quota-tool", Content: "done"}}
	for range 2 {
		out, err := m.Run(context.Background(), r, nil)
		requireNativeError(t, err, "native_session_failed")
		failure := err.(*NativeError)
		if !failure.NoRetry || failure.Status != 422 || failure.RetryAfter != 0 || failure.CauseCode != "upstream_rate_limited" || failure.CauseStatus != 429 || !strings.Contains(failure.Message, reset.Format(time.RFC3339)) || out.SessionID != first.SessionID {
			t.Fatalf("closed stream lost quota metadata: %+v", failure)
		}
	}
	view := m.quotas.publicView(&accounts[0], time.Now())
	if len(view.RateLimits) != 1 || !view.RateLimits[0].Until.Equal(reset) {
		t.Fatalf("retries extended official recovery time: %+v", view.RateLimits)
	}
	if m.quotas.publicView(&accounts[0], reset).Status != "active" {
		t.Fatal("official expiry still blocked account")
	}
}

func TestQuotaBackgroundPersistenceAndShutdown(t *testing.T) {
	before, _ := yaml.Marshal(config.Get())
	t.Cleanup(func() { _ = config.ConfigurePersistence(before, nil) })
	t.Setenv("TURSO_DATABASE_URL", "")
	t.Setenv("DATA_DIR", t.TempDir())
	config.Load()
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repository.CloseDB() })
	a := &repository.Account{Email: "background-quota", Status: "active"}
	if err := repository.UpsertAccount(a); err != nil {
		t.Fatal(err)
	}
	q := newAccountQuotaTracker()
	ctx, cancel := context.WithCancel(context.Background())
	q.done = make(chan struct{})
	go q.run(ctx)
	t.Cleanup(func() { cancel(); <-q.done })
	now := time.Now().UTC().Truncate(time.Second)
	q.observeMessageLimit(a.Email, "claude-sonnet-test", []byte(fmt.Sprintf(`{"type":"exceeded_limit","resetsAt":%d}`, now.Add(time.Hour).Unix())), now)
	deadline := time.Now().Add(2 * time.Second)
	for {
		saved := repository.AccountByEmail(a.Email)
		if saved != nil && saved.Quota != nil && saved.Usage != nil {
			if got := newAccountQuotaTracker().blocked(*saved, "claude-sonnet-test", now); got != now.Add(time.Hour) {
				t.Fatalf("worker persisted the wrong deadline: %v", got)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background worker did not persist quota and usage")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-q.done:
	case <-time.After(time.Second):
		t.Fatal("idle monitor shutdown did not complete")
	}
}

func TestNativeLimitedCompletedConversationRemainsResumable(t *testing.T) {
	before, _ := yaml.Marshal(config.Get())
	t.Cleanup(func() { _ = config.ConfigurePersistence(before, nil) })
	t.Setenv("TURSO_DATABASE_URL", "")
	t.Setenv("DATA_DIR", t.TempDir())
	config.Load()
	_ = config.ConfigurePersistence([]byte("delete_chat: false\n"), nil)
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repository.CloseDB() })
	m, backends := nativeFixture(t, 1)
	resumes := 0
	m.resumeBackend = func(_ context.Context, saved *repository.NativeContinuation) (NativeBackend, error) {
		resumes++
		if saved.ParentID != "retained-parent" {
			t.Error("retained parent changed")
		}
		return backends["account-0"], nil
	}
	saved := &repository.NativeContinuation{SessionID: "ns_quota_saved", Owner: "tenant-a", Account: "account-0", Model: nativeReq().Model, ParentID: "retained-parent", ConversationID: "retained-conversation"}
	if err := repository.SaveNativeContinuation(context.Background(), saved); err != nil {
		t.Fatal(err)
	}
	r := nativeReq()
	r.ResumeID = saved.SessionID
	m.quotas.observeLimit(saved.Account, r.Model, nil, time.Now())
	for range 2 {
		_, err := m.Run(context.Background(), r, nil)
		requireNativeError(t, err, "native_account_rate_limited")
		if err.(*NativeError).RetryAfter < 55 || resumes != 0 {
			t.Fatal("limited pinned conversation contacted upstream")
		}
	}
	if retained, err := repository.LoadNativeContinuation(context.Background(), r.Owner, r.ResumeID, ""); err != nil || retained == nil {
		t.Fatalf("local 429 consumed saved continuation: %v", err)
	}
	m.quotas.mu.Lock()
	m.quotas.entries[saved.Account].limits["all"] = repository.AccountRateLimit{Scope: "all", Until: time.Now().Add(-time.Second), Source: "fallback"}
	m.quotas.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go backends["account-0"].send(t, finalEvents...)
	out, err := m.Run(ctx, r, nil)
	if err != nil || out.SessionID != saved.SessionID || resumes != 1 || backends["account-0"].parents[0] != saved.ParentID {
		t.Fatalf("recovery lost original conversation: %+v %v", out, err)
	}
}

func TestNative429ExcludesAccountBeforeSubsequentRequests(t *testing.T) {
	m, backends := nativeFixture(t, 2)
	before, _ := yaml.Marshal(config.Get())
	_ = config.ConfigurePersistence([]byte("retry_count: 2\n"), nil)
	t.Cleanup(func() { _ = config.ConfigurePersistence(before, nil) })
	var attempts []string
	m.backend = func(_ context.Context, id, model string) (NativeBackend, error) {
		attempts = append(attempts, id)
		if id == "account-0" {
			return nil, &NativeError{Status: 429, Code: "upstream_rate_limited", Message: "fixture quota", quotaHints: []repository.AccountRateLimit{{Scope: "all", Until: time.Now().Add(6 * time.Hour), ObservedAt: time.Now(), Source: "official_reset"}}}
		}
		return backends[id], nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go backends["account-1"].send(t, finalEvents...)
	out, err := m.Run(ctx, nativeReq(), nil)
	if err != nil || out.Account != "account-1" || len(attempts) != 2 {
		t.Fatalf("safe failover failed: %+v %v %v", out, err, attempts)
	}
	accounts, _ := m.accounts(ctx)
	chosen, err := m.chooseAccount(accounts, nativeReq().Model, time.Now().Add(2*time.Minute))
	if err != nil || chosen != "account-1" {
		t.Fatal("limited account reselected after old 60-second cooldown")
	}
	_, err = m.chooseAccount(accounts[:1], nativeReq().Model, time.Now())
	requireNativeError(t, err, "native_quota_exceeded")
	if err.(*NativeError).RetryAfter < 21000 {
		t.Fatal("official reset was truncated")
	}
}

func BenchmarkAccountQuotaLookup(b *testing.B) {
	q := newAccountQuotaTracker()
	now := time.Now()
	a := repository.Account{Email: "bench"}
	q.observeLimit(a.Email, "claude-sonnet-test", nil, now)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		q.blocked(a, "claude-sonnet-test", now)
	}
}
func toolEvents(id string) []string {
	return []string{`{"type":"message_start","message":{"uuid":"parent-1"}}`, `{"type":"content_block_start","index":4,"content_block":{"type":"tool_use","id":"` + id + `","name":"echo","input":{}}}`, `{"type":"content_block_delta","index":4,"delta":{"type":"input_json_delta","partial_json":"{\"nested\":"}}`, `{"type":"content_block_delta","index":4,"delta":{"type":"input_json_delta","partial_json":"{\"value\":\"你好\"}}"}}`, `{"type":"content_block_stop","index":4}`}
}

var finalEvents = []string{`{"type":"content_block_start","index":5,"content_block":{"type":"tool_result"}}`, `{"type":"content_block_stop","index":5}`, `{"type":"content_block_start","index":6,"content_block":{"type":"text","text":""}}`, `{"type":"content_block_delta","index":6,"delta":{"type":"text_delta","text":"done"}}`, `{"type":"content_block_stop","index":6}`, `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`, `{"type":"message_stop"}`}

func TestNativeRoundTripPinsAccountAndResumesStream(t *testing.T) {
	m, backends := nativeFixture(t, 2)
	f := backends["account-0"]
	go f.send(t, toolEvents("tool-1")...)
	r := nativeReq()
	var events []NativeEvent
	first, err := m.Run(context.Background(), r, func(e NativeEvent) { events = append(events, e) })
	if err != nil {
		t.Fatal(err)
	}
	if first.StopReason != "tool_use" || len(first.Blocks) != 1 || string(first.Blocks[0].Input) != `{"nested":{"value":"你好"}}` {
		t.Fatalf("unexpected turn: %+v", first)
	}
	if events[0].Type != "ready" || events[1].Index != 0 {
		t.Fatalf("bad stream events: %+v", events)
	}
	r.Results = []NativeResult{{ID: "tool-1", Content: []map[string]any{{"type": "image", "source": map[string]string{"type": "base64", "data": "test"}}}, IsError: true}}
	go f.send(t, finalEvents...)
	second, err := m.Run(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if second.SessionID != first.SessionID || second.Account != first.Account || second.Blocks[0].Text != "done" {
		t.Fatalf("continuation lost session: %+v", second)
	}
	if first.ConversationID != "fixture-conversation" || second.ConversationID != first.ConversationID {
		t.Fatal("diagnostic conversation correlation lost")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.opens != 1 || len(f.results) != 1 || !f.results[0].IsError {
		t.Fatalf("transport calls: opens=%d results=%v", f.opens, f.results)
	}
	if strings.Contains(f.requests[0].Text, "input_schema") {
		t.Fatal("tool schema was injected into prompt")
	}
}

func TestNativeQuotaWhileWaitingForToolResult(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	f := backends["account-0"]
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	r := nativeReq()
	go f.send(t, toolEvents("pending-result")...)
	first, err := m.Run(ctx, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	s := m.sessions[first.SessionID]
	m.mu.Unlock()
	s.mu.Lock()
	done := s.readerDone
	s.mu.Unlock()
	go func() {
		f.send(t, `{"type":"message_delta","delta":{"stop_reason":"usage_limit"}}`, `{"type":"message_stop"}`)
		f.mu.Lock()
		f.writer.Close()
		f.mu.Unlock()
	}()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("upstream stream did not close")
	}
	r.Results = []NativeResult{{ID: "pending-result", Content: "client finished"}}
	out, err := m.Run(ctx, r, nil)
	requireNativeError(t, err, "native_session_failed")
	if !err.(*NativeError).NoRetry || out.StopReason != "usage_limit" || out.SessionID != first.SessionID || m.Status(nil).ActiveCompletions != 0 {
		t.Fatalf("closed stream lost its quota diagnosis: %+v %v", out, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.results) != 0 {
		t.Fatal("submitted a receipt to an already closed completion")
	}
}

func requireNativeError(t *testing.T, err error, code string) {
	t.Helper()
	var ne *NativeError
	if !errors.As(err, &ne) || ne.Code != code {
		t.Fatalf("want %s got %v", code, err)
	}
}

func TestNativeNewSessionsRotateEqualLoadAccounts(t *testing.T) {
	m, _ := nativeFixture(t, 3)
	counts := map[string]int{}
	// Complete/cancel each slot before the next request: least-busy alone
	// would pick account-0 on every request and exhaust it prematurely.
	for range 12 {
		s, err := m.locate(context.Background(), nativeReq())
		if err != nil {
			t.Fatal(err)
		}
		counts[s.account]++
		s.mu.Lock()
		m.drop(s)
		s.mu.Unlock()
	}
	for i := range 3 {
		if got := counts[fmt.Sprintf("account-%d", i)]; got != 4 {
			t.Fatalf("uneven dispatch: %v", counts)
		}
	}
	accounts, _ := m.accounts(context.Background())
	m.quotas.observeLimit("account-1", nativeReq().Model, nil, time.Now())
	m.mu.Lock()
	defer m.mu.Unlock()
	m.busy["account-0"] = 1
	for range 3 {
		chosen, err := m.chooseAccount(accounts, nativeReq().Model, time.Now())
		if err != nil || chosen != "account-2" {
			t.Fatalf("rotation overrode quota or least-load priority: %s %v", chosen, err)
		}
	}
}

func TestNativeToolDiscoveryDoesNotBlockResults(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	f := backends["account-0"]
	r := nativeReq()
	go f.send(t, toolEvents("discovery-call")...)
	first, err := m.Run(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	old := r.Tools[0]
	updated := map[string]any{"name": "echo", "input_schema": old["input_schema"], "description": "updated description", "cache_control": map[string]any{"type": "ephemeral"}, "eager_input_streaming": true}
	r.Tools = []map[string]any{{"name": "new_mcp_tool", "input_schema": map[string]any{"type": "object"}}, updated}
	r.Results = []NativeResult{{ID: "discovery-call", Content: "written"}}
	go f.send(t, finalEvents...)
	second, err := m.Run(context.Background(), r, nil)
	if err != nil || second.SessionID != first.SessionID {
		t.Fatalf("discovery broke continuation: %+v %v", second, err)
	}
	f.mu.Lock()
	if f.opens != 1 || len(f.results) != 1 {
		t.Fatalf("replayed completion/result: %d %d", f.opens, len(f.results))
	}
	f.writer = nil
	f.mu.Unlock()
	r.Tools, r.Results = nil, nil
	r.HistoryID = "discovery-call"
	r.Text = "next user message"
	go f.send(t, finalEvents...)
	_, err = m.Run(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.opens != 2 || len(f.requests[0].Tools) != 1 || len(f.requests[1].Tools) != 2 || f.parents[1] != "parent-1" {
		t.Fatalf("new schemas were not applied at the completion boundary: %+v", f.requests)
	}
}

func TestNativeToolRemovalOnlyAtCompletionBoundary(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	f := backends["account-0"]
	r := nativeReq()
	go f.send(t, toolEvents("clear-call")...)
	first, err := m.Run(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Results = []NativeResult{{ID: "clear-call", Content: "ok"}}
	r.ToolsProvided = true
	r.Tools = []map[string]any{}
	_, err = m.Run(context.Background(), r, nil)
	requireNativeError(t, err, "native_session_mismatch")
	r.Tools = nativeReq().Tools
	go f.send(t, finalEvents...)
	if _, err = m.Run(context.Background(), r, nil); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.writer = nil
	f.mu.Unlock()
	r.ResumeID = first.SessionID
	r.Results = nil
	r.Tools = []map[string]any{}
	r.System = "new system for this completion"
	r.Text = "continue without tools"
	go f.send(t, finalEvents...)
	if _, err = m.Run(context.Background(), r, nil); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.requests[1].Tools) != 0 || f.requests[1].System != r.System {
		t.Fatal("boundary update lost")
	}
}

func TestNativeTurnDeadlineDoesNotExpirePendingToolStream(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	m.turnTimeout = 300 * time.Millisecond
	f := backends["account-0"]
	r := nativeReq()
	go f.send(t, toolEvents("slow-client")...)
	turn, err := m.Run(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(350 * time.Millisecond)
	s := m.sessions[turn.SessionID]
	if s.streamContext.Err() != nil {
		t.Fatal("API turn deadline killed tool stream")
	}
	if _, has := s.streamContext.Deadline(); has {
		t.Fatal("stream retains an absolute generation deadline")
	}
	r.Results = []NativeResult{{ID: "slow-client", Content: "ok"}}
	go f.send(t, finalEvents...)
	if _, err = m.Run(context.Background(), r, nil); err != nil {
		t.Fatal(err)
	}
}

func TestNativeStalledTurnClosesAndReleasesAccount(t *testing.T) {
	m, _ := nativeFixture(t, 1)
	m.turnTimeout = 20 * time.Millisecond
	_, err := m.Run(context.Background(), nativeReq(), nil)
	requireNativeError(t, err, "native_turn_timeout")
	if status := m.Status(nil); status.ActiveCompletions != 0 || status.Sessions != 0 {
		t.Fatalf("timeout leaked slot: %+v", status)
	}
}

func TestNativeTimeoutAfterToolReceiptCannotBeRetried(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	f := backends["account-0"]
	r := nativeReq()
	go f.send(t, toolEvents("timeout-receipt")...)
	first, err := m.Run(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.turnTimeout = 20 * time.Millisecond
	r.Results = []NativeResult{{ID: "timeout-receipt", Content: "tool already ran"}}
	for range 2 {
		out, err := m.Run(context.Background(), r, nil)
		requireNativeError(t, err, "native_session_failed")
		failure := err.(*NativeError)
		if failure.Status != 422 || !failure.NoRetry || failure.CauseCode != "native_turn_timeout" || failure.CauseStatus != 504 ||
			out.SessionID != first.SessionID || out.ConversationID != first.ConversationID || out.Account != first.Account {
			t.Fatalf("timeout lost terminal disposition/correlation: %+v %+v", failure, out)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.results) != 1 || f.opens != 1 || m.Status(nil).ActiveCompletions != 0 {
		t.Fatal("timeout repeated a receipt or leaked a completion")
	}
}

func TestNativeRejectsCrossTenantDuplicateAndChangedTools(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	f := backends["account-0"]
	go f.send(t, toolEvents("tool-1")...)
	r := nativeReq()
	first, err := m.Run(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Results = []NativeResult{{ID: "tool-1", Content: "ok"}}
	r.Owner = "tenant-b"
	_, err = m.Run(context.Background(), r, nil)
	requireNativeError(t, err, "native_session_lost")
	r.Owner = "tenant-a"
	r.Tools = []map[string]any{{"name": "other"}}
	_, err = m.Run(context.Background(), r, nil)
	requireNativeError(t, err, "native_session_mismatch")
	r.Tools = nil
	r.Results = append(r.Results, r.Results[0])
	_, err = m.Run(context.Background(), r, nil)
	requireNativeError(t, err, "native_result_mismatch")
	r.Results = r.Results[:1]
	go f.send(t, finalEvents...)
	_, err = m.Run(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.Run(context.Background(), r, nil)
	requireNativeError(t, err, "native_result_replayed")
	if err = m.Cancel("tenant-b", first.SessionID); err == nil {
		t.Fatal("cross-tenant cancel succeeded")
	}
}

func TestNativePoolIsolationAndExpiry(t *testing.T) {
	m, backends := nativeFixture(t, 2)
	m.maxPerAccount = 1
	go backends["account-0"].send(t, toolEvents("call-a")...)
	a, err := m.Run(context.Background(), nativeReq(), nil)
	if err != nil {
		t.Fatal(err)
	}
	go backends["account-1"].send(t, toolEvents("call-b")...)
	b, err := m.Run(context.Background(), nativeReq(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if a.Account == b.Account {
		t.Fatal("parallel sessions shared reserved account")
	}
	_, err = m.Run(context.Background(), nativeReq(), nil)
	requireNativeError(t, err, "native_accounts_busy")
	m.expire(time.Now().Add(m.toolTTL + time.Second))
	r := nativeReq()
	r.Results = []NativeResult{{ID: "call-a", Content: "late"}}
	_, err = m.Run(context.Background(), r, nil)
	requireNativeError(t, err, "native_session_failed")
	if !strings.Contains(err.Error(), "native_session_expired") {
		t.Fatal("expired session lost its diagnostic cause")
	}
}

func TestNativeSequentialToolsAndHistoryContinuation(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	f := backends["account-0"]
	r := nativeReq()
	go f.send(t, toolEvents("one")...)
	first, err := m.Run(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Results = []NativeResult{{ID: "one", Content: "first"}}
	go f.send(t, toolEvents("two")...)
	second, err := m.Run(context.Background(), r, nil)
	if err != nil || second.StopReason != "tool_use" {
		t.Fatalf("second tool: %+v %v", second, err)
	}
	r.Results = []NativeResult{{ID: "two", Content: "second"}}
	go f.send(t, finalEvents...)
	_, err = m.Run(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.writer = nil
	f.mu.Unlock()
	r.Results = nil
	r.HasToolHistory = true
	r.HistoryID = "two"
	r.Text = "next question"
	go f.send(t, `{"type":"message_start","message":{"uuid":"parent-2"}}`, `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"next"}}`, `{"type":"content_block_stop","index":0}`, `{"type":"message_stop"}`)
	third, err := m.Run(context.Background(), r, nil)
	if err != nil || third.SessionID != first.SessionID {
		t.Fatalf("third turn: %+v %v", third, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.opens != 2 || f.parents[1] != "parent-1" {
		t.Fatalf("did not use upstream parent: %v", f.parents)
	}
}

func TestNativeStreamFailureAndCancellation(t *testing.T) {
	for _, kind := range []string{"broken", "cancelled", "invalid-json", "unknown-tool"} {
		t.Run(kind, func(t *testing.T) {
			m, backends := nativeFixture(t, 1)
			f := backends["account-0"]
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			go func() {
				switch kind {
				case "broken":
					f.send(t, `{"type":"ping"}`)
					f.mu.Lock()
					f.writer.Close()
					f.mu.Unlock()
				case "invalid-json":
					f.send(t, `{broken`)
				case "unknown-tool":
					f.send(t, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"unknown","id":"x"}}`)
				}
			}()
			_, err := m.Run(ctx, nativeReq(), nil)
			if err == nil {
				t.Fatal("failure reported success")
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			if len(m.sessions) != 0 || len(m.busy) != 0 {
				t.Fatal("failed session leaked")
			}
		})
	}
}

func TestNativeSSEMultilineAndChunkBoundaries(t *testing.T) {
	body := ": comment\r\nevent: content_block_start\r\ndata: {\"type\":\"content_block_start\",\r\ndata: \"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"你好\"}}\r\n\r\n"
	packets := readNativeEvents(context.Background(), strings.NewReader(body))
	p := <-packets
	if p.err != nil || p.event.ContentBlock.Text != "你好" {
		t.Fatalf("bad multiline SSE: %+v", p)
	}
	data, _ := json.Marshal(p.event.ContentBlock)
	if !json.Valid(data) {
		t.Fatal("invalid block")
	}
}

type cancelledOpenNative struct{ *fakeNative }

func (f *cancelledOpenNative) Open(ctx context.Context, _ string, _ NativeRequest) (io.ReadCloser, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestNativeCancellationDuringOpenReleasesAccount(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	m.backend = func(context.Context, string, string) (NativeBackend, error) {
		return &cancelledOpenNative{backends["account-0"]}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := m.Run(ctx, nativeReq(), nil); done <- err }()
	select {
	case err := <-done:
		var ne *NativeError
		if !errors.As(err, &ne) || ne.Code != "request_cancelled" {
			t.Fatalf("expected cancellation: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("caller cancellation did not interrupt opening")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.sessions) != 0 || len(m.busy) != 0 {
		t.Fatal("cancelled connection kept the account reserved")
	}
}

func TestNativeSSERejectsOversizedMultilineEvent(t *testing.T) {
	body := strings.Repeat("data: "+strings.Repeat(" ", 4096)+"\n", 257)
	packets := readNativeEvents(context.Background(), strings.NewReader(body))
	if p := <-packets; p.err == nil {
		t.Fatal("unterminated oversized SSE event was accepted")
	}
}

func TestNativeRetriesOnlyBeforeOutput(t *testing.T) {
	before, _ := yaml.Marshal(config.Get())
	_ = config.ConfigurePersistence([]byte("retry_count: 2\n"), nil)
	t.Cleanup(func() { _ = config.ConfigurePersistence(before, nil) })
	m, backends := nativeFixture(t, 2)
	attempts := []string{}
	m.backend = func(_ context.Context, id, model string) (NativeBackend, error) {
		attempts = append(attempts, id)
		if id == "account-0" {
			return nil, nativeError(502, "upstream_connection_error", "initial connection failed")
		}
		return backends[id], nil
	}
	go backends["account-1"].send(t, toolEvents("retry-call")...)
	turn, err := m.Run(context.Background(), nativeReq(), nil)
	if err != nil || turn.Account != "account-1" || len(attempts) != 2 {
		t.Fatalf("retry failed: %+v %v %v", turn, attempts, err)
	}
	// Failure after a tool is issued must not switch accounts or repeat it.
	f := backends["account-1"]
	f.mu.Lock()
	f.writer.Close()
	f.mu.Unlock()
	r := nativeReq()
	r.Results = []NativeResult{{ID: "retry-call", Content: "done"}}
	_, err = m.Run(context.Background(), r, nil)
	if err == nil || len(attempts) != 2 {
		t.Fatalf("tool continuation was retried: %v %v", attempts, err)
	}
}

func TestNativePoolDistinguishesSelectionFailures(t *testing.T) {
	m, _ := nativeFixture(t, 1)
	m.waitTimeout = 0
	accounts, _ := m.accounts(context.Background())
	base := accounts[0]
	now := time.Now()
	for _, tc := range []struct {
		name, code string
		status     int
		mutate     func(*repository.Account)
	}{
		{"valid", "", 0, func(*repository.Account) {}},
		{"missing credentials", "native_accounts_unusable", 503, func(a *repository.Account) { a.Cookies = nil }},
		{"missing model record", "native_models_unsynced", 503, func(a *repository.Account) { a.Models = nil }},
		{"different model", "native_model_unavailable", 404, func(a *repository.Account) { a.Models = []repository.AccountModel{{ID: "claude-haiku-test"}} }},
		{"model specific quota", "", 0, func(a *repository.Account) {
			a.UsageUpdatedAt = &now
			a.Usage = &repository.AccountUsage{Windows: map[string]repository.UsageWindow{"7d_opus": {Status: "exceeded_limit", Utilization: 1, ResetsAt: now.Add(time.Hour).Unix()}}}
		}},
		{"within limit", "", 0, func(a *repository.Account) {
			a.UsageUpdatedAt = &now
			a.Usage = &repository.AccountUsage{Windows: map[string]repository.UsageWindow{"5h": {Status: "within_limit", Utilization: 1, ResetsAt: now.Add(time.Hour).Unix()}}}
		}},
		{"fresh global quota", "native_quota_exceeded", 429, func(a *repository.Account) {
			a.UsageUpdatedAt = &now
			a.Usage = &repository.AccountUsage{Windows: map[string]repository.UsageWindow{"5h": {Status: "exceeded_limit", Utilization: 1, ResetsAt: now.Add(time.Hour).Unix()}}}
		}},
		{"old quota", "native_quota_exceeded", 429, func(a *repository.Account) {
			old := now.Add(-10 * time.Minute)
			a.UsageUpdatedAt = &old
			a.Usage = &repository.AccountUsage{Windows: map[string]repository.UsageWindow{"5h": {Status: "exceeded_limit", Utilization: 1, ResetsAt: now.Add(time.Hour).Unix()}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := base
			tc.mutate(&a)
			chosen, err := m.chooseAccount([]repository.Account{a}, nativeReq().Model, now)
			if tc.code == "" {
				if err != nil || chosen != a.Email {
					t.Fatalf("usable account rejected: %q %v", chosen, err)
				}
				return
			}
			requireNativeError(t, err, tc.code)
			ne := err.(*NativeError)
			if ne.Status != tc.status || ne.Details["total"] != 1 {
				t.Fatalf("missing diagnosis: %+v", ne)
			}
			if ne.Code == "native_quota_exceeded" && (ne.RetryAfter < 3590 || ne.RetryAfter > 3600) {
				t.Fatalf("incorrect official reset delay: %d", ne.RetryAfter)
			}
		})
	}
	_, err := m.chooseAccount(nil, nativeReq().Model, now)
	requireNativeError(t, err, "native_accounts_missing")
	m.cooldown[base.Email] = now.Add(time.Minute)
	_, err = m.chooseAccount(accounts, nativeReq().Model, now)
	requireNativeError(t, err, "native_accounts_cooling_down")
	if err.(*NativeError).RetryAfter != 60 {
		t.Fatal("cooldown retry hint is wrong")
	}
	m.accounts = func(context.Context) ([]repository.Account, error) { return nil, errors.New("db offline") }
	_, err = m.Run(context.Background(), nativeReq(), nil)
	requireNativeError(t, err, "native_database_unavailable")
}

func TestNativeCapacityWaitWakesWithoutDatabasePolling(t *testing.T) {
	m, _ := nativeFixture(t, 1)
	m.maxPerAccount = 1
	m.waitTimeout = time.Second
	first, err := m.locate(context.Background(), nativeReq())
	if err != nil {
		t.Fatal(err)
	}
	load := m.accounts
	loaded := make(chan struct{}, 2)
	m.accounts = func(ctx context.Context) ([]repository.Account, error) { loaded <- struct{}{}; return load(ctx) }
	result := make(chan error, 1)
	go func() { _, err := m.locate(context.Background(), nativeReq()); result <- err }()
	<-loaded
	select {
	case err := <-result:
		t.Fatalf("waiter returned before release: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	if err := m.Cancel(first.owner, first.id); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("slot release did not wake waiter")
	}
	if len(loaded) != 0 {
		t.Fatal("capacity wait polled the database")
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-loaded; cancel() }()
	_, err = m.locate(ctx, nativeReq())
	requireNativeError(t, err, "request_cancelled")
}

func TestNativeFinishedAndDisconnectedStreamsReleaseSlots(t *testing.T) {
	for _, broken := range []bool{false, true} {
		t.Run(fmt.Sprint("broken=", broken), func(t *testing.T) {
			m, backends := nativeFixture(t, 1)
			m.maxPerAccount = 1
			f := backends["account-0"]
			events := finalEvents
			if broken {
				events = toolEvents("disconnected-call")
			}
			go f.send(t, events...)
			turn, err := m.Run(context.Background(), nativeReq(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if broken {
				f.mu.Lock()
				f.writer.Close()
				f.mu.Unlock()
				m.mu.Lock()
				done := m.sessions[turn.SessionID].readerDone
				m.mu.Unlock()
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Fatal("reader not finished")
				}
			}
			status := m.Status(nil)
			if status.ActiveCompletions != 0 || status.WaitingTools != 0 {
				t.Fatalf("leaked completion slot: %+v", status)
			}
			if _, err := m.locate(context.Background(), nativeReq()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNativeKeepaliveCannotBlockDetectionOfClosedToolStream(t *testing.T) {
	text := strings.Repeat("event: ping\ndata: {\"type\":\"ping\"}\n\n", 100)
	done := make(chan struct{})
	packets := readNativeEvents(context.Background(), strings.NewReader(text), done)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("keepalives filled tool stream buffer")
	}
	if _, ok := <-packets; ok {
		t.Fatal("keepalive leaked into content buffer")
	}
}

func TestNativeStaleModelMetadataRefreshIsThrottled(t *testing.T) {
	m, _ := nativeFixture(t, 1)
	accounts, _ := m.accounts(context.Background())
	accounts[0].Models = nil
	m.accounts = func(context.Context) ([]repository.Account, error) { return accounts, nil }
	calls := 0
	m.refreshModels = func(context.Context, repository.Account) bool { calls++; return false }
	for i := 0; i < 2; i++ {
		_, err := m.locate(context.Background(), nativeReq())
		requireNativeError(t, err, "native_models_unsynced")
	}
	if calls != 1 {
		t.Fatalf("model refresh was not throttled: %d", calls)
	}
	m.lastRefresh = nil
	m.refreshModels = func(context.Context, repository.Account) bool {
		accounts[0].Models = []repository.AccountModel{{ID: nativeReq().Model}}
		return true
	}
	if _, err := m.locate(context.Background(), nativeReq()); err != nil {
		t.Fatalf("refreshed model was not used: %v", err)
	}
}

func TestNativeResumeAtSessionCapacityPreservesConversation(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	m.maxSessions = 1
	go backends["account-0"].send(t, finalEvents...)
	turn, err := m.Run(context.Background(), nativeReq(), nil)
	if err != nil {
		t.Fatal(err)
	}
	r := nativeReq()
	r.ResumeID = turn.SessionID
	s, err := m.locate(context.Background(), r)
	if err != nil || s.id != turn.SessionID {
		t.Fatalf("capacity eviction broke resume: %v", err)
	}
	// A new request may reclaim a completed idle session, but never a tool wait.
	newSession, err := m.locate(context.Background(), nativeReq())
	if err != nil || newSession.id == turn.SessionID {
		t.Fatalf("completed session not reclaimed: %v", err)
	}
}

func TestNativeInvalidNewSessionDoesNotLeakReservation(t *testing.T) {
	for _, kind := range []string{"continue", "container"} {
		t.Run(kind, func(t *testing.T) {
			m, _ := nativeFixture(t, 1)
			m.maxPerAccount = 1
			r := nativeReq()
			if kind == "continue" {
				r.Continue = true
			} else {
				r.ContainerID = "unknown"
			}
			for i := 0; i < 5; i++ {
				if _, err := m.Run(context.Background(), r, nil); err == nil {
					t.Fatal("invalid request accepted")
				}
			}
			status := m.Status(nil)
			if status.ActiveCompletions != 0 || status.Sessions != 0 {
				t.Fatalf("validation leaked capacity: %+v", status)
			}
		})
	}
}

func TestNativeOverageAndCurrentOverallStatusOverrideWindowCache(t *testing.T) {
	now := time.Now()
	account := repository.Account{UsageUpdatedAt: &now, Usage: &repository.AccountUsage{OverageInUse: true, Windows: map[string]repository.UsageWindow{"5h": {Status: "exceeded_limit", Utilization: 1, ResetsAt: now.Add(time.Hour).Unix()}}}}
	if !nativeQuotaReset(account, now).IsZero() {
		t.Fatal("paid overage was blocked by included quota")
	}
	account.Usage.OverageInUse = false
	account.Usage.Type = "within_limit"
	if !nativeQuotaReset(account, now).IsZero() {
		t.Fatal("overall within_limit was ignored")
	}
}

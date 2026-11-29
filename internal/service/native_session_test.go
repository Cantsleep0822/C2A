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
func (f *fakeNative) Close() { f.once.Do(func() { close(f.closed) }) }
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
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.opens != 1 || len(f.results) != 1 || !f.results[0].IsError {
		t.Fatalf("transport calls: opens=%d results=%v", f.opens, f.results)
	}
	if strings.Contains(f.requests[0].Text, "input_schema") {
		t.Fatal("tool schema was injected into prompt")
	}
}

func requireNativeError(t *testing.T, err error, code string) {
	t.Helper()
	var ne *NativeError
	if !errors.As(err, &ne) || ne.Code != code {
		t.Fatalf("want %s got %v", code, err)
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
	m.expire(time.Now().Add(m.ttl + time.Second))
	r := nativeReq()
	r.Results = []NativeResult{{ID: "call-a", Content: "late"}}
	_, err = m.Run(context.Background(), r, nil)
	requireNativeError(t, err, "native_session_lost")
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

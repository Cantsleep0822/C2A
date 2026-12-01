package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"claude2api/internal/repository"

	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/google/uuid"
)

func TestNativeTransportStopTargetsItsOwnCompletion(t *testing.T) {
	var ids []string
	var stops []string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("missing JSON body")
			w.WriteHeader(400)
			return
		}
		id, _ := body["completion_request_id"].(string)
		if _, err := uuid.Parse(id); err != nil {
			t.Error("missing completion correlation")
		}
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/organizations/org/chat_conversations/conv/completion":
			ids = append(ids, id)
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"type\":\"message_stop\"}\n\n")
		case "/api/organizations/org/chat_conversations/conv/stop_response":
			if r.Method != "POST" || r.URL.RawQuery != "" || len(body) != 1 {
				t.Error("unsafe unscoped stop")
			}
			stops = append(stops, id)
			io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	b := &claudeNativeBackend{baseURL: server.URL, client: NewClaudeAI("fixture", "", "fixture", "org"), conversation: "conv"}
	defer b.Close()
	if err := b.Abort(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		body, err := b.Open(context.Background(), "parent", nativeReq())
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, body)
		body.Close()
		if err = b.Abort(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ids) != 2 || len(stops) != 2 || ids[0] == ids[1] || ids[0] != stops[0] || ids[1] != stops[1] {
		t.Fatalf("wrong completion stopped: %v %v", ids, stops)
	}
}

func TestNativeTransportPreservesRetryAfter(t *testing.T) {
	for _, hint := range []string{"120", time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat)} {
		t.Run(hint, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", hint)
				w.WriteHeader(429)
			}))
			defer server.Close()
			client := NewClaudeAI("test-only", "", "test", "org")
			defer client.client.CloseIdleConnections()
			backend := &claudeNativeBackend{baseURL: server.URL, client: client, conversation: "conv"}
			_, err := backend.send(context.Background(), "completion", map[string]any{}, true, "POST")
			requireNativeError(t, err, "upstream_rate_limited")
			failure := err.(*NativeError)
			if failure.RetryAfter < 85 || failure.RetryAfter > 120 {
				t.Fatalf("upstream wait hint lost: %+v", failure)
			}
		})
	}
}

func TestQuotaResponseTimingFormats(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	end := now.Add(7 * 24 * time.Hour)
	for _, tc := range []struct {
		name, header, body string
		want               time.Time
	}{
		{"seconds", "120", `{}`, now.Add(120 * time.Second)},
		{"http-date", end.Format(http.TimeFormat), `{}`, end},
		{"json-reset", "", fmt.Sprintf(`{"error":{"type":"rate_limit_error","resetsAt":%d}}`, end.Unix()), end},
		{"nested-string", "", fmt.Sprintf(`{"error":{"message":"{\"resetsAt\":%d}"}}`, end.Unix()), end},
		{"iso", "", fmt.Sprintf(`{"error":{"details":{"resets_at":%q}}}`, end.Format(time.RFC3339)), end},
		{"milliseconds", "", fmt.Sprintf(`{"error":{"reset_at":%d}}`, end.UnixMilli()), end},
		{"missing", "", `{"error":{"type":"rate_limit_error","message":"secret ignored"}}`, time.Time{}},
		{"expired", "", fmt.Sprintf(`{"resetsAt":%d}`, now.Add(-time.Second).Unix()), time.Time{}},
		{"invalid", "-1", `{"resetsAt":"never"}`, time.Time{}},
		{"unknown-scope", "", fmt.Sprintf(`{"scope":"unrelated-feature","resetsAt":%d}`, end.Unix()), time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hints := responseQuotaHints(tc.header, []byte(tc.body), now)
			var got time.Time
			for _, h := range hints {
				if h.Until.After(got) {
					got = h.Until
				}
			}
			if !got.Equal(tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
	usage := parseAccountUsage([]byte(fmt.Sprintf(`{"five_hour":{"utilization":100,"resets_at":%q},"seven_day":null,"seven_day_opus":{"utilization":101,"resets_at":%q}}`, end.Format(time.RFC3339), end.Format(time.RFC3339))), now)
	if usage == nil || usage.Windows["5h"].Utilization != 1 || len(usageLimits(usage, now, now)) != 2 {
		t.Fatalf("usage endpoint units lost: %+v", usage)
	}
	if parseAccountUsage([]byte(`{"five_hour":null,"message_limit":null,"limits":[]}`), now) != nil {
		t.Fatal("null Free-plan usage fabricated recovery")
	}
	single := parseMessageLimit([]byte(fmt.Sprintf(`{"type":"exceeded_limit","resetsAt":%d}`, end.Unix())), now)
	if limits := usageLimits(single, now, now); len(limits) != 1 || limits[0].Until != end {
		t.Fatal("single-window message_limit reset lost")
	}
}

// Sanitized metadata from the Free account's actual 2026-12-01 HTTP 429.
// The official UI reads error.details.message_limit, also encoded in message.
func freeQuotaSnapshot(reset time.Time) string {
	return fmt.Sprintf(`{"type":"exceeded_limit","resetsAt":%d,"remaining":null,"perModelLimit":false,"representativeClaim":"five_hour","overageDisabledReason":"overage_not_provisioned","overageInUse":false,"windows":{"5h":{"status":"exceeded_limit","resets_at":%d,"utilization":1.01,"surpassed_threshold":1.0},"7d":{"status":"within_limit","resets_at":%d,"utilization":0.17}},"resolved":{"status":"exceeded","limit":{"kind":"session","group":"session","percent":100,"severity":"critical","resets_at":%q,"scope":null,"is_active":true},"spend":null,"disabled_reason":"overage_not_provisioned"}}`, reset.Unix(), reset.Unix(), reset.Add(3*24*time.Hour).Unix(), reset.Format(time.RFC3339))
}

func TestFreeQuotaHTTPResponseStopsDispatchAndUpdatesPublicView(t *testing.T) {
	reset := time.Now().UTC().Truncate(time.Second).Add(4 * time.Hour)
	snapshot := freeQuotaSnapshot(reset)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(429)
		fmt.Fprintf(w, `{"type":"error","error":{"type":"rate_limit_error","message":%q,"details":{"message_limit":%s}}}`, snapshot, snapshot)
	}))
	defer server.Close()
	m, _ := nativeFixture(t, 1)
	m.backend = func(context.Context, string, string) (NativeBackend, error) {
		return &claudeNativeBackend{baseURL: server.URL, client: NewClaudeAI("fixture", "", "account-0", "org"), conversation: "conv"}, nil
	}
	_, err := m.Run(context.Background(), nativeReq(), nil)
	requireNativeError(t, err, "upstream_rate_limited")
	accounts, _ := m.accounts(context.Background())
	view := m.quotas.publicView(&accounts[0], time.Now())
	if view.Status != "limited" || view.CredentialStatus != "active" || len(view.RateLimits) != 1 || !view.RateLimits[0].Until.Equal(reset) || view.Usage.Windows["5h"].Utilization != 1.01 {
		t.Fatalf("429 did not reach the public view immediately: %+v", view)
	}
	if err.(*NativeError).RetryAfter < 14390 || !strings.Contains(err.Error(), reset.Format(time.RFC3339)) {
		t.Fatalf("official recovery time lost: %v", err)
	}
	for range 2 {
		_, err = m.Run(context.Background(), nativeReq(), nil)
		requireNativeError(t, err, "native_quota_exceeded")
	}
	if requests.Load() != 1 || m.quotas.entries["account-0"].refresh {
		t.Fatal("known official deadline caused extra upstream work")
	}
	if m.quotas.publicView(&accounts[0], reset).Status != "active" {
		t.Fatal("account did not recover at the official deadline")
	}
}

func TestQuotaResolvedSchemaAndModelSummary(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	end := now.Add(4 * time.Hour)
	for _, body := range []string{
		fmt.Sprintf(`{"error":{"details":{"message_limit":{"type":"exceeded_limit","resolved":{"status":"exceeded","limit":{"kind":"session","percent":100,"resets_at":%q,"scope":null,"is_active":true}}}}}}`, end.Format(time.RFC3339)),
		fmt.Sprintf(`{"error":{"message":"{\"type\":\"exceeded_limit\",\"reset\":%d}"}}`, end.Unix()),
	} {
		usage := responseAccountUsage([]byte(body), now)
		if limits := usageLimits(usage, now, now); len(limits) != 1 || !limits[0].Until.Equal(end) {
			t.Fatalf("structured official reset was ignored: %+v", limits)
		}
	}
	body := fmt.Sprintf(`{"type":"exceeded_limit","perModelLimit":true,"resetsAt":%d,"representativeClaim":"seven_day_opus","windows":{"7d_opus":{"status":"exceeded_limit","resets_at":%d}}}`, end.Unix(), end.Unix())
	for _, limit := range responseQuotaHints("", []byte(body), now) {
		if limit.Scope != "opus" {
			t.Fatal("representative model reset blocked all models")
		}
	}
	body = fmt.Sprintf(`{"type":"exceeded_limit","resetsAt":%d,"representativeClaim":"concurrents"}`, end.Unix())
	if len(responseQuotaHints("", []byte(body), now)) != 0 {
		t.Fatal("concurrency reset became a five-hour quota")
	}
	usage := parseAccountUsage([]byte(fmt.Sprintf(`{"five_hour":null,"limits":[{"kind":"session","percent":100,"resets_at":%q,"is_active":true,"scope":null}]}`, end.Format(time.RFC3339))), now)
	if usage == nil || usage.Windows["5h"].ResetsAt != end.Unix() {
		t.Fatal("resolved usage list lost the official deadline")
	}
}

func TestNativeSSEObservesQuotaWhileToolWaits(t *testing.T) {
	q := newAccountQuotaTracker()
	now := time.Now().UTC().Truncate(time.Second)
	data := fmt.Sprintf("data: {\"type\":\"message_limit\",\"message_limit\":{\"windows\":{\"5h\":{\"status\":\"exceeded_limit\",\"resets_at\":%d,\"utilization\":1}}}}\n\n", now.Add(time.Hour).Unix())
	done := make(chan struct{})
	packets := readNativeEventsObserved(context.Background(), strings.NewReader(data), done, func(e nativeWireEvent) {
		var usage repository.AccountUsage
		if json.Unmarshal(e.MessageLimit, &usage) == nil {
			q.observeUsage("sse-fixture", &usage, time.Now())
		}
	})
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("quota event waited for a tool consumer")
	}
	if _, ok := <-packets; ok {
		t.Fatal("quota metadata filled bounded content queue")
	}
	if q.blocked(repository.Account{Email: "sse-fixture"}, "claude-sonnet-test", now).IsZero() {
		t.Fatal("reader did not suspend account immediately")
	}
}

func TestNativeCloseOnlyDeletesWhenConfiguredAndDoesNotRetry(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		var calls int
		var mu sync.Mutex
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			mu.Unlock()
			if r.Method != "DELETE" || r.URL.Path != "/api/organizations/org/chat_conversations/conv" {
				t.Error("wrong conversation deletion")
			}
			w.WriteHeader(503)
		}))
		b := &claudeNativeBackend{baseURL: server.URL, client: NewClaudeAI("fixture", "", "fixture", "org"), conversation: "conv", deleteChat: enabled}
		b.Close()
		server.Close()
		want := 0
		if enabled {
			want = 1
		}
		mu.Lock()
		if calls != want {
			t.Errorf("unexpected delete count: %d", calls)
		}
		mu.Unlock()
	}
}

func TestNativeTransportUpdatesToolSettingsAtCompletionBoundary(t *testing.T) {
	t.Setenv("CLAUDE_WEB_TOOL_OVERRIDES", `{"web_search":{"type":"web_search_v0","settings":{"search_options":{"mode":"test"}}}}`)
	var mu sync.Mutex
	var settings []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		if r.Method == http.MethodPut {
			mu.Lock()
			settings = append(settings, payload["settings"].(map[string]any))
			mu.Unlock()
			io.WriteString(w, `{}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"message_stop\"}\n\n")
	}))
	defer server.Close()
	b := &claudeNativeBackend{baseURL: server.URL, client: newClaudeAI("fixture", "", "fixture", 0, "org"), conversation: "fixture"}
	defer b.Close()
	for _, enabled := range []bool{true, true, false, false, true} {
		r := nativeReq()
		if enabled {
			r.Tools = append(r.Tools, map[string]any{"type": "web_search_20250305", "name": "web_search"})
		}
		body, err := b.Open(context.Background(), "parent", r)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, body)
		body.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	if len(settings) != 3 || settings[0]["enabled_web_search"] != true || settings[1]["enabled_web_search"] != false || settings[2]["enabled_web_search"] != true {
		t.Fatalf("settings leaked across completion boundaries: %+v", settings)
	}
}

// Exercise the actual HTTP transport, including keeping completion open while
// POSTing a tool result through the same authenticated client.
func TestNativeTransportStructuredRoundTrip(t *testing.T) {
	resultArrived := make(chan struct{})
	var once sync.Once
	var payloadsMu sync.Mutex
	payloads := map[string]map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		action := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		payloadsMu.Lock()
		payloads[action] = body
		payloadsMu.Unlock()
		if action == "completion" {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"type\":\"ping\"}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-resultArrived:
				io.WriteString(w, "data: {\"type\":\"message_stop\"}\n\n")
			case <-r.Context().Done():
			}
		} else if action == "tool_result" {
			once.Do(func() { close(resultArrived) })
			w.WriteHeader(200)
			io.WriteString(w, `{}`)
		} else {
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	b := &claudeNativeBackend{baseURL: server.URL, client: NewClaudeAI("test-only", "", "test", "org"), conversation: "conversation"}
	defer b.Close()
	r := nativeReq()
	r.System = "user instructions"
	body, err := b.Open(context.Background(), "", r)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if err = b.Submit(context.Background(), NativeResult{ID: "original-id", Content: "result", IsError: true}); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(body)
	if err != nil || !strings.Contains(string(data), "message_stop") {
		t.Fatalf("did not resume stream: %s %v", data, err)
	}
	payloadsMu.Lock()
	defer payloadsMu.Unlock()
	if !sameJSON(payloads["completion"]["tools"], r.Tools) {
		t.Fatal("tool schema altered")
	}
	if strings.Contains(payloads["completion"]["prompt"].(string), "input_schema") {
		t.Fatal("schema was put in text")
	}
	if prompt := payloads["completion"]["prompt"].(string); !strings.Contains(prompt, r.System) || !strings.Contains(prompt, r.Text) {
		t.Fatal("request instructions or user message absent from initial completion")
	}
	if payloads["tool_result"]["tool_use_id"] != "original-id" || payloads["tool_result"]["is_error"] != true {
		t.Fatalf("result changed: %v", payloads["tool_result"])
	}
	styles := payloads["completion"]["personalized_styles"].([]any)
	style := styles[0].(map[string]any)["prompt"].(string)
	if !strings.Contains(style, r.System) || strings.Contains(style, "input_schema") || strings.Contains(style, "<tool_call") {
		t.Fatal("system instructions lost or tool schemas were put in text")
	}
	if len(payloads["completion"]["attachments"].([]any)) != 0 {
		t.Fatal("system instructions must not create a downloadable context attachment")
	}
}

func TestNativeTransportVerifiesEmptyToolContinuationStopReason(t *testing.T) {
	for _, tc := range []struct {
		name, assistantStop, code, stop string
		status                          int
	}{
		{"matching_quota", "usage_limit", "upstream_rate_limited", "usage_limit", 429},
		{"unrelated_quota", "end_turn", "native_empty_response", "stop_sequence", 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resultArrived := make(chan struct{})
			reset := time.Now().UTC().Truncate(time.Second).Add(4 * time.Hour)
			var opens, receipts, reads atomic.Int32
			const conversation = "/api/organizations/org/chat_conversations/conversation"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case conversation + "/completion":
					opens.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					for _, event := range toolEvents("quota-tool") {
						fmt.Fprintf(w, "data: %s\n\n", event)
					}
					w.(http.Flusher).Flush()
					select {
					case <-resultArrived:
						fmt.Fprint(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"stop_sequence\",\"stop_sequence\":null}}\n\n"+
							"data: {\"type\":\"message_stop\"}\n\n")
					case <-r.Context().Done():
					}
				case conversation + "/tool_result":
					var result NativeResult
					if err := json.NewDecoder(r.Body).Decode(&result); err != nil || result.ID != "quota-tool" || result.Type != "tool_result" {
						t.Errorf("bad structured receipt: %+v %v", result, err)
					}
					if receipts.Add(1) == 1 {
						close(resultArrived)
					}
					w.WriteHeader(http.StatusOK)
				case conversation:
					reads.Add(1)
					if r.Method != http.MethodGet || r.URL.Query().Get("rendering_mode") != "messages" {
						t.Errorf("unexpected snapshot operation: %s %s", r.Method, r.URL)
					}
					fmt.Fprintf(w, `{"message_limit":%s,"chat_messages":[{"uuid":"older","sender":"assistant","stop_reason":"usage_limit"},{"uuid":"parent-1","sender":"assistant","stop_reason":%q}]}`, freeQuotaSnapshot(reset), tc.assistantStop)
				default:
					t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			m, _ := nativeFixture(t, 1)
			m.backend = func(context.Context, string, string) (NativeBackend, error) {
				return &claudeNativeBackend{baseURL: server.URL, client: NewClaudeAI("test-only", "", "account-0", "org"), conversation: "conversation"}, nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			r := nativeReq()
			first, err := m.Run(ctx, r, nil)
			if err != nil || first.StopReason != "tool_use" || first.Blocks[0].ID != "quota-tool" {
				t.Fatalf("tool ID lost: %+v %v", first, err)
			}
			r.Results = []NativeResult{{ID: "quota-tool", Content: "tool completed"}}
			for range 2 {
				out, err := m.Run(ctx, r, nil)
				requireNativeError(t, err, "native_session_failed")
				var ne *NativeError
				if !errors.As(err, &ne) || !ne.NoRetry || ne.Status != 422 || ne.CauseStatus != tc.status || ne.CauseCode != tc.code || out.StopReason != tc.stop ||
					out.SessionID != first.SessionID || out.Account != first.Account || out.ConversationID != first.ConversationID {
					t.Fatalf("wrong failure or correlation: %+v %+v", ne, out)
				}
				if ne.RetryAfter != 0 || (tc.status == 429 && !strings.Contains(ne.Message, reset.Format(time.RFC3339))) {
					t.Fatal("saved conversation quota reset lost")
				}
			}
			r.Owner = "other-owner"
			_, err = m.Run(ctx, r, nil)
			requireNativeError(t, err, "native_session_lost")
			if opens.Load() != 1 || receipts.Load() != 1 || reads.Load() != 1 || m.Status(nil).ActiveCompletions != 0 {
				t.Fatalf("duplicated work or leaked slot: opens=%d receipts=%d reads=%d", opens.Load(), receipts.Load(), reads.Load())
			}
		})
	}
}

func TestUpstreamHeaderTimeoutDistinguishesClientCancellation(t *testing.T) {
	previous := upstreamHeaderTimeout
	upstreamHeaderTimeout = 50 * time.Millisecond
	t.Cleanup(func() { upstreamHeaderTimeout = previous })
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)
	client := NewClaudeAI("test-only", "", "test", "org")
	defer client.client.CloseIdleConnections()
	for _, want := range []error{context.DeadlineExceeded, context.Canceled} {
		ctx, cancel := context.WithCancel(context.Background())
		if want == context.Canceled {
			cancel()
		}
		req, err := fhttp.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		resp, err := doUpstream(client.client, req)
		cancel()
		if resp != nil {
			resp.Body.Close()
		}
		if !errors.Is(err, want) {
			t.Fatalf("want %v, got %v", want, err)
		}
	}
}

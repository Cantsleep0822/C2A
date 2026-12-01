package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/middleware"
	"claude2api/internal/repository"
	"claude2api/internal/service"
	"github.com/gin-gonic/gin"
	"gopkg.in/yaml.v3"
)

func mirrorQuotaFixture(t *testing.T) (*gin.Engine, func(string, string, string) *httptest.ResponseRecorder) {
	t.Helper()
	t.Setenv("TURSO_DATABASE_URL", "")
	t.Setenv("DATA_DIR", t.TempDir())
	before, _ := yaml.Marshal(config.Get())
	settings := config.Get()
	settings.AdminPassword, settings.DetailedAPILog = "mirror-admission-fixture", true
	data, _ := yaml.Marshal(settings)
	if err := config.ConfigurePersistence(data, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = config.ConfigurePersistence(before, nil) })
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.CloseDB() })
	router := gin.New()
	router.Use(middleware.APIAudit())
	router.GET("/pool/api/list", PoolList)
	router.GET("/pool/api/select", PoolSelect)
	router.NoRoute(ServeMainProxy)
	return router, func(email, path, body string) *httptest.ResponseRecorder {
		method := http.MethodPost
		if body == "" {
			method = http.MethodGet
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		r.Header.Set("Accept", "application/json")
		r.AddCookie(&http.Cookie{Name: middleware.AuthCookieName, Value: settings.AdminPassword})
		r.AddCookie(&http.Cookie{Name: "pool_acct", Value: url.QueryEscape(email)})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
}

func TestMirrorAdmissionUsesQuotaWithoutBlockingReadsOrReceipts(t *testing.T) {
	_, request := mirrorQuotaFixture(t)
	old := newProxy
	newProxy = buildReverseProxy()
	t.Cleanup(func() { newProxy = old })
	calls := 0
	newProxy.Transport = mirrorRoundTripper(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
	})
	now := time.Now().UTC()
	const chat = "/api/organizations/org/chat_conversations/74aa6184-246c-438c-8646-99d83f742a23"
	for _, tc := range []struct {
		name, scope, path, body string
		delta                   time.Duration
		status                  int
	}{
		{"global", "all", chat + "/completion", `{"model":"claude-sonnet-test","prompt":"private-prompt"}`, time.Hour, 429},
		{"live observation", "all", chat + "/completion", `{"model":"claude-sonnet-test","prompt":"private-prompt"}`, time.Hour, 429},
		{"model scope", "sonnet", chat + "/completion", `{"model":"claude-sonnet-test","prompt":"private-prompt"}`, time.Hour, 429},
		{"other model", "sonnet", chat + "/completion", `{"model":"claude-haiku-test","prompt":"private-prompt"}`, time.Hour, 200},
		{"unknown model", "sonnet", chat + "/completion", `{"prompt":"private-prompt"}`, time.Hour, 429},
		{"new prompt shape", "all", chat + "/completion", `{"prompt":[],"model":"claude-sonnet-test"}`, time.Hour, 429},
		{"history read", "all", chat, "", time.Hour, 200},
		{"receipt", "all", chat + "/tool_result", `{"tool_use_id":"pending","content":"already executed"}`, time.Hour, 200},
		{"stop", "all", chat + "/stop_response", `{"completion_request_id":"own-generation"}`, time.Hour, 200},
		{"reset", "all", chat + "/completion", `{"model":"claude-sonnet-test","prompt":"private-prompt"}`, -time.Second, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := repository.Account{Email: tc.name + "@admission.test", Status: "active", Cookies: map[string]string{"sessionKey": "private-credential"}, QuotaUpdatedAt: &now,
				Quota: &repository.AccountQuota{Limits: map[string]repository.AccountRateLimit{tc.scope: {Scope: tc.scope, Until: now.Add(tc.delta), ObservedAt: now, Source: "official_reset"}}}}
			if tc.name == "live observation" {
				a.Quota, a.QuotaUpdatedAt = nil, nil
				service.RecordAccountRateLimit(a.Email, "claude-sonnet-test", "3600", nil)
			}
			if err := repository.UpsertAccount(&a); err != nil {
				t.Fatal(err)
			}
			beforeCalls := calls
			w := request(a.Email, tc.path, tc.body)
			if w.Code != tc.status {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
			if tc.status == 429 {
				if calls != beforeCalls || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), `"type":"rate_limit_error"`) {
					t.Fatal("known quota reached upstream or lost retry advice")
				}
				logs := repository.ListAPILogs(1, 0)
				if len(logs) != 1 || logs[0].Source != "mirror" || logs[0].Account != a.Email || !strings.Contains(logs[0].Error, "no upstream request was sent") {
					t.Fatalf("missing local admission diagnosis: %+v", logs)
				}
				entry, _ := repository.GetAPILog(logs[0].ID)
				if strings.Contains(entry.Response, "private-") || strings.Contains(entry.Response, "upstream_status") {
					t.Fatal("admission log leaked values or falsely claimed an upstream request")
				}
			} else if calls != beforeCalls+1 {
				t.Fatal("eligible request was not forwarded exactly once")
			}
		})
	}
}

func TestMirrorValidationLogsSafeDiagnosisAndPreservesRequest(t *testing.T) {
	_, request := mirrorQuotaFixture(t)
	a := repository.Account{Email: "mirror-validation@test.example", Status: "active", Cookies: map[string]string{"sessionKey": "private-credential"}}
	if err := repository.UpsertAccount(&a); err != nil {
		t.Fatal(err)
	}
	old := newProxy
	newProxy = buildReverseProxy()
	t.Cleanup(func() { newProxy = old })
	const body = `{"model":"claude-sonnet-test","prompt":[{"text":"private-prompt"}],"tools":[]}`
	const upstream = `{"error":{"type":"invalid_request_error","details":[{"loc":["body","prompt"],"type":"string_type","input":"private-prompt","msg":"private-validation-prose"}]}}`
	calls := 0
	newProxy.Transport = mirrorRoundTripper(func(r *http.Request) (*http.Response, error) {
		calls++
		data, _ := io.ReadAll(r.Body)
		if string(data) != body {
			t.Fatal("mirror changed the request before upstream validation")
		}
		return &http.Response{StatusCode: 400, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(upstream)), Request: r}, nil
	})
	w := request(a.Email, "/api/organizations/org/chat_conversations/74aa6184-246c-438c-8646-99d83f742a23/completion", body)
	if calls != 1 || w.Code != 400 || w.Body.String() != upstream {
		t.Fatalf("validation response was changed or retried: calls=%d, status=%d", calls, w.Code)
	}
	logs := repository.ListAPILogs(1, 0)
	if len(logs) != 1 || logs[0].Model != "claude-sonnet-test" || !strings.Contains(logs[0].Error, "body.prompt:string_type") {
		t.Fatalf("missing validation diagnosis: %+v", logs)
	}
	entry, _ := repository.GetAPILog(logs[0].ID)
	if !strings.Contains(entry.Response, `"prompt":"array"`) || strings.Contains(entry.Response+entry.Error+string(entry.Request), "private-") {
		t.Fatal("diagnostic log lost shape or retained private values")
	}
}

func TestPoolListAndRandomSelectionUseCurrentQuota(t *testing.T) {
	_, request := mirrorQuotaFixture(t)
	limited := repository.Account{Email: "pool-cached-limit@test.example", Status: "active", Cookies: map[string]string{"sessionKey": "fixture"}}
	ready := repository.Account{Email: "pool-ready@test.example", Status: "active", Cookies: map[string]string{"sessionKey": "fixture"}}
	for _, a := range []*repository.Account{&limited, &ready} {
		if err := repository.UpsertAccount(a); err != nil {
			t.Fatal(err)
		}
	}
	// Deliberately not flushed: the selection API must see the in-memory 429.
	service.RecordAccountRateLimit(limited.Email, "claude-sonnet-test", "3600", nil)
	list := request("", "/pool/api/list", "")
	var view struct {
		Accounts []service.PublicAccount `json:"accounts"`
	}
	if json.Unmarshal(list.Body.Bytes(), &view) != nil || len(view.Accounts) != 2 || view.Accounts[0].Status != "limited" || len(view.Accounts[0].RateLimits) != 1 {
		t.Fatalf("pool hid live quota: %s", list.Body.String())
	}
	w := request("", "/pool/api/select", "")
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == "pool_acct" && cookie.Value != url.QueryEscape(ready.Email) {
			t.Fatal("random selection chose a blocked account")
		}
	}
	service.RecordAccountRateLimit(ready.Email, "claude-sonnet-test", "1800", nil)
	w = request("", "/pool/api/select", "")
	if w.Code != 429 || w.Header().Get("Retry-After") == "" || len(w.Result().Cookies()) != 0 {
		t.Fatal("exhausted pool changed selection or hid retry timing")
	}
	w = request("", "/pool/api/select?email="+url.QueryEscape(limited.Email)+"&conversation=74aa6184-246c-438c-8646-99d83f742a23", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "/chat/") {
		t.Fatal("quota prevented explicit history selection")
	}
}

func TestMirrorQuotaObservationUsesRequestedModel(t *testing.T) {
	email := "mirror-scoped-429@test.example"
	until := time.Now().Add(time.Hour).Unix()
	body := `{"error":{"type":"rate_limit_error","details":{"message_limit":{"type":"exceeded_limit","windows":{"7d_sonnet":{"status":"exceeded_limit","resets_at":` + strconv.FormatInt(until, 10) + `}}}}}}`
	r := httptest.NewRequest("POST", "https://claude.ai/api/organizations/org/chat_conversations/chat/completion", nil)
	r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, &proxyCtx{onMain: true, email: email, model: "claude-haiku-test"}))
	resp := &http.Response{StatusCode: 429, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}
	if err := proxyModifyResponse(resp); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	// A Haiku rejection with only Sonnet metadata still needs fallback for the
	// rejected Haiku call. Passing an empty model previously lost that block.
	if service.AccountRateLimitUntil(&repository.Account{Email: email}, "claude-haiku-test").IsZero() {
		t.Fatal("unrelated model window swallowed the actual request's rejection")
	}
}

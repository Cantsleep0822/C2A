package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/web"
	"gopkg.in/yaml.v3"
)

func TestHealthHeadAndReadOnlyViewerAuthentication(t *testing.T) {
	router := NewMainEngine()
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"HEAD", "/", 200},
		{"GET", "/edge-api/client-health/check", 200},
		{"GET", "/api/logs/1/conversation", 401},
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.status {
			t.Fatalf("%s %s returned %d: %s", tc.method, tc.path, w.Code, w.Body.String())
		}
		if tc.method == "HEAD" && w.Body.Len() != 0 {
			t.Fatal("HEAD returned a body")
		}
	}
}

func TestFaviconDoesNotEnterMirrorAuthentication(t *testing.T) {
	router := NewMainEngine()
	for _, method := range []string{"GET", "HEAD"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, "/favicon.ico", nil))
		if w.Code != 200 || w.Header().Get("Content-Type") != "image/svg+xml" || w.Header().Get("X-Mirror-Error") != "" || w.Header().Get("Request-Id") != "" {
			t.Fatalf("anonymous %s icon was not served locally: %d %v", method, w.Code, w.Header())
		}
		if method == "GET" && !strings.Contains(w.Body.String(), "<svg") || method == "HEAD" && w.Body.Len() != 0 {
			t.Fatalf("unexpected %s icon body: %q", method, w.Body.String())
		}
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/api/organizations", nil))
	if w.Code != 401 || w.Header().Get("X-Mirror-Error") != "mirror_auth_required" {
		t.Fatalf("private mirror route did not require a cookie: %d %v", w.Code, w.Header())
	}
}

func TestDashboardAssetsRefreshWithinSameVersion(t *testing.T) {
	router := NewMainEngine()
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if w.Code != 200 || strings.Contains(w.Body.String(), "{{WEB_REVISION}}") || !strings.Contains(w.Body.String(), "/static/app.js?v="+web.Revision) || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("dashboard did not bind its assets to the deployed content")
	}
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/static/app.js?v="+web.Revision, nil))
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-cache" {
		t.Fatal("dashboard script reused without revalidation")
	}
}

func TestBillingProbesUseAPIAuthenticationAndNeverMirror(t *testing.T) {
	before, _ := yaml.Marshal(config.Get())
	settings := config.Get()
	settings.AdminPassword = "billing-test-credential"
	data, _ := yaml.Marshal(settings)
	if err := config.ConfigurePersistence(data, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = config.ConfigurePersistence(before, nil) })
	router := NewMainEngine()
	for _, path := range []string{"/v1/usage", "/api/usage/token"} {
		for _, authorized := range []bool{false, true} {
			r := httptest.NewRequest("GET", path, nil)
			if authorized {
				r.Header.Set("Authorization", "Bearer billing-test-credential")
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			want := 401
			if authorized {
				want = 501
			}
			if w.Code != want || w.Header().Get("X-Mirror-Error") != "" || w.Header().Get("Request-Id") == "" {
				t.Fatalf("wrong route: %d %s", w.Code, w.Body.String())
			}
			if authorized {
				var body struct {
					Error     struct{ Code string }
					RequestID string `json:"request_id"`
				}
				if json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Error.Code != "billing_usage_unavailable" || body.RequestID == "" || w.Header().Get("X-Should-Retry") != "false" {
					t.Fatal("missing actionable unsupported response")
				}
			}
		}
	}
}

func TestResponsesWebSocketFallbackDoesNotCreateModelLog(t *testing.T) {
	t.Setenv("TURSO_DATABASE_URL", "")
	t.Setenv("DATA_DIR", t.TempDir())
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repository.CloseDB() })
	router := NewMainEngine()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	router.ServeHTTP(w, r)
	if w.Code != 426 || !strings.Contains(w.Body.String(), "responses_websocket_unsupported") || w.Header().Get("Request-ID") == "" {
		t.Fatalf("lost Codex fallback contract: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/responses", nil))
	logs, _, err := repository.LoadAPILogs(context.Background(), 5, 0)
	if err != nil || w.Code != 404 || len(logs) != 1 || logs[0].StatusCode != 404 || logs[0].RequestID != w.Header().Get("Request-ID") {
		t.Fatalf("only the non-upgrade API failure should be logged: %+v %v", logs, err)
	}
}

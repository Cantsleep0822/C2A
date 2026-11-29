package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"claude2api/internal/config"
	"claude2api/internal/middleware"
	"claude2api/internal/repository"
	"github.com/gin-gonic/gin"
)

func TestArtifactTicketDoesNotExposeCredential(t *testing.T) {
	token, err := issueArtifactTicket("admin-secret", "user@example.com")
	if err != nil || strings.Contains(token, "admin-secret") {
		t.Fatalf("invalid ticket: %q %v", token, err)
	}
	credential, email, path, ok := artifactAuth(authPrefix + token + "/artifact")
	if !ok || credential != "admin-secret" || email != "user@example.com" || path != "/artifact" {
		t.Fatalf("ticket lookup failed: %q %q %q %v", credential, email, path, ok)
	}
	if cookies := mergeProxyCookies("claude2api_auth=admin-secret; browser=1", "sessionKey=2"); strings.Contains(cookies, "admin-secret") {
		t.Fatalf("auth cookie leaked upstream: %s", cookies)
	}
}

type mirrorRoundTripper func(*http.Request) (*http.Response, error)

func (f mirrorRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMirrorSelectionAndDatabaseRecovery(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("TURSO_DATABASE_URL", "")
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv("ADMIN_PASSWORD", "mirror-test-admin")
	if err := os.WriteFile("config.example.yaml", []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config.Load()
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repository.CloseDB() })
	email := "test+mirror@example.test"
	for _, account := range []repository.Account{
		{Email: email, OrgUUID: "fixture-org", Status: "active", Cookies: map[string]string{"sessionKey": "fixture-only"}},
		{Email: "expired@example.test", Status: "expired", Cookies: map[string]string{"sessionKey": "fixture-only"}},
		{Email: "missing@example.test"},
	} {
		if err := repository.UpsertAccount(&account); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repository.CreateAPIKey("fixture", "mirror-test-key"); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.GET("/select", PoolSelect)
	router.GET("/protected", middleware.PoolAuth(), func(c *gin.Context) { c.Status(204) })
	router.GET("/v1/models", middleware.APIKey(), func(c *gin.Context) { c.Status(204) })
	router.POST("/login", AdminLogin)
	for _, conversation := range []string{"74aa6184-246c-438c-8646-99d83f742a23", "https://untrusted.example.test/"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/select?email="+url.QueryEscape(email)+"&conversation="+url.QueryEscape(conversation), nil))
		if strings.HasPrefix(conversation, "https:") {
			if w.Code != 400 || len(w.Result().Cookies()) != 0 {
				t.Fatal("invalid conversation accepted or changed account")
			}
		} else if w.Code != 302 || w.Header().Get("Location") != "/chat/"+conversation {
			t.Fatal("log link did not select the account and open its conversation")
		}
	}
	for _, tc := range []struct {
		name, query, accept string
		status              int
	}{
		{"json selection", url.QueryEscape(email), "application/json", 200},
		{"navigation", url.QueryEscape(email), "text/html", 302},
		{"random usable", "", "application/json", 200},
		{"expired preserves selection", "expired%40example.test", "application/json", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/select?email="+tc.query, nil)
			r.Header.Set("Accept", tc.accept)
			r.Header.Set("X-Forwarded-Proto", "https")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("selection: %d %s", w.Code, w.Body.String())
			}
			if tc.status == 404 {
				if len(w.Result().Cookies()) != 0 {
					t.Fatal("failed selection changed cookies")
				}
				return
			}
			found := false
			for _, cookie := range w.Result().Cookies() {
				if cookie.Name == "pool_acct" {
					value, _ := url.QueryUnescape(cookie.Value)
					found = value == email && cookie.Secure && cookie.HttpOnly && cookie.SameSite == http.SameSiteLaxMode
				}
			}
			if !found {
				t.Fatal("selected account cookie missing or corrupted")
			}
			if tc.status == 200 {
				var body map[string]string
				if json.Unmarshal(w.Body.Bytes(), &body) != nil || body["redirect"] != "/new" || w.Header().Get("Location") != "" {
					t.Fatal("fetch selection must return JSON, not a redirect")
				}
			} else if w.Header().Get("Location") != "/new" {
				t.Fatal("navigation redirect lost")
			}
		})
	}
	oldTransport := newProxy.Transport
	newProxy.Transport = mirrorRoundTripper(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"ok":true}`)), Request: r}, nil
	})
	t.Cleanup(func() { newProxy.Transport = oldTransport })
	for _, key := range []string{"mirror-test-admin", "mirror-test-key"} {
		for _, failed := range []bool{true, false} {
			for _, accept := range []string{"application/json", "text/html"} {
				r := httptest.NewRequest("GET", "/api/organizations/fixture-org/chat_conversations/fixture", nil)
				r.Header.Set("Accept", accept)
				r.AddCookie(&http.Cookie{Name: middleware.AuthCookieName, Value: key})
				r.AddCookie(&http.Cookie{Name: "pool_acct", Value: url.QueryEscape(email)})
				if failed {
					ctx, cancel := context.WithCancel(r.Context())
					cancel()
					r = r.WithContext(ctx)
				}
				w := httptest.NewRecorder()
				ServeReverseProxy(w, r, true)
				if !failed {
					if w.Code != 200 {
						t.Fatalf("mirror did not recover: %d", w.Code)
					}
					continue
				}
				if w.Code != 503 || w.Header().Get("X-Mirror-Error") != "mirror_database_unavailable" || w.Header().Get("Retry-After") != "2" || w.Header().Get("Location") != "" || len(w.Result().Cookies()) != 0 || strings.Contains(w.Body.String(), "authentication_error") {
					t.Fatalf("DB failure corrupted login/selection: %d %s", w.Code, w.Body.String())
				}
			}
		}
	}
	for _, path := range []string{"/protected", "/v1/models", "/login"} {
		for _, failed := range []bool{true, false} {
			r := httptest.NewRequest("GET", path, nil)
			want := 204
			if path == "/login" {
				r = httptest.NewRequest("POST", path, strings.NewReader(`{"credential":"mirror-test-key"}`))
				r.Header.Set("Content-Type", "application/json")
				want = 200
			}
			r.Header.Set("Authorization", "Bearer mirror-test-key")
			if failed {
				ctx, cancel := context.WithCancel(r.Context())
				cancel()
				r = r.WithContext(ctx)
				want = 503
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if w.Code != want {
				t.Fatalf("credential check %s: %d %s", path, w.Code, w.Body.String())
			}
			if failed && len(w.Result().Cookies()) != 0 {
				t.Fatal("database failure changed login cookie")
			}
		}
	}
	if err := repository.CloseDB(); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"", url.QueryEscape(email)} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest("GET", "/select?email="+query, nil))
		if w.Code != 503 || len(w.Result().Cookies()) != 0 {
			t.Fatal("offline database changed selection")
		}
	}
}

func TestMirrorRoutingRetainsSelectedSurface(t *testing.T) {
	for _, path := range []string{"/v1/privacy-consents/check", "/v1/messages", "/v1/messages/count_tokens", "/v1/models", "/v1/native/capabilities"} {
		for _, apiKey := range []bool{false, true} {
			r := httptest.NewRequest("GET", path, nil)
			r.AddCookie(&http.Cookie{Name: "mirror", Value: "claude"})
			if apiKey {
				r.Header.Set("x-api-key", "fixture")
			}
			want := path == "/v1/privacy-consents/check" && !apiKey
			if middleware.MirrorRequest(r) != want {
				t.Fatalf("incorrect route for %s (API=%v)", path, apiKey)
			}
		}
	}
}

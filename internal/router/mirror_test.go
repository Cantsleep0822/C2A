package router

import (
	"claude2api/internal/config"
	"encoding/json"
	"gopkg.in/yaml.v3"
	"net/http/httptest"
	"testing"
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

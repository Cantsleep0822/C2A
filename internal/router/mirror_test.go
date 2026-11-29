package router

import (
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

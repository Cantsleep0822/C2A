package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"claude2api/internal/middleware"
	"claude2api/internal/repository"
)

func TestMirrorKeepsFrameRoutingAndExpectedAccount(t *testing.T) {
	r := httptest.NewRequest("GET", "https://gateway.test/api/frame/types?org=selected-org", nil)
	for key, value := range map[string]string{"X-Frame-CP": "go", "X-Frame-Surface": "chat", "X-Frame-Platform": "web", "X-Frame-Thumb-Host": "1", "X-Frame-Client-Version": "build", "X-Frame-Session-Id": "frame-session", "X-Expected-Account": "original-account", "Cache-Control": "no-cache", "Pragma": "no-cache"} {
		r.Header.Set(key, value)
	}
	want := r.Header.Clone()
	r.Header.Set("Authorization", "Bearer gateway-secret")
	r.Header.Set("X-Api-Key", "gateway-secret")
	r.Header.Set("X-Organization-UUID", "stale-org")
	pc := &proxyCtx{onMain: true, record: &repository.Account{OrgUUID: "selected-org", Cookies: map[string]string{"sessionKey": "upstream-fixture"}}, browserCookies: middleware.AuthCookieName + "=gateway-secret; pool_acct=selected; mirror=claude"}
	r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, pc))
	proxyDirector(r)
	for key, values := range want {
		if r.Header.Get(key) != values[0] {
			t.Fatalf("routing header dropped: %s", key)
		}
	}
	if r.URL.Host != upstreamHost || r.URL.RawQuery != "org=selected-org" || r.Header.Get("X-Organization-UUID") != "selected-org" {
		t.Fatal("wrong selected organization")
	}
	if r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" || strings.Contains(r.Header.Get("Cookie"), "gateway-secret") {
		t.Fatal("gateway credential forwarded")
	}
}

func TestMirrorPublicHealthAndAssetBoundaries(t *testing.T) {
	for _, method := range []string{"GET", "HEAD"} {
		w := httptest.NewRecorder()
		ServeReverseProxy(w, httptest.NewRequest(method, "/edge-api/client-health/check?platform=web", nil), true)
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || (method == "GET" && !json.Valid(w.Body.Bytes())) || (method == "HEAD" && w.Body.Len() != 0) {
			t.Fatalf("bad unauthenticated health response: %d %s", w.Code, w.Body.String())
		}
	}
	for _, path := range []string{"/api/frame/types", "/api/assets/private", "/i18n/dynamic/en.json", "/claude-ai/v2/assets/../private", "/claude-ai/v2/assets/%252e%252e/secret"} {
		if publicMirrorAsset(httptest.NewRequest("GET", path, nil)) {
			t.Fatalf("private/traversal path made public: %s", path)
		}
	}
}

func TestMirrorFallbackOnlyReadsPublicOfficialAssets(t *testing.T) {
	for _, initialStatus := range []int{403, 404} {
		for _, tc := range []struct {
			path                  string
			public                bool
			method                string
			alternateType         string
			wantCalls, wantStatus int
		}{
			{"/claude-ai/v2/assets/v1/chunk.js", true, "GET", "application/javascript", 2, 200},
			{"/claude-ai/v2/assets/v1/chunk.js", true, "GET", "text/html", 2, 404},
			{"/api/assets/private", false, "GET", "application/javascript", 1, 404},
			{"/api/organizations/org/chat_conversations/id/completion", false, "POST", "application/javascript", 1, 404},
			{"/claude-ai/v2/assets/v1/chunk.js", true, "POST", "application/javascript", 1, 404},
		} {
			t.Run(tc.path+tc.alternateType, func(t *testing.T) {
				calls := 0
				transport := mirrorAssetTransport{mirrorRoundTripper(func(r *http.Request) (*http.Response, error) {
					calls++
					status, ct := initialStatus, "application/json"
					if calls == 2 {
						if r.URL.Host != "assets.claude.ai" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Api-Key") != "" || r.Method != "GET" {
							t.Fatal("unsafe CDN retry")
						}
						status, ct = 200, tc.alternateType
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {ct}}, Body: io.NopCloser(strings.NewReader("fixture")), Request: r}, nil
				})}
				r := httptest.NewRequest(tc.method, "https://"+assetsHost+tc.path, nil)
				r.Header.Set("Cookie", "must-not-reach-cdn")
				r.Header.Set("Authorization", "Bearer fixture")
				r.Header.Set("X-Api-Key", "fixture")
				r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, &proxyCtx{publicAsset: tc.public}))
				resp, err := transport.RoundTrip(r)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				wantStatus := tc.wantStatus
				if wantStatus == 404 {
					wantStatus = initialStatus
				}
				if calls != tc.wantCalls || resp.StatusCode != wantStatus {
					t.Fatalf("bad fallback: %d calls, status %d", calls, resp.StatusCode)
				}
			})
		}
	}
}

func TestShortCatalogFallbackPreservesAmbiguousKeys(t *testing.T) {
	calls := 0
	transport := mirrorAssetTransport{mirrorRoundTripper(func(r *http.Request) (*http.Response, error) {
		calls++
		status, body := 404, `{"error":{"type":"not_found_error"}}`
		if calls == 2 {
			if r.URL.Path != "/i18n/zh-Hant.json" || r.URL.RawQuery != "" {
				t.Fatal("wrong catalog fallback")
			}
			status, body = 200, `{"abcdef1234":"one","ghijkl1234":"two","ghijkl5678":"three"}`
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	r := httptest.NewRequest("GET", "https://claude.ai/i18n/s/zh-Hant.json?v=short-hash", nil)
	r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, &proxyCtx{publicAsset: true}))
	resp, err := transport.RoundTrip(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var catalog map[string]string
	if json.NewDecoder(resp.Body).Decode(&catalog) != nil || catalog["abcdef"] != "one" || catalog["ghijkl"] != "" || catalog["ghijkl5678"] != "three" {
		t.Fatalf("bad aliases: %v", catalog)
	}
}

func TestMirrorErrorDiagnosticsAreBoundedAndDoNotChangeStatus(t *testing.T) {
	for _, status := range []int{401, 404, 409, 503} {
		r := httptest.NewRequest("GET", "https://claude.ai/api/frame/types", nil)
		trace := &middleware.MirrorAudit{Account: "selected-account"}
		r = middleware.WithMirrorAudit(r, trace)
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, &proxyCtx{onMain: true, mainOrig: "https://gateway.test", ucOrig: "https://www.claudeusercontent.com"}))
		resp := &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"public, max-age=3600"}}, Body: io.NopCloser(strings.NewReader(`{"error":{"type":"conflict_error","message":"generation already in progress; sessionKey=private"}}`)), Request: r}
		if err := proxyModifyResponse(resp); err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != status || resp.Header.Get("Cache-Control") != "no-store" || trace.UpstreamError != "generation_already_in_progress" || strings.Contains(trace.UpstreamError, "private") {
			t.Fatalf("unsafe diagnostic or status mutation: %+v", trace)
		}
	}
}

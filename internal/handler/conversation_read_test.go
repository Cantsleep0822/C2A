package handler

import (
	"context"
	"fmt"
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

func TestConversationViewerUsesLogAccountAndEscapesHistory(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("TURSO_DATABASE_URL", "")
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv("ADMIN_PASSWORD", "viewer-admin")
	if err := os.WriteFile("config.example.yaml", []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	config.Load()
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repository.CloseDB() })
	account := repository.Account{Email: "viewer@example.test", OrgUUID: "org", Cookies: map[string]string{"sessionKey": "fixture"}}
	if err := repository.UpsertAccount(&account); err != nil {
		t.Fatal(err)
	}
	repository.InsertAPILog(repository.APILog{Account: account.Email, ConversationID: "765eab16-19e5-49ee-a0b2-ed87ad69f0aa"})
	logs, _, err := repository.LoadAPILogs(context.Background(), 1, 0)
	if err != nil || len(logs) != 1 {
		t.Fatalf("missing log: %v", err)
	}
	old := readLogConversation
	t.Cleanup(func() { readLogConversation = old })
	calls := 0
	readLogConversation = func(_ context.Context, a *repository.Account, id string) (map[string]any, error) {
		calls++
		if a.Email != account.Email || id != logs[0].ConversationID {
			t.Fatal("query or pool cookie changed history account")
		}
		return map[string]any{"chat_messages": []any{map[string]any{"sender": "assistant", "content": []any{map[string]any{"type": "text", "text": "</pre><script>bad()</script>"}}}}}, nil
	}
	router := gin.New()
	group := router.Group("/api", middleware.AdminAuth())
	group.GET("/logs/:id/conversation", AdminReadConversation)
	for _, credential := range []string{"", "viewer-admin"} {
		r := httptest.NewRequest("GET", fmt.Sprintf("/api/logs/%d/conversation?email=other", logs[0].ID), nil)
		if credential != "" {
			r.AddCookie(&http.Cookie{Name: middleware.AuthCookieName, Value: url.QueryEscape(credential)})
		}
		r.AddCookie(&http.Cookie{Name: "pool_acct", Value: "other-account"})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if credential == "" {
			if w.Code != 401 || calls != 0 {
				t.Fatal("history bypassed admin auth")
			}
			continue
		}
		if w.Code != 200 || calls != 1 || strings.Contains(w.Body.String(), "<script>") || strings.Contains(w.Body.String(), "</pre><script") || !strings.Contains(w.Body.String(), "bad()") || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Security-Policy") == "" || len(w.Result().Cookies()) != 0 {
			t.Fatalf("unsafe history viewer: %d %s", w.Code, w.Body.String())
		}
	}
}

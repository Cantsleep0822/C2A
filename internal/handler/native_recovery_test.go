package handler

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/middleware"
	"claude2api/internal/repository"
	"github.com/gin-gonic/gin"
	"gopkg.in/yaml.v3"
)

func TestRecoveryEvidenceRequiresAdminAndDoesNotReplay(t *testing.T) {
	before, _ := yaml.Marshal(config.Get())
	t.Cleanup(func() { _ = config.ConfigurePersistence(before, nil) })
	t.Setenv("TURSO_DATABASE_URL", "")
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv("ADMIN_PASSWORD", "recovery-admin")
	_ = config.ConfigurePersistence([]byte("admin_password: recovery-admin\n"), nil)
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repository.CloseDB() })
	state := &repository.NativeRecovery{SessionID: "ns-evidence", Owner: "private-owner-digest", Account: "account-a", Payload: []byte(`{"receipts":[{"tool_use_id":"already-ran","content":"private tool output"}],"automatically_replayable":false}`), ExpiresAt: time.Now().UTC().Add(time.Hour)}
	if err := repository.SaveNativeRecovery(context.Background(), state); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.GET("/api/native/recoveries/:session", middleware.AdminAuth(), AdminNativeRecovery)
	for _, admin := range []bool{false, true} {
		r := httptest.NewRequest("GET", "/api/native/recoveries/ns-evidence", nil)
		if admin {
			r.Header.Set("Authorization", "Bearer recovery-admin")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if !admin {
			if w.Code != 401 || strings.Contains(w.Body.String(), "private tool output") {
				t.Fatal("unauthenticated evidence access")
			}
			continue
		}
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), "private tool output") || strings.Contains(w.Body.String(), "private-owner-digest") {
			t.Fatalf("incorrect private evidence response: %d %s", w.Code, w.Body.String())
		}
	}
}

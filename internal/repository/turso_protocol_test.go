package repository

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"claude2api/internal/config"
	"github.com/glebarez/sqlite"
)

// This local Hrana HTTP fixture runs real SQL in SQLite. It checks the actual
// libSQL driver + GORM migrations/transactions/serializers over HTTP without
// requiring a Turso account or pretending to verify Turso Cloud availability.
func TestTursoHTTPDriverRepositoryRoundTrip(t *testing.T) {
	local, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	conn, err := local.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var mu sync.Mutex
	var slow atomic.Bool
	var failNext atomic.Bool
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slow.Load() {
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/v2/pipeline" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing libSQL endpoint/authentication")
			http.Error(w, "bad request", 400)
			return
		}
		var payload struct {
			Requests []struct {
				Type string `json:"type"`
				Stmt struct {
					SQL      string           `json:"sql"`
					Args     []map[string]any `json:"args"`
					WantRows bool             `json:"want_rows"`
				} `json:"stmt"`
			} `json:"requests"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			return
		}
		for _, request := range payload.Requests {
			if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(request.Stmt.SQL)), "SELECT") && failNext.Swap(false) {
				http.Error(w, `{"error":"temporary database outage"}`, http.StatusServiceUnavailable)
				return
			}
		}
		results := []any{}
		for _, request := range payload.Requests {
			if request.Type == "close" {
				results = append(results, map[string]any{"type": "ok", "response": map[string]any{"type": "close"}})
				continue
			}
			if request.Type != "execute" {
				t.Errorf("unsupported fixture operation: %s", request.Type)
				http.Error(w, "unsupported fixture operation", 500)
				return
			}
			args := []any{}
			for _, arg := range request.Stmt.Args {
				switch arg["type"] {
				case "null":
					args = append(args, nil)
				case "integer":
					n, _ := strconv.ParseInt(fmt.Sprint(arg["value"]), 10, 64)
					args = append(args, n)
				case "blob":
					b, _ := base64.StdEncoding.DecodeString(fmt.Sprint(arg["base64"]))
					args = append(args, b)
				default:
					args = append(args, arg["value"])
				}
			}
			result := map[string]any{"cols": []any{}, "rows": []any{}, "affected_row_count": 0, "last_insert_rowid": "0"}
			var execErr error
			if request.Stmt.WantRows {
				rows, e := conn.QueryContext(r.Context(), request.Stmt.SQL, args...)
				execErr = e
				if e == nil {
					columns, _ := rows.ColumnTypes()
					cols := []any{}
					for _, col := range columns {
						cols = append(cols, map[string]any{"name": col.Name(), "decltype": col.DatabaseTypeName()})
					}
					values := []any{}
					for rows.Next() {
						dest := make([]any, len(columns))
						ptrs := make([]any, len(columns))
						for i := range dest {
							ptrs[i] = &dest[i]
						}
						if e = rows.Scan(ptrs...); e != nil {
							execErr = e
							break
						}
						encoded := []any{}
						for _, v := range dest {
							encoded = append(encoded, hranaTestValue(v))
						}
						values = append(values, encoded)
					}
					if rows.Err() != nil {
						execErr = rows.Err()
					}
					rows.Close()
					result["cols"] = cols
					result["rows"] = values
				}
			} else {
				res, e := conn.ExecContext(r.Context(), request.Stmt.SQL, args...)
				execErr = e
				if e == nil {
					count, _ := res.RowsAffected()
					last, _ := res.LastInsertId()
					result["affected_row_count"] = count
					result["last_insert_rowid"] = strconv.FormatInt(last, 10)
				}
			}
			if execErr != nil {
				results = append(results, map[string]any{"type": "error", "error": map[string]any{"message": execErr.Error()}})
			} else {
				results = append(results, map[string]any{"type": "ok", "response": map[string]any{"type": "execute", "result": result}})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"baton": "test-baton", "results": results})
	}))
	defer server.Close()
	defer close(release)
	t.Setenv("ADMIN_PASSWORD", "test-password")
	config.Load()
	// Use a loopback HTTP fixture without changing http.DefaultClient: the
	// libSQL driver closes streams asynchronously after sql.DB.Close returns.
	// Production URL validation still requires HTTPS and is tested separately.
	remote, err := sql.Open("libsql", server.URL+"?authToken=test-token")
	if err != nil {
		t.Fatal(err)
	}
	remote.SetMaxOpenConns(1)
	if err := initDatabase(&sqlite.Dialector{DriverName: "libsql", Conn: remote}, remote); err != nil {
		t.Fatal(err)
	}
	defer CloseDB()
	if err := ConfigureSettings(); err != nil {
		t.Fatal(err)
	}
	account := &Account{Email: "http@example.test", OrgUUID: "org", Cookies: map[string]string{"sessionKey": "test-only"}, Status: "active", Models: []AccountModel{{ID: "claude-sonnet-test"}}, SubscriptionPlan: "claude_free"}
	if err := UpsertAccount(account); err != nil {
		t.Fatal(err)
	}
	a := AccountByEmail(account.Email)
	if a == nil || a.CreatedAt.IsZero() || a.Cookies["sessionKey"] != "test-only" || len(a.Models) != 1 {
		t.Fatalf("GORM/libSQL serialization failed: %+v", a)
	}
	if _, err := CreateAPIKey("http-probe", "http-api-key"); err != nil {
		t.Fatal(err)
	}
	if !ValidateAPIKey("http-api-key") {
		t.Fatal("key roundtrip failed")
	}
	for _, read := range []func() error{
		func() error { _, err := AccountByEmailContext(context.Background(), account.Email); return err },
		func() error { _, err := LoadAccountsContext(context.Background()); return err },
		func() error {
			valid, err := ValidateAPIKeyContext(context.Background(), "http-api-key")
			if err == nil && !valid {
				return fmt.Errorf("valid credential lost after temporary outage")
			}
			return err
		},
	} {
		failNext.Store(true)
		if err := read(); err != nil {
			t.Fatalf("libSQL read did not recover after 503: %v", err)
		}
	}
	InsertAPILog(APILog{RequestID: "fixture-request", NativeSessionID: "ns-fixture", ConversationID: "fixture-conversation", StopReason: "tool_use"})
	logs, _, err := LoadAPILogs(context.Background(), 1, 0)
	if err != nil || len(logs) != 1 || logs[0].NativeSessionID != "ns-fixture" || logs[0].ConversationID != "fixture-conversation" || logs[0].StopReason != "tool_use" {
		t.Fatalf("libSQL log correlation lost: %+v %v", logs, err)
	}
	if _, err := config.Update(map[string]any{"retry_count": 4}); err != nil {
		t.Fatal(err)
	}
	var setting AppSetting
	if err := db.First(&setting, "key = ?", "runtime").Error; err != nil || setting.Value == "" {
		t.Fatalf("settings persistence failed: %v", err)
	}
	if !db.Config.SkipDefaultTransaction {
		t.Fatal("remote writes still use uncancellable implicit COMMIT")
	}
	slow.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err = LoadAccountsContext(ctx)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > time.Second {
		t.Fatalf("libSQL HTTP account query did not respect deadline: %v", err)
	}
}

func hranaTestValue(v any) map[string]any {
	switch value := v.(type) {
	case nil:
		return map[string]any{"type": "null"}
	case int64:
		return map[string]any{"type": "integer", "value": strconv.FormatInt(value, 10)}
	case float64:
		return map[string]any{"type": "float", "value": value}
	case []byte:
		return map[string]any{"type": "blob", "base64": base64.StdEncoding.EncodeToString(value)}
	case time.Time:
		return map[string]any{"type": "text", "value": value.Format(time.RFC3339Nano)}
	default:
		return map[string]any{"type": "text", "value": fmt.Sprint(v)}
	}
}

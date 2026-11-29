package adapter

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/service"
	"github.com/gin-gonic/gin"
)

func TestInternalSearchNeverLeaksOrCommitsEarlyHTTP200(t *testing.T) {
	old := runNative
	t.Cleanup(func() { runNative = old })
	for _, endpoint := range []string{"messages", "chat/completions", "responses"} {
		for _, fail := range []bool{false, true} {
			t.Run(endpoint+map[bool]string{true: "-failure", false: "-success"}[fail], func(t *testing.T) {
				internal := service.NativeBlock{Type: "server_tool_use", ID: "hidden-search", Name: "tool_search", Input: json.RawMessage(`{}`), WebInternal: true}
				client := service.NativeBlock{Type: "tool_use", ID: "visible-client", Name: "mcp__exa__web_search_exa", Input: json.RawMessage(`{"query":"test"}`)}
				runNative = func(_ context.Context, _ service.NativeRequest, emit func(service.NativeEvent)) (service.NativeTurn, error) {
					emit(service.NativeEvent{Type: "ready", SessionID: "ns-search"})
					emit(service.NativeEvent{Type: "start", Index: 0, Block: internal})
					emit(service.NativeEvent{Type: "delta", Index: 0, Delta: map[string]any{"type": "input_json_delta", "partial_json": "{}"}})
					emit(service.NativeEvent{Type: "stop", Index: 0, Block: internal})
					out := service.NativeTurn{SessionID: "ns-search", Blocks: []service.NativeBlock{internal}, StopReason: "tool_use"}
					if fail {
						return out, &service.NativeError{Status: 502, Code: "native_protocol_error", Message: "fixture protocol error"}
					}
					out.Blocks = append(out.Blocks, client)
					emit(service.NativeEvent{Type: "start", Index: 1, Block: client})
					emit(service.NativeEvent{Type: "stop", Index: 1, Block: client})
					return out, nil
				}
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				raw := json.RawMessage(`{"model":"claude-sonnet-test","messages":[{"role":"user","content":"search"}],"input":"search"}`)
				c.Request = httptest.NewRequest("POST", "/v1/"+endpoint, strings.NewReader(string(raw)))
				serveNative(c, raw, endpoint, "claude-sonnet-test", true, false)
				body := w.Body.String()
				if strings.Contains(body, "hidden-search") || strings.Contains(body, "tool_search\"") {
					t.Fatalf("internal search leaked: %s", body)
				}
				if fail {
					if w.Code != 502 || w.Header().Get("x-should-retry") != "false" || strings.Contains(body, "message_start") || strings.Contains(body, "response.created") {
						t.Fatalf("early internal progress committed success: %d %s", w.Code, body)
					}
				} else {
					if w.Code != 200 || !strings.Contains(body, "visible-client") {
						t.Fatalf("client tool missing: %d %s", w.Code, body)
					}
					obj, _ := json.Marshal(nativeObject(endpoint, "claude-sonnet-test", service.NativeTurn{Blocks: []service.NativeBlock{internal, client}, StopReason: "tool_use"}, repository.TextUsage{}, "", time.Now().Unix()))
					if strings.Contains(string(obj), "hidden-search") {
						t.Fatalf("JSON leaked web tool: %s", obj)
					}
				}
			})
		}
	}
}

func TestSearchDescriptorAndDeferredToolArePreserved(t *testing.T) {
	for _, typ := range []string{"tool_search_tool_regex_20251119", "tool_search_tool_bm25_20251119", "tool_search_tool_regex", "tool_search_tool_bm25"} {
		raw, _ := json.Marshal([]any{map[string]any{"type": typ, "name": "tool_search"}, map[string]any{"name": "mcp__exa__web_search_exa", "defer_loading": true, "input_schema": map[string]any{"type": "object"}}})
		tools, _, err := nativeTools(raw)
		if err != nil || len(tools) != 2 || tools[0]["type"] != typ || tools[1]["defer_loading"] != true || !service.ServerToolName(tools, "tool_search") {
			t.Fatalf("descriptor lost: %v %v", tools, err)
		}
		if _, err := normalizeBuiltinTool(map[string]any{"type": typ, "name": "tool_search", "defer_loading": true}); err == nil {
			t.Fatal("search itself cannot be deferred")
		}
	}
}

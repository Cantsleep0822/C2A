package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNativeServerToolsStayInStreamAndPreserveResults(t *testing.T) {
	for _, kind := range []string{"server_tool_use", "tool_use"} {
		t.Run(kind, func(t *testing.T) {
			m, backends := nativeFixture(t, 1)
			f := backends["account-0"]
			r := nativeReq()
			r.Tools = []map[string]any{{"type": "web_search_20250305", "name": "web_search"}}
			go f.send(t,
				`{"type":"message_start","message":{"uuid":"p1","container":{"id":"container-real"}}}`,
				fmt.Sprintf(`{"type":"content_block_start","index":0,"content_block":{"type":%q,"id":"server-1","name":"web_search","input":{}}}`, kind),
				`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"test\"}"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"content_block_start","index":1,"content_block":{"type":"web_search_tool_result","tool_use_id":"server-1","content":[{"type":"web_search_result","url":"https://example.com","title":"Example","encrypted_content":"real-upstream"}]}}`,
				`{"type":"content_block_stop","index":1}`,
				`{"type":"content_block_start","index":2,"content_block":{"type":"text","text":"Example"}}`,
				`{"type":"content_block_delta","index":2,"delta":{"type":"citations_delta","citation":{"type":"web_search_result_location","url":"https://example.com","title":"Example","cited_text":"Example","encrypted_index":"real-index"}}}`,
				`{"type":"content_block_stop","index":2}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"server_tool_use":{"web_search_requests":1}}}`, `{"type":"message_stop"}`)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			out, err := m.Run(ctx, r, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(out.Blocks) != 3 || out.StopReason != "end_turn" || out.Blocks[0].Type != "server_tool_use" {
				t.Fatalf("server call was yielded as a client tool: %+v", out)
			}
			data, _ := json.Marshal(out.Blocks)
			for _, want := range []string{"real-upstream", "real-index", "tool_use_id", "citations"} {
				if !strings.Contains(string(data), want) {
					t.Fatalf("lost %s: %s", want, data)
				}
			}
			if string(out.Metadata["container"]) != `{"id":"container-real"}` || len(out.Usage["server_tool_use"]) == 0 {
				t.Fatal("upstream metadata lost")
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.results) != 0 {
				t.Fatal("gateway submitted a server tool result")
			}
		})
	}
}

func TestNativeCloudToolsThenClientTool(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	f := backends["account-0"]
	r := nativeReq()
	r.Tools = append(r.Tools, map[string]any{"type": "code_execution_20250825", "name": "code_execution"})
	go f.send(t,
		`{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"cloud-1","name":"bash_code_execution","input":{"command":"echo test"}}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"bash_code_execution_tool_result","tool_use_id":"cloud-1","content":{"type":"bash_code_execution_result","stdout":"test","stderr":"","return_code":0,"content":[]}}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"client-1","name":"echo","input":{}}}`,
		`{"type":"content_block_stop","index":2}`)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := m.Run(ctx, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.StopReason != "tool_use" || len(out.Blocks) != 3 {
		t.Fatalf("bad mixed turn: %+v", out)
	}
	r.Results = []NativeResult{{ID: "cloud-1", Content: "wrong"}}
	if _, err = m.Run(ctx, r, nil); err == nil {
		t.Fatal("client could return a cloud tool result")
	}
	r.Results = []NativeResult{{ID: "client-1", Content: "ok"}}
	go f.send(t, finalEvents...)
	if _, err = m.Run(ctx, r, nil); err != nil {
		t.Fatal(err)
	}
}

type managedNativeFixture struct{ calls int }

func (m *managedNativeFixture) Identity() string   { return "fixture" }
func (m *managedNativeFixture) ServerName() string { return "remote" }
func (m *managedNativeFixture) ToolName() string   { return "lookup" }
func (m *managedNativeFixture) Call(ctx context.Context, args json.RawMessage) (any, bool, error) {
	m.calls++
	return []map[string]any{{"type": "text", "text": "remote result"}}, false, nil
}

func TestNativeManagedToolRunsOnceAndContinues(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	f := backends["account-0"]
	handler := &managedNativeFixture{}
	r := nativeReq()
	r.Managed = map[string]ManagedNativeTool{"echo": handler}
	go func() { f.send(t, toolEvents("managed-1")...); f.send(t, finalEvents...) }()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := m.Run(ctx, r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if handler.calls != 1 || out.StopReason != "end_turn" || len(out.Blocks) != 3 || out.Blocks[0].Type != "mcp_tool_use" || out.Blocks[1].Type != "mcp_tool_result" {
		t.Fatalf("bad managed roundtrip: %+v", out)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.results) != 1 || f.results[0].ID != "managed-1" {
		t.Fatal("remote result not submitted exactly once")
	}
}

func TestNativeWebSearchConfigurationUsesWebProtocol(t *testing.T) {
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.Method == "PUT" {
			if body["settings"].(map[string]any)["enabled_web_search"] != true {
				t.Error("search setting missing")
			}
			fmt.Fprint(w, `{}`)
			return
		}
		tool := body["tools"].([]any)[0].(map[string]any)
		if tool["type"] != "web_search_v0" || tool["max_uses"] != float64(2) {
			t.Errorf("wrong search descriptor: %v", tool)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"message_stop\"}\n\n")
	}))
	defer server.Close()
	b := &claudeNativeBackend{baseURL: server.URL, client: NewClaudeAI("test", "", "test", "org"), conversation: "conv"}
	defer b.Close()
	r := nativeReq()
	r.Tools = []map[string]any{{"type": "web_search_20250305", "name": "web_search", "max_uses": 2}}
	body, err := b.Open(context.Background(), "", r)
	if err != nil {
		t.Fatal(err)
	}
	body.Close()
	if len(seen) != 2 || !strings.HasPrefix(seen[0], "PUT ") {
		t.Fatalf("missing conversation setup: %v", seen)
	}
}

func TestNativeWebToolOverridesDoNotMutateDefinitions(t *testing.T) {
	t.Setenv("CLAUDE_WEB_TOOL_OVERRIDES", `{"code_execution":{"type":"captured_type","settings":{"captured_setting":true}}}`)
	original := []map[string]any{{"type": "code_execution_20250825", "name": "code_execution"}}
	tools, settings, err := webNativeTools(original)
	if err != nil {
		t.Fatal(err)
	}
	if tools[0]["type"] != "captured_type" || settings["captured_setting"] != true || original[0]["type"] != "code_execution_20250825" {
		t.Fatal("override mutated public tool config")
	}
}

func TestNativePauseTurnAndContainerStayOnOriginalSession(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	f := backends["account-0"]
	r := nativeReq()
	go f.send(t, `{"type":"message_start","message":{"uuid":"pause-parent","container":{"id":"cloud-container"}}}`, `{"type":"message_delta","delta":{"stop_reason":"pause_turn"}}`, `{"type":"message_stop"}`)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := m.Run(ctx, r, nil)
	if err != nil || out.StopReason != "pause_turn" {
		t.Fatalf("pause failed: %v", err)
	}
	r.ResumeID = out.SessionID
	r.Text = ""
	r.Continue = true
	r.ContainerID = "wrong"
	if _, err = m.Run(ctx, r, nil); err == nil {
		t.Fatal("foreign container accepted")
	}
	r.ContainerID = "cloud-container"
	f.mu.Lock()
	f.writer = nil
	f.mu.Unlock()
	go f.send(t, finalEvents...)
	out, err = m.Run(ctx, r, nil)
	if err != nil || out.StopReason != "end_turn" {
		t.Fatalf("pause continuation failed: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.opens != 2 || f.parents[1] != "pause-parent" {
		t.Fatal("pause switched conversation")
	}
}

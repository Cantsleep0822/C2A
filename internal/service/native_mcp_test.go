package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMCPDiscoveryAndCallWithSessionAndSSE(t *testing.T) {
	var calls int
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-token" {
			t.Error("MCP auth missing")
		}
		var request struct {
			ID     int
			Method string
			Params map[string]any
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		var result any
		switch request.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "fixture-session")
			result = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fixture", "version": "1"}}
		case "notifications/initialized":
			w.WriteHeader(202)
			return
		case "tools/list":
			if r.Header.Get("Mcp-Session-Id") != "fixture-session" {
				t.Error("session missing")
			}
			result = map[string]any{"tools": []map[string]any{{"name": "lookup", "description": "Lookup", "inputSchema": map[string]any{"type": "object"}}, {"name": "hidden", "inputSchema": map[string]any{"type": "object"}}}}
		case "tools/call":
			calls++
			if request.Params["name"] != "lookup" {
				t.Error("wrong tool name")
			}
			result = map[string]any{"content": []map[string]any{{"type": "text", "text": "remote value"}}, "isError": true}
		default:
			t.Errorf("unexpected MCP method: %s", request.Method)
		}
		data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
		if request.Method == "tools/call" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", data)
		} else {
			w.Header().Set("Content-Type", "application/json")
			w.Write(data)
		}
	}))
	defer server.Close()
	tools, handlers, err := discoverMCP(context.Background(), MCPConfig{Name: "fixture", URL: server.URL, Token: "fixture-token", Allowed: []string{"lookup"}, Restricted: true}, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 || len(handlers) != 1 {
		t.Fatal("allowlist not enforced")
	}
	serialized, _ := json.Marshal(tools)
	if strings.Contains(string(serialized), "fixture-token") || strings.Contains(string(serialized), server.URL) {
		t.Fatal("credential or endpoint leaked to model")
	}
	for _, handler := range handlers {
		content, isError, err := handler.Call(context.Background(), json.RawMessage(`{"query":"test"}`))
		if err != nil || !isError || content == nil {
			t.Fatalf("result not preserved: %v %v %v", content, isError, err)
		}
	}
	if calls != 1 {
		t.Fatal("tool was retried")
	}
}

func TestMCPRejectsInternalTargets(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "100.100.100.100", "::1", "fc00::1", "0.0.0.0"} {
		if publicMCPAddress(net.ParseIP(ip)) {
			t.Errorf("internal IP accepted: %s", ip)
		}
	}
	for _, url := range []string{"http://example.com", "https://user:pass@example.com", "https://127.0.0.1"} {
		if _, _, err := DiscoverMCP(context.Background(), MCPConfig{Name: "test", URL: url}); err == nil {
			t.Errorf("unsafe MCP URL accepted: %s", url)
		}
	}
}

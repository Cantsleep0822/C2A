package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestConversationReadOnlyAndRedaction(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method != "GET" || r.URL.Path != "/api/organizations/org/chat_conversations/fixture" || r.URL.Query().Get("render_all_tools") != "true" {
			t.Errorf("unexpected history operation: %s %s", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"chat_messages":[{"sender":"assistant","content":[{"type":"tool_use","name":"echo","input":{"sessionKey":"private"}}]}],"sessionKey":"private"}`)
	}))
	defer server.Close()
	client := NewClaudeAI("fixture", "", "fixture", "org")
	defer client.client.CloseIdleConnections()
	value, err := client.readConversation(context.Background(), server.URL, "fixture")
	if err != nil || requests != 1 || value["sessionKey"] != "[redacted]" {
		t.Fatalf("read failed: %v", err)
	}
	content := value["chat_messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	if content["input"].(map[string]any)["sessionKey"] != "[redacted]" {
		t.Fatal("nested credential was exposed")
	}
}

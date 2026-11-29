package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNativeTransportPreservesRetryAfter(t *testing.T) {
	for _, hint := range []string{"120", time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat)} {
		t.Run(hint, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", hint)
				w.WriteHeader(429)
			}))
			defer server.Close()
			client := NewClaudeAI("test-only", "", "test", "org")
			defer client.client.CloseIdleConnections()
			backend := &claudeNativeBackend{baseURL: server.URL, client: client, conversation: "conv"}
			_, err := backend.send(context.Background(), "completion", map[string]any{}, true, "POST")
			requireNativeError(t, err, "upstream_rate_limited")
			failure := err.(*NativeError)
			if failure.RetryAfter < 85 || failure.RetryAfter > 120 {
				t.Fatalf("upstream wait hint lost: %+v", failure)
			}
		})
	}
}

// Exercise the actual HTTP transport, including keeping completion open while
// POSTing a tool result through the same authenticated client.
func TestNativeTransportStructuredRoundTrip(t *testing.T) {
	resultArrived := make(chan struct{})
	var once sync.Once
	var payloadsMu sync.Mutex
	payloads := map[string]map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		action := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		payloadsMu.Lock()
		payloads[action] = body
		payloadsMu.Unlock()
		if action == "completion" {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"type\":\"ping\"}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-resultArrived:
				io.WriteString(w, "data: {\"type\":\"message_stop\"}\n\n")
			case <-r.Context().Done():
			}
		} else if action == "tool_result" {
			once.Do(func() { close(resultArrived) })
			w.WriteHeader(200)
			io.WriteString(w, `{}`)
		} else {
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	b := &claudeNativeBackend{baseURL: server.URL, client: NewClaudeAI("test-only", "", "test", "org"), conversation: "conversation"}
	defer b.Close()
	r := nativeReq()
	r.System = "user instructions"
	body, err := b.Open(context.Background(), "", r)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if err = b.Submit(context.Background(), NativeResult{ID: "original-id", Content: "result", IsError: true}); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(body)
	if err != nil || !strings.Contains(string(data), "message_stop") {
		t.Fatalf("did not resume stream: %s %v", data, err)
	}
	payloadsMu.Lock()
	defer payloadsMu.Unlock()
	if !sameJSON(payloads["completion"]["tools"], r.Tools) {
		t.Fatal("tool schema altered")
	}
	if strings.Contains(payloads["completion"]["prompt"].(string), "input_schema") {
		t.Fatal("schema was put in text")
	}
	if prompt := payloads["completion"]["prompt"].(string); !strings.Contains(prompt, r.System) || !strings.Contains(prompt, r.Text) {
		t.Fatal("request instructions or user message absent from initial completion")
	}
	if payloads["tool_result"]["tool_use_id"] != "original-id" || payloads["tool_result"]["is_error"] != true {
		t.Fatalf("result changed: %v", payloads["tool_result"])
	}
	styles := payloads["completion"]["personalized_styles"].([]any)
	style := styles[0].(map[string]any)["prompt"].(string)
	if !strings.Contains(style, r.System) || strings.Contains(style, "input_schema") || strings.Contains(style, "<tool_call") {
		t.Fatal("system instructions lost or tool schemas were put in text")
	}
	if len(payloads["completion"]["attachments"].([]any)) != 0 {
		t.Fatal("system instructions must not create a downloadable context attachment")
	}
}

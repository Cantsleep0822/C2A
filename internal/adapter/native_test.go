package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/internal/service"
	"github.com/anthropics/anthropic-sdk-go"
	anto "github.com/anthropics/anthropic-sdk-go/option"
	"github.com/gin-gonic/gin"
	"github.com/openai/openai-go/v3"
	aio "github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
	"gopkg.in/yaml.v3"
)

func legacyTestMode(t *testing.T) {
	t.Helper()
	before, _ := yaml.Marshal(config.Get())
	_ = config.ConfigurePersistence([]byte("tool_mode: legacy\n"), nil)
	t.Cleanup(func() { _ = config.ConfigurePersistence(before, nil) })
}

func nativeStub(t *testing.T) {
	t.Helper()
	old := runNative
	t.Cleanup(func() { runNative = old })
	runNative = func(_ context.Context, r service.NativeRequest, emit func(service.NativeEvent)) (service.NativeTurn, error) {
		if len(r.Results) > 0 {
			if r.Results[0].ID != "upstream-call-1" {
				t.Errorf("call ID was changed: %s", r.Results[0].ID)
			}
			out := service.NativeTurn{SessionID: "ns-test", StopReason: "end_turn", Blocks: []service.NativeBlock{{Type: "text", Text: "finished"}}}
			if emit != nil {
				emit(service.NativeEvent{Type: "ready", SessionID: out.SessionID})
				emit(service.NativeEvent{Type: "start", Block: out.Blocks[0]})
				emit(service.NativeEvent{Type: "stop", Block: out.Blocks[0]})
			}
			return out, nil
		}
		if len(r.Tools) != 1 || r.Tools[0]["name"] != "echo" {
			t.Errorf("schemas not forwarded: %v", r.Tools)
		}
		if strings.Contains(r.Text, "input_schema") || strings.Contains(r.Text, "<tool_call") {
			t.Error("prompt simulation used")
		}
		b := service.NativeBlock{Type: "tool_use", ID: "upstream-call-1", Name: "echo", Input: json.RawMessage(`{"value":"hello"}`)}
		if emit != nil {
			emit(service.NativeEvent{Type: "ready", SessionID: "ns-test"})
			emit(service.NativeEvent{Type: "start", Block: service.NativeBlock{Type: b.Type, ID: b.ID, Name: b.Name, Input: json.RawMessage(`{}`)}})
			emit(service.NativeEvent{Type: "delta", Delta: map[string]any{"type": "input_json_delta", "partial_json": `{"value":`}})
			emit(service.NativeEvent{Type: "delta", Delta: map[string]any{"type": "input_json_delta", "partial_json": `"hello"}`}})
			emit(service.NativeEvent{Type: "stop", Block: b})
		}
		return service.NativeTurn{SessionID: "ns-test", Blocks: []service.NativeBlock{b}, StopReason: "tool_use"}, nil
	}
}

func TestNativeAPIFormatsAndToolResultWithoutTools(t *testing.T) {
	nativeStub(t)
	for _, endpoint := range []string{"messages", "chat/completions", "responses"} {
		for _, stream := range []bool{false, true} {
			t.Run(endpoint+map[bool]string{false: "-json", true: "-sse"}[stream], func(t *testing.T) {
				body := map[string]any{"model": "claude-sonnet-test", "stream": stream, "tools": []any{map[string]any{"name": "echo", "input_schema": map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}, "required": []string{"value"}}}}}
				handler := AnthropicMessages
				if endpoint == "responses" {
					body["input"] = "echo"
					handler = OpenAIResponses
				} else {
					body["messages"] = []map[string]any{{"role": "user", "content": "echo"}}
					if endpoint == "chat/completions" {
						handler = OpenAIChat
					}
				}
				data, _ := json.Marshal(body)
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest("POST", "/v1/"+endpoint, strings.NewReader(string(data)))
				handler(c)
				if w.Code != 200 || !strings.Contains(w.Body.String(), "upstream-call-1") || w.Header().Get("X-Tool-Protocol") != "native-web" || w.Header().Get("X-Native-Session-ID") != "ns-test" {
					t.Fatalf("bad response: %d %v %s", w.Code, w.Header(), w.Body.String())
				}
				delete(body, "tools")
				switch endpoint {
				case "messages":
					body["messages"] = []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "upstream-call-1", "content": "ok"}}}}
				case "chat/completions":
					body["messages"] = []any{map[string]any{"role": "tool", "tool_call_id": "upstream-call-1", "content": "ok"}}
				case "responses":
					body["input"] = []any{map[string]any{"type": "function_call_output", "call_id": "upstream-call-1", "output": "ok"}}
				}
				data, _ = json.Marshal(body)
				w = httptest.NewRecorder()
				c, _ = gin.CreateTestContext(w)
				c.Request = httptest.NewRequest("POST", "/v1/"+endpoint, strings.NewReader(string(data)))
				handler(c)
				if w.Code != 200 || !strings.Contains(w.Body.String(), "finished") {
					t.Fatalf("result continuation failed: %s", w.Body.String())
				}
			})
		}
	}
}

func TestNativeSchemasPreservedAndUnsupportedControlsRejected(t *testing.T) {
	raw := json.RawMessage(`[{"type":"function","function":{"name":"echo","description":"full description","parameters":{"type":"object","properties":{"nested":{"oneOf":[{"type":"string"},{"type":"integer"}]}},"additionalProperties":false}}}]`)
	tools, _, err := nativeTools(raw)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(tools)
	if !strings.Contains(string(data), "oneOf") || !strings.Contains(string(data), `"additionalProperties":false`) {
		t.Fatal("schema was simplified")
	}
	if err = checkNativeOptions(json.RawMessage(`{"tool_choice":"required"}`)); err == nil {
		t.Fatal("unverified tool choice silently accepted")
	}
	if err = checkNativeOptions(json.RawMessage(`{"tool_choice":{"type":"auto"}}`)); err != nil {
		t.Fatal(err)
	}
}

func TestNativeFailureDoesNotFallBack(t *testing.T) {
	old := runNative
	t.Cleanup(func() { runNative = old })
	runNative = func(context.Context, service.NativeRequest, func(service.NativeEvent)) (service.NativeTurn, error) {
		return service.NativeTurn{}, &service.NativeError{Status: 409, Code: "native_session_lost", Message: "expired"}
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"lost","content":"ok"}]}]}`))
	AnthropicMessages(c)
	if w.Code != 422 || w.Header().Get("x-should-retry") != "false" || !strings.Contains(w.Body.String(), "native_session_lost") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestNativeSDKDoesNotRetryPermanentConflict(t *testing.T) {
	var calls atomic.Int32
	router := gin.New()
	router.POST("/v1/messages", func(c *gin.Context) {
		calls.Add(1)
		nativeAPIError(c, &service.NativeError{Status: 409, Code: "native_session_lost", Message: "expired"})
	})
	server := httptest.NewServer(router)
	defer server.Close()
	client := anthropic.NewClient(anto.WithBaseURL(server.URL), anto.WithAPIKey("fixture"), anto.WithMaxRetries(2))
	_, err := client.Messages.New(context.Background(), anthropic.MessageNewParams{Model: "test", MaxTokens: 8, Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("test"))}})
	if err == nil || calls.Load() != 1 {
		t.Fatalf("permanent conflict retried: %d %v", calls.Load(), err)
	}
}

func TestNativeSDKPermanentFailureSurvivesStrippedRetryHeaders(t *testing.T) {
	for _, endpoint := range []string{"messages", "chat/completions", "responses"} {
		for _, failure := range []service.NativeError{
			{Status: 422, Code: "native_session_failed", Message: "Original tool stream closed after usage_limit", NoRetry: true, CauseCode: "upstream_rate_limited", CauseStatus: 429},
			{Status: 409, Code: "native_session_failed", Message: "expired"},
			{Status: 409, Code: "native_session_lost", Message: "lost"},
			{Status: 409, Code: "native_result_replayed", Message: "already consumed"},
		} {
			t.Run(fmt.Sprintf("%s/%s/%d", endpoint, failure.Code, failure.Status), func(t *testing.T) {
				var calls atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					recorded := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorded)
					c.Request = r
					nativeAPIError(c, &failure)
					// Model a relay that does not propagate x-should-retry.
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(recorded.Code)
					_, _ = w.Write(recorded.Body.Bytes())
				}))
				defer server.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				var err error
				if endpoint == "messages" {
					client := anthropic.NewClient(anto.WithBaseURL(server.URL), anto.WithAPIKey("fixture"), anto.WithMaxRetries(2))
					_, err = client.Messages.New(ctx, anthropic.MessageNewParams{Model: "test", MaxTokens: 8, Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("test"))}})
				} else {
					client := openai.NewClient(aio.WithBaseURL(server.URL+"/v1"), aio.WithAPIKey("fixture"), aio.WithMaxRetries(2))
					if endpoint == "responses" {
						_, err = client.Responses.New(ctx, responses.ResponseNewParams{Model: "test", Input: responses.ResponseNewParamsInputUnion{OfString: openai.String("test")}})
					} else {
						_, err = client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{Model: "test", Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("test")}})
					}
				}
				if err == nil || calls.Load() != 1 || !strings.Contains(err.Error(), failure.Code) {
					t.Fatalf("terminal failure was retried or lost: calls=%d err=%v", calls.Load(), err)
				}
			})
		}
	}
}

func TestNativeStatusSeparatesUnrecoverableAndBusySessions(t *testing.T) {
	for _, path := range []string{"/v1/messages", "/v1/chat/completions", "/v1/responses"} {
		for _, tc := range []struct {
			code   string
			status int
			retry  string
		}{
			{"native_session_failed", 422, "false"},
			{"native_session_lost", 422, "false"},
			{"native_result_replayed", 422, "false"},
			{"native_session_busy", 409, ""},
		} {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, path, nil)
			nativeAPIError(c, &service.NativeError{Status: 409, Code: tc.code, Message: "diagnosis"})
			if w.Code != tc.status || w.Header().Get("x-should-retry") != tc.retry || w.Header().Get("X-Native-Error") != tc.code {
				t.Fatalf("wrong status or retry classification for %s: %d %v", tc.code, w.Code, w.Header())
			}
		}
	}
}

// Run the real manager, HTTP handler and official SDK against a live pipe.
// The simulated website refuses to finish until the client's result arrives.
type discoveryBackend struct {
	input      json.RawMessage
	results    chan service.NativeResult
	opens      atomic.Int32
	submits    atomic.Int32
	toolName   string
	wantEffort string
	lastResult atomic.Pointer[service.NativeResult]
	exhausted  bool
}

func (b *discoveryBackend) Open(ctx context.Context, _ string, r service.NativeRequest) (io.ReadCloser, error) {
	if b.wantEffort != "" && r.Thinking.Effort != b.wantEffort {
		return nil, fmt.Errorf("effort was not preserved")
	}
	name := b.toolName
	if name == "" {
		name = "Write"
	}
	b.opens.Add(1)
	reader, writer := io.Pipe()
	go func() { <-ctx.Done(); writer.CloseWithError(ctx.Err()) }()
	go func() {
		defer writer.Close()
		send := func(event any) { data, _ := json.Marshal(event); fmt.Fprintf(writer, "data: %s\n\n", data) }
		send(map[string]any{"type": "message_start", "message": map[string]any{"uuid": "parent-write"}})
		send(map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use", "id": "internal-search", "name": "tool_search", "input": map[string]any{"query": "Write"}}})
		send(map[string]any{"type": "content_block_stop", "index": 0})
		send(map[string]any{"type": "content_block_start", "index": 1, "content_block": map[string]any{"type": "tool_result", "tool_use_id": "internal-search", "content": []any{map[string]any{"type": "tool_reference", "tool_name": "Write"}}}})
		send(map[string]any{"type": "content_block_stop", "index": 1})
		send(map[string]any{"type": "content_block_start", "index": 7, "content_block": map[string]any{"type": "tool_use", "id": "large-write", "name": name, "input": map[string]any{}}})
		send(map[string]any{"type": "content_block_delta", "index": 7, "delta": map[string]any{"type": "tool_use_block_update_delta", "message": "Working", "future_field": true, "input": map[string]any{"do_not_execute": true}}})
		runes := []rune(string(b.input))
		for len(runes) > 0 {
			n := min(97, len(runes))
			send(map[string]any{"type": "content_block_delta", "index": 7, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(runes[:n])}})
			runes = runes[n:]
		}
		send(map[string]any{"type": "content_block_stop", "index": 7})
		select {
		case <-ctx.Done():
			return
		case <-b.results:
		}
		if b.exhausted {
			send(map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "usage_limit"}})
			send(map[string]any{"type": "message_stop"})
			return
		}
		send(map[string]any{"type": "content_block_delta", "index": 7, "delta": map[string]any{"type": "tool_use_block_update_delta", "display_content": map[string]any{"status": "complete"}}})
		send(map[string]any{"type": "content_block_start", "index": 8, "content_block": map[string]any{"type": "text", "text": "file received"}})
		send(map[string]any{"type": "content_block_stop", "index": 8})
		send(map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn"}})
		send(map[string]any{"type": "message_stop"})
	}()
	return reader, nil
}
func (b *discoveryBackend) Submit(ctx context.Context, result service.NativeResult) error {
	if result.ID != "large-write" {
		return fmt.Errorf("incorrect ID")
	}
	b.submits.Add(1)
	b.lastResult.Store(&result)
	select {
	case b.results <- result:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (b *discoveryBackend) Close() {}

func TestNativeSDKLargeWriteAndLateMCPDiscovery(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprint(streaming), func(t *testing.T) {
			input, _ := json.Marshal(map[string]any{"file_path": `D:\Test\pelican-bicycle.html`, "content": strings.Repeat("<svg>鹈鹕 \\\"\n</svg>", 1500)})
			backend := &discoveryBackend{input: input, results: make(chan service.NativeResult)}
			manager := service.NewNativeManager(func() []repository.Account {
				return []repository.Account{{Email: "fixture", Status: "active", SubscriptionPlan: "claude_free", Cookies: map[string]string{"sessionKey": "test-only"}, Models: []repository.AccountModel{{ID: "claude-sonnet-test"}}}}
			}, func(context.Context, string, string) (service.NativeBackend, error) { return backend, nil })
			defer manager.Close()
			old := runNative
			runNative = manager.Run
			t.Cleanup(func() { runNative = old })
			router := gin.New()
			router.POST("/v1/messages", AnthropicMessages)
			server := httptest.NewServer(router)
			defer server.Close()
			client := anthropic.NewClient(anto.WithBaseURL(server.URL), anto.WithAPIKey("fixture"), anto.WithMaxRetries(0))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			params := anthropic.MessageNewParams{Model: "claude-sonnet-test", MaxTokens: 8192, Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("write a pelican animation"))}, Tools: []anthropic.ToolUnionParam{anthropic.ToolUnionParamOfTool(anthropic.ToolInputSchemaParam{Properties: map[string]any{"file_path": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}}, "Write")}}
			call := func() anthropic.Message {
				if !streaming {
					msg, err := client.Messages.New(ctx, params)
					if err != nil {
						t.Fatal(err)
					}
					return *msg
				}
				stream := client.Messages.NewStreaming(ctx, params)
				defer stream.Close()
				var msg anthropic.Message
				for stream.Next() {
					if err := msg.Accumulate(stream.Current()); err != nil {
						t.Fatal(err)
					}
				}
				if stream.Err() != nil {
					t.Fatal(stream.Err())
				}
				return msg
			}
			first := call()
			if string(first.StopReason) != "tool_use" || len(first.Content) != 1 || string(first.Content[0].AsToolUse().Input) != string(input) {
				t.Fatal("large tool was delayed, corrupted or lost")
			}
			params.Messages = append(params.Messages, first.ToParam(), anthropic.NewUserMessage(anthropic.NewToolResultBlock("large-write", "File created successfully", false)), anthropic.NewUserMessage(anthropic.NewTextBlock("MCP tools are now ready")))
			params.Tools = append(params.Tools, anthropic.ToolUnionParamOfTool(anthropic.ToolInputSchemaParam{Properties: map[string]any{"query": map[string]any{"type": "string"}}}, "mcp__search"))
			final := call()
			if string(final.StopReason) != "end_turn" || final.Content[0].Text != "file received" || backend.opens.Load() != 1 {
				t.Fatalf("continuation failed: %+v", final)
			}
		})
	}
}

func TestNativeUsageLimitAfterToolAcrossAPIFormats(t *testing.T) {
	for _, tc := range []struct {
		endpoint     string
		handler      gin.HandlerFunc
		call, result string
	}{
		{"messages", AnthropicMessages,
			`"messages":[{"role":"user","content":"run the environment check"}],"tools":[{"name":"Bash","input_schema":{"type":"object"}}]`,
			`"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"large-write","content":"completed"}]}]`},
		{"chat/completions", OpenAIChat,
			`"messages":[{"role":"user","content":"run the environment check"}],"tools":[{"type":"function","function":{"name":"Bash","parameters":{"type":"object"}}}]`,
			`"messages":[{"role":"tool","tool_call_id":"large-write","content":"completed"}]`},
		{"responses", OpenAIResponses,
			`"input":"run the environment check","tools":[{"type":"function","name":"Bash","parameters":{"type":"object"}}]`,
			`"input":[{"type":"function_call_output","call_id":"large-write","output":"completed"}]`},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			backend := &discoveryBackend{input: json.RawMessage(`{"command":"printf fixture"}`), toolName: "Bash", results: make(chan service.NativeResult), exhausted: true}
			manager := service.NewNativeManager(func() []repository.Account {
				return []repository.Account{{Email: "fixture", Status: "active", SubscriptionPlan: "claude_free", Cookies: map[string]string{"sessionKey": "test-only"}, Models: []repository.AccountModel{{ID: "claude-sonnet-test"}}}}
			}, func(context.Context, string, string) (service.NativeBackend, error) { return backend, nil })
			t.Cleanup(manager.Close)
			old := runNative
			runNative = manager.Run
			t.Cleanup(func() { runNative = old })
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			request := func(fields string) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				body := `{"model":"claude-sonnet-test","stream":true,` + fields + `}`
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+tc.endpoint, strings.NewReader(body)).WithContext(ctx)
				tc.handler(c)
				return w
			}
			first := request(tc.call)
			session := first.Header().Get("X-Native-Session-ID")
			if first.Code != 200 || session == "" || !strings.Contains(first.Body.String(), "large-write") {
				t.Fatalf("tool was not delivered: %d %s", first.Code, first.Body.String())
			}
			for range 2 {
				w := request(tc.result)
				if w.Code != 422 || w.Header().Get("X-Native-Session-ID") != session || w.Header().Get("X-Should-Retry") != "false" || w.Header().Get("Retry-After") != "" ||
					!strings.Contains(w.Body.String(), `"type":"invalid_request_error"`) || !strings.Contains(w.Body.String(), `"code":"native_session_failed"`) ||
					!strings.Contains(w.Body.String(), `"cause":{"code":"upstream_rate_limited","status":429}`) || !strings.Contains(w.Body.String(), `"retryable":false`) {
					t.Fatalf("lost quota or retry disposition: %d %v %s", w.Code, w.Header(), w.Body.String())
				}
			}
			if backend.opens.Load() != 1 || backend.submits.Load() != 1 || backend.lastResult.Load().Content != "completed" {
				t.Fatal("receipt was changed or submitted more than once")
			}
		})
	}
}

func TestNativeOmittedAndEmptyToolsRemainDistinct(t *testing.T) {
	for _, extra := range []string{"", `,"tools":[]`} {
		raw := json.RawMessage(`{"messages":[{"role":"user","content":"hi"}]` + extra + `}`)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(string(raw)))
		r, err := prepareNative(c, raw, "messages", "test")
		if err != nil || r.ToolsProvided != (extra != "") || (extra == "" && r.Tools != nil) {
			t.Fatalf("tools presence lost: %+v %v", r, err)
		}
	}
}

func TestNativeClaudeCodeSystemSuffixToolRoundTrip(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprint(streaming), func(t *testing.T) {
			backend := &discoveryBackend{input: json.RawMessage(`{"file_path":"alpha.txt","content":"ALPHA_OK"}`), results: make(chan service.NativeResult)}
			manager := service.NewNativeManager(func() []repository.Account {
				return []repository.Account{{Email: "fixture", Status: "active", SubscriptionPlan: "claude_free", Cookies: map[string]string{"sessionKey": "test-only"}, Models: []repository.AccountModel{{ID: "claude-sonnet-test"}}}}
			}, func(context.Context, string, string) (service.NativeBackend, error) { return backend, nil })
			t.Cleanup(manager.Close)
			old := runNative
			runNative = manager.Run
			t.Cleanup(func() { runNative = old })
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			// Shape captured from Claude Code 2.1.310 ultracode. The environment
			// remains in history; a changing budget system message is appended.
			body := map[string]any{
				"model": "claude-sonnet-test", "stream": streaming,
				"system":   "x-anthropic-billing-header: cc_version=fixture;\nYou are a Claude agent, built on Anthropic's Claude Agent SDK.",
				"tools":    []any{map[string]any{"name": "Write", "input_schema": map[string]any{"type": "object"}}},
				"messages": []any{map[string]any{"role": "user", "content": "write a test file"}, map[string]any{"role": "system", "content": "Environment: test directory only"}},
			}
			request := func() *httptest.ResponseRecorder {
				raw, _ := json.Marshal(body)
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(string(raw))).WithContext(ctx)
				AnthropicMessages(c)
				return w
			}
			first := request()
			if first.Code != 200 || !strings.Contains(first.Body.String(), "large-write") {
				t.Fatalf("first tool failed: %d %s", first.Code, first.Body.String())
			}
			body["messages"] = append(body["messages"].([]any),
				map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "large-write", "name": "Write", "input": map[string]any{}}}},
				map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "large-write", "content": "File created successfully", "is_error": false}}},
				map[string]any{"role": "system", "content": []any{map[string]any{"type": "text", "text": "<total_tokens>14990295 tokens left</total_tokens>", "cache_control": map[string]any{"type": "ephemeral"}}}},
			)
			originalSystem := body["system"]
			body["system"] = originalSystem.(string) + "\nChanged instruction."
			conflict := request()
			if conflict.Code != 409 || !strings.Contains(conflict.Body.String(), "native_session_mismatch") || backend.submits.Load() != 0 {
				t.Fatalf("changed instructions were ignored or receipt submitted: %d %s", conflict.Code, conflict.Body.String())
			}
			body["system"] = originalSystem
			final := request()
			if final.Code != 200 || !strings.Contains(final.Body.String(), "file received") || backend.opens.Load() != 1 || backend.submits.Load() != 1 || backend.lastResult.Load().Content != "File created successfully" {
				t.Fatalf("system suffix lost receipt or changed session: %d %s", final.Code, final.Body.String())
			}
			// Real changes to instructions still cannot be applied to an open
			// completion; metadata handling must not discard arbitrary text.
			if got := nativeSystemInstructions("<total_tokens>3 tokens left</total_tokens>\nNever edit outside the test directory.", true); got != "Never edit outside the test directory." {
				t.Fatalf("actual instruction lost: %q", got)
			}
			if got := nativeSystemInstructions("<total_tokens>3 tokens left</total_tokens>", false); got == "" {
				t.Fatal("non-Claude caller text was discarded")
			}
		})
	}
}

func TestNativeInstructionMessagesDoNotHideCurrentTurn(t *testing.T) {
	for _, endpoint := range []string{"messages", "chat/completions", "responses"} {
		key := "messages"
		if endpoint == "responses" {
			key = "input"
		}
		body := map[string]any{key: []any{
			map[string]any{"role": "user", "content": "earlier"},
			map[string]any{"role": "assistant", "content": "earlier answer"},
			map[string]any{"role": "user", "content": "current turn"},
			map[string]any{"role": "system", "content": "Keep the real instruction."},
		}}
		raw, _ := json.Marshal(body)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/"+endpoint, nil)
		c.Request.Header.Set("X-Native-Session-ID", "fixture")
		r, err := prepareNative(c, raw, endpoint, "test")
		if err != nil || r.Text != "current turn" || r.System != "Keep the real instruction." || len(r.Results) != 0 {
			t.Fatalf("%s misplaced instructions/current turn: %+v %v", endpoint, r, err)
		}
	}
}

func TestNativeSystemSuffixDoesNotReplayHistoricalResults(t *testing.T) {
	for _, endpoint := range []string{"messages", "chat/completions", "responses"} {
		key := "messages"
		call := func(id string) any {
			switch endpoint {
			case "messages":
				return map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": id, "name": "echo", "input": map[string]any{}}}}
			case "chat/completions":
				return map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "echo", "arguments": "{}"}}}}
			default:
				return map[string]any{"type": "function_call", "call_id": id, "name": "echo", "arguments": "{}"}
			}
		}
		result := func(id string) any {
			switch endpoint {
			case "messages":
				return map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": "done"}}}
			case "chat/completions":
				return map[string]any{"role": "tool", "tool_call_id": id, "content": "done"}
			default:
				return map[string]any{"type": "function_call_output", "call_id": id, "output": "done"}
			}
		}
		if endpoint == "responses" {
			key = "input"
		}
		items := []any{call("old"), result("old"), call("current"),
			map[string]any{"role": "system", "content": "Keep this real instruction."}, result("current"),
			map[string]any{"role": "developer", "content": "Keep this instruction too."}}
		prepare := func() (service.NativeRequest, error) {
			raw, _ := json.Marshal(map[string]any{key: items})
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+endpoint, nil)
			return prepareNative(c, raw, endpoint, "test")
		}
		r, err := prepare()
		if err != nil || len(r.Results) != 1 || r.Results[0].ID != "current" || r.ResultContext != "" || r.ResultFollowup != "" ||
			r.System != "Keep this real instruction.\n\nKeep this instruction too." {
			t.Fatalf("%s replayed a result or misplaced instructions: %+v %v", endpoint, r, err)
		}
		items = append(items, map[string]any{"role": "assistant", "content": "finished"},
			map[string]any{"role": "user", "content": "next turn"}, map[string]any{"role": "system", "content": "Last instruction."})
		r, err = prepare()
		if err != nil || len(r.Results) != 0 || r.Text != "next turn" {
			t.Fatalf("%s resubmitted old receipts on a new turn: %+v %v", endpoint, r, err)
		}
	}
}

func TestNativeHeartbeatCancellationRetainsCorrelation(t *testing.T) {
	old := runNative
	t.Cleanup(func() { runNative = old })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release, finished := make(chan struct{}), make(chan struct{})
	runNative = func(ctx context.Context, _ service.NativeRequest, emit func(service.NativeEvent)) (service.NativeTurn, error) {
		defer close(finished)
		emit(service.NativeEvent{Type: "ready", SessionID: "test-session", Account: "test-account", ConversationID: "test-conversation"})
		cancel()
		<-release // Make the handler take the cancellation path before cleanup finishes.
		return service.NativeTurn{}, ctx.Err()
	}
	out, err := runNativeWithHeartbeat(ctx, service.NativeRequest{}, func(service.NativeEvent) {}, func() {})
	close(release)
	<-finished
	if err == nil || out.SessionID != "test-session" || out.Account != "test-account" || out.ConversationID != "test-conversation" {
		t.Fatalf("cancelled stream lost its correlation: %+v %v", out, err)
	}
	if failure, ok := err.(*service.NativeError); !ok || failure.Status != 499 {
		t.Fatalf("cancellation was misclassified: %v", err)
	}
}

func TestNativeErrorsKeepSDKTypesAndActionableCodes(t *testing.T) {
	for _, tc := range []struct {
		status    int
		code, typ string
		retry     int
		noRetry   bool
	}{
		{429, "native_accounts_busy", "rate_limit_error", 2, false},
		{429, "native_accounts_cooling_down", "rate_limit_error", 60, false},
		{429, "native_account_rate_limited", "rate_limit_error", 21600, false},
		{429, "native_quota_exceeded", "rate_limit_error", 604800, false},
		{429, "upstream_rate_limited", "rate_limit_error", 60, true},
		{422, "native_session_failed", "invalid_request_error", 0, true},
		{404, "native_model_unavailable", "not_found_error", 0, false},
		{503, "native_database_unavailable", "overloaded_error", 5, false},
		{503, "native_accounts_missing", "overloaded_error", 0, false},
	} {
		t.Run(tc.code, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Set("request_id", "req-test")
			err := &service.NativeError{Status: tc.status, Code: tc.code, Message: "diagnosis", RetryAfter: tc.retry, NoRetry: tc.noRetry, Details: map[string]int{"total": 1}}
			if tc.code == "native_session_failed" {
				err.CauseCode, err.CauseStatus = "upstream_rate_limited", 429
			}
			nativeAPIError(c, err)
			var response struct {
				RequestID string `json:"request_id"`
				Error     struct {
					Type, Code, Message string
					Details             map[string]int
				}
			}
			if json.Unmarshal(w.Body.Bytes(), &response) != nil || w.Code != tc.status || response.Error.Type != tc.typ || response.Error.Code != tc.code || response.RequestID != "req-test" || response.Error.Details["total"] != 1 {
				t.Fatalf("bad error: %d %s", w.Code, w.Body.String())
			}
			if (tc.retry > 0 && !tc.noRetry) != (w.Header().Get("Retry-After") != "") || tc.noRetry != (w.Header().Get("X-Should-Retry") == "false") || w.Header().Get("X-Native-Error") != tc.code {
				t.Fatalf("bad error headers: %v", w.Header())
			}
			if err.CauseCode != "" && !strings.Contains(w.Body.String(), `"cause":{"code":"upstream_rate_limited","status":429}`) {
				t.Fatal("HTTP error lost the upstream cause")
			}
			for _, endpoint := range []string{"messages", "chat/completions", "responses"} {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				out := newNativeOutput(c, endpoint, "claude-sonnet-test")
				out.fail(err)
				if err.CauseCode != "" && !strings.Contains(w.Body.String(), `"cause":{"code":"upstream_rate_limited","status":429}`) {
					t.Fatalf("%s stream error lost the upstream cause", endpoint)
				}
				if !strings.Contains(w.Body.String(), tc.typ) || !strings.Contains(w.Body.String(), tc.code) ||
					strings.Contains(w.Body.String(), `"retryable":false`) != tc.noRetry || strings.Contains(w.Body.String(), `"retry_after":`) != (tc.retry > 0 && !tc.noRetry) {
					t.Fatalf("stream diagnosis lost: %s", w.Body.String())
				}
			}
		})
	}
}

func TestNativeResultsPreserveContentAndUserContext(t *testing.T) {
	result := map[string]any{"type": "tool_result", "tool_use_id": "call-1", "content": []any{map[string]any{"type": "text", "text": "tool failed"}}, "is_error": true}
	prepare := func(blocks []any) (service.NativeRequest, error) {
		raw, _ := json.Marshal(map[string]any{"messages": []any{map[string]any{"role": "user", "content": blocks}}})
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/messages", strings.NewReader(string(raw)))
		return prepareNative(c, raw, "messages", "claude-sonnet-test")
	}
	r, err := prepare([]any{result})
	if err != nil || len(r.Results) != 1 || !r.Results[0].IsError {
		t.Fatalf("result flags changed: %+v %v", r.Results, err)
	}
	content, _ := json.Marshal(r.Results[0].Content)
	if string(content) != `[{"text":"tool failed","type":"text"}]` {
		t.Fatalf("result content changed: %s", content)
	}
	r, err = prepare([]any{result, map[string]any{"type": "text", "text": "additional instructions"}})
	if err != nil || r.ResultContext != "additional instructions" || len(r.Results) != 1 {
		t.Fatalf("additional user text was lost: %+v %v", r, err)
	}
	if _, err = prepare([]any{result, map[string]any{"type": "image", "source": map[string]any{"type": "url", "url": "https://example.test/image.png"}}}); err == nil {
		t.Fatal("unsupported accompanying image was silently discarded")
	}
}

func TestNativeOfficialSDKStreamParsing(t *testing.T) {
	nativeStub(t)
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.POST("/v1/messages", AnthropicMessages)
	r.POST("/v1/chat/completions", OpenAIChat)
	r.POST("/v1/responses", OpenAIResponses)
	server := httptest.NewServer(r)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ant := anthropic.NewClient(anto.WithBaseURL(server.URL), anto.WithAPIKey("test"))
	stream := ant.Messages.NewStreaming(ctx, anthropic.MessageNewParams{Model: "claude-sonnet-test", MaxTokens: 128, Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("echo"))}, Tools: []anthropic.ToolUnionParam{anthropic.ToolUnionParamOfTool(anthropic.ToolInputSchemaParam{Properties: map[string]any{"value": map[string]any{"type": "string"}}}, "echo")}})
	var message anthropic.Message
	for stream.Next() {
		if err := message.Accumulate(stream.Current()); err != nil {
			t.Fatal(err)
		}
	}
	if stream.Err() != nil {
		t.Fatal(stream.Err())
	}
	if len(message.Content) != 1 || message.Content[0].AsToolUse().ID != "upstream-call-1" || string(message.Content[0].AsToolUse().Input) != `{"value":"hello"}` {
		t.Fatalf("bad Anthropic SDK message: %+v", message)
	}
	ai := openai.NewClient(aio.WithBaseURL(server.URL+"/v1"), aio.WithAPIKey("test"))
	chat := ai.Chat.Completions.NewStreaming(ctx, openai.ChatCompletionNewParams{Model: "claude-sonnet-test", Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("echo")}, Tools: []openai.ChatCompletionToolUnionParam{openai.ChatCompletionFunctionTool(openai.FunctionDefinitionParam{Name: "echo", Parameters: openai.FunctionParameters{"type": "object"}})}})
	var acc openai.ChatCompletionAccumulator
	for chat.Next() {
		acc.AddChunk(chat.Current())
	}
	if chat.Err() != nil {
		t.Fatal(chat.Err())
	}
	if len(acc.Choices) != 1 || len(acc.Choices[0].Message.ToolCalls) != 1 || acc.Choices[0].Message.ToolCalls[0].Function.Arguments != `{"value":"hello"}` {
		t.Fatalf("bad OpenAI SDK accumulation: %+v", acc)
	}
}

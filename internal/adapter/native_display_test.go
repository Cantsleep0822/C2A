package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/openai/openai-go/v3"
	aio "github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"
)

// Use the official OpenAI SDK, real HTTP adapter and session manager; only the
// website is simulated. The same connection waits for the original call result.
func TestNativeOpenAISDKDisplayUpdatesRoundTrip(t *testing.T) {
	for _, endpoint := range []string{"chat", "responses"} {
		for _, streaming := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", endpoint, streaming), func(t *testing.T) {
				input, _ := json.Marshal(map[string]any{"url": "https://example.com", "prompt": strings.Repeat("总结中文 \"quote\"\n", 3000)})
				b := &discoveryBackend{input: input, toolName: "WebFetch", wantEffort: "xhigh", results: make(chan service.NativeResult)}
				manager := service.NewNativeManager(func() []repository.Account {
					return []repository.Account{{Email: "fixture", Status: "active", SubscriptionPlan: "claude_free", Cookies: map[string]string{"sessionKey": "test-only"}, Models: []repository.AccountModel{{ID: "claude-sonnet-test"}}}}
				}, func(context.Context, string, string) (service.NativeBackend, error) { return b, nil })
				defer manager.Close()
				old := runNative
				runNative = manager.Run
				t.Cleanup(func() { runNative = old })
				router := gin.New()
				router.POST("/v1/chat/completions", OpenAIChat)
				router.POST("/v1/responses", OpenAIResponses)
				server := httptest.NewServer(router)
				defer server.Close()
				client := openai.NewClient(aio.WithBaseURL(server.URL+"/v1"), aio.WithAPIKey("fixture"), aio.WithMaxRetries(0))
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if endpoint == "chat" {
					params := openai.ChatCompletionNewParams{Model: "claude-sonnet-test", Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("fetch")}, Tools: []openai.ChatCompletionToolUnionParam{openai.ChatCompletionFunctionTool(openai.FunctionDefinitionParam{Name: "WebFetch", Parameters: openai.FunctionParameters{"type": "object"}})}}
					call := func() openai.ChatCompletion {
						if !streaming {
							msg, err := client.Chat.Completions.New(ctx, params, aio.WithJSONSet("reasoning_effort", "xhigh"))
							if err != nil {
								t.Fatal(err)
							}
							return *msg
						}
						stream := client.Chat.Completions.NewStreaming(ctx, params, aio.WithJSONSet("reasoning_effort", "xhigh"))
						defer stream.Close()
						var acc openai.ChatCompletionAccumulator
						for stream.Next() {
							acc.AddChunk(stream.Current())
						}
						if stream.Err() != nil {
							t.Fatal(stream.Err())
						}
						return acc.ChatCompletion
					}
					first := call()
					if len(first.Choices) != 1 || len(first.Choices[0].Message.ToolCalls) != 1 {
						t.Fatalf("missing call: %s", first.RawJSON())
					}
					tool := first.Choices[0].Message.ToolCalls[0]
					if tool.ID != "large-write" || tool.Function.Name != "WebFetch" || tool.Function.Arguments != string(input) {
						t.Fatal("SDK call corrupted")
					}
					params.Messages = append(params.Messages, first.Choices[0].Message.ToParam(), openai.ToolMessage("result from client", tool.ID))
					final := call()
					if len(final.Choices) != 1 || final.Choices[0].Message.Content != "file received" {
						t.Fatal("same-stream continuation failed")
					}
				} else {
					params := responses.ResponseNewParams{Model: "claude-sonnet-test", Input: responses.ResponseNewParamsInputUnion{OfString: openai.String("fetch")}, Tools: []responses.ToolUnionParam{{OfFunction: &responses.FunctionToolParam{Name: "WebFetch", Parameters: map[string]any{"type": "object"}, Strict: openai.Bool(false)}}}}
					call := func() responses.Response {
						if !streaming {
							msg, err := client.Responses.New(ctx, params, aio.WithJSONSet("reasoning.effort", "xhigh"))
							if err != nil {
								t.Fatal(err)
							}
							return *msg
						}
						stream := client.Responses.NewStreaming(ctx, params, aio.WithJSONSet("reasoning.effort", "xhigh"))
						defer stream.Close()
						var msg responses.Response
						for stream.Next() {
							e := stream.Current()
							if e.Type == "response.completed" {
								msg = e.AsResponseCompleted().Response
							}
						}
						if stream.Err() != nil {
							t.Fatal(stream.Err())
						}
						return msg
					}
					first := call()
					if len(first.Output) != 1 || first.Output[0].Type != "function_call" {
						t.Fatalf("missing call: %s", first.RawJSON())
					}
					tool := first.Output[0].AsFunctionCall()
					if tool.CallID != "large-write" || tool.Name != "WebFetch" || tool.Arguments != string(input) {
						t.Fatal("Responses call corrupted")
					}
					params.Input = responses.ResponseNewParamsInputUnion{OfInputItemList: responses.ResponseInputParam{responses.ResponseInputItemParamOfFunctionCallOutput(tool.CallID, "result from client")}}
					if final := call(); final.OutputText() != "file received" {
						t.Fatal("Responses continuation failed")
					}
				}
				if b.opens.Load() != 1 || b.lastResult.Load() == nil || b.lastResult.Load().ID != "large-write" || b.lastResult.Load().Content != "result from client" {
					t.Fatal("tool result identity/content or connection changed")
				}
			})
		}
	}
}

func TestNativePublicContentOmitsDiagnosticUpdates(t *testing.T) {
	b := service.NativeBlock{Type: "server_tool_use", Name: "web_search", ID: "search", Input: json.RawMessage(`{}`)}
	b.Set("web_tool_updates", []any{map[string]any{"input": "diagnostic-only"}})
	for _, endpoint := range []string{"messages", "chat/completions", "responses"} {
		out := service.NativeTurn{Blocks: []service.NativeBlock{b}, StopReason: "end_turn"}
		raw, _ := json.Marshal(nativeObject(endpoint, "test", out, repository.TextUsage{}, "", 1))
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/", nil)
		n := newNativeOutput(c, endpoint, "test")
		n.event(service.NativeEvent{Type: "start", Block: b})
		n.event(service.NativeEvent{Type: "stop", Block: b})
		n.finish(out, repository.TextUsage{}, false)
		if strings.Contains(string(raw)+w.Body.String(), "diagnostic-only") {
			t.Fatal("web display metadata leaked to public API")
		}
	}
	public := service.PublicNativeBlocks([]service.NativeBlock{b})
	if public[0].Extra["web_tool_updates"] != nil || b.Extra["web_tool_updates"] == nil {
		t.Fatal("public filtering mutated diagnostics")
	}
}

func TestNativeSSEFailureKeepsRequestIDAndRetryAdvice(t *testing.T) {
	for _, endpoint := range []string{"messages", "chat/completions", "responses"} {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("request_id", "req-fixture")
		newNativeOutput(c, endpoint, "test").fail(&service.NativeError{Status: 502, Code: "native_protocol_error", Message: "invalid tool arguments"})
		if !strings.Contains(w.Body.String(), `"request_id":"req-fixture"`) || !strings.Contains(w.Body.String(), `"retryable":false`) {
			t.Fatal("SSE diagnosis lost")
		}
	}
}

func TestNativeStructuredOutputDoesNotSilentlyDegrade(t *testing.T) {
	const schema = `{"type":"object","properties":{"title":{"type":"string"}},"required":["title"],"additionalProperties":false}`
	for _, tc := range []struct {
		endpoint, fields string
		handler          gin.HandlerFunc
	}{
		{"chat/completions", `"messages":[{"role":"user","content":"Name the session"}],"response_format":{"type":"json_schema","json_schema":{"name":"title","strict":true,"schema":` + schema + `}}`, OpenAIChat},
		{"responses", `"input":"Name the session","text":{"format":{"type":"json_schema","name":"title","schema":` + schema + `}}`, OpenAIResponses},
		{"messages", `"max_tokens":256,"messages":[{"role":"user","content":"Name the session"}],"output_config":{"format":{"type":"json_schema","schema":` + schema + `}}`, AnthropicMessages},
	} {
		for _, stream := range []bool{false, true} {
			for _, valid := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stream=%v/valid=%v", tc.endpoint, stream, valid), func(t *testing.T) {
					old := runNative
					t.Cleanup(func() { runNative = old })
					runNative = func(_ context.Context, req service.NativeRequest, emit func(service.NativeEvent)) (service.NativeTurn, error) {
						if !req.CloseAfterTurn || len(req.Tools) != 1 || req.Tools[0]["name"] != nativeJSONOutputTool || strings.Contains(req.System, "additionalProperties") || strings.Contains(req.Text, "additionalProperties") {
							t.Error("formatted output did not pass the schema through the native tool channel")
						}
						if emit != nil {
							emit(service.NativeEvent{Type: "ready", SessionID: "ns-temporary"})
							emit(service.NativeEvent{Type: "start", Block: service.NativeBlock{Type: "text", Text: "unvalidated preamble"}})
						}
						input := json.RawMessage(`{"title":42}`)
						if valid {
							input = json.RawMessage(`{"title":"工具测试"}`)
						}
						return service.NativeTurn{SessionID: "ns-temporary", StopReason: "tool_use", Blocks: []service.NativeBlock{{Type: "tool_use", Name: nativeJSONOutputTool, ID: "private-format-call", Input: input}}}, nil
					}
					w := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(w)
					c.Request = httptest.NewRequest("POST", "/v1/"+tc.endpoint, strings.NewReader(fmt.Sprintf(`{"model":"test","stream":%v,%s}`, stream, tc.fields)))
					tc.handler(c)
					body := w.Body.String()
					if w.Header().Get("X-Native-Session-ID") != "" || strings.Contains(body, "private-format-call") || strings.Contains(body, "unvalidated preamble") {
						t.Fatalf("internal generation leaked into API response: %v %s", w.Header(), body)
					}
					if valid && (w.Code != 200 || !strings.Contains(body, `\"title\":\"工具测试\"`) || w.Header().Get("X-Structured-Output") != "validated-tool") {
						t.Fatalf("valid JSON object was not returned as text: %d %s", w.Code, body)
					}
					if !valid && (w.Code != 502 || !strings.Contains(body, "native_structured_output_invalid") || w.Header().Get("x-should-retry") != "false") {
						t.Fatalf("invalid schema output was not rejected: %d %s", w.Code, body)
					}
				})
			}
		}
	}
}

func TestNativeJSONSchemaReferencesStayLocal(t *testing.T) {
	for _, tc := range []struct {
		ref  string
		want bool
	}{
		{"#/$defs/title", true},
		{"https://schema.example/title", false},
		{"file:///unavailable-schema.json", false},
	} {
		format := json.RawMessage(fmt.Sprintf(`{"output_config":{"format":{"type":"json_schema","schema":{"type":"object","$defs":{"title":{"type":"string"}},"properties":{"title":{"$ref":%q}},"required":["title"]}}}}`, tc.ref))
		var r service.NativeRequest
		schema, err := prepareNativeJSONOutput(format, "messages", &r)
		if (err == nil) != tc.want || (schema != nil) != tc.want {
			t.Fatalf("unexpected result for %s: %v", tc.ref, err)
		}
	}
}

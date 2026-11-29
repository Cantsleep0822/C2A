package adapter

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"claude2api/internal/repository"
	"claude2api/internal/service"
	"github.com/anthropics/anthropic-sdk-go"
	anto "github.com/anthropics/anthropic-sdk-go/option"
	"github.com/gin-gonic/gin"
)

func TestBuiltinToolDescriptorsAndAliases(t *testing.T) {
	definitions := `[{"type":"web_search_20250305","name":"web_search","max_uses":3,"allowed_domains":["example.com"]},{"type":"web_fetch_20250910","name":"web_fetch","citations":{"enabled":true}},{"type":"code_execution_20250825","name":"code_execution"},{"type":"bash_20250124","name":"bash"},{"type":"text_editor_20250728","name":"str_replace_based_edit_tool"},{"type":"computer_20251124","name":"computer","display_width_px":1024,"display_height_px":768}]`
	tools, _, err := nativeTools(json.RawMessage(definitions))
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 6 || tools[0]["max_uses"] != float64(3) || tools[5]["display_width_px"] != float64(1024) {
		t.Fatal("native options lost")
	}
	tools, _, err = nativeTools(json.RawMessage(`[{"type":"web_search"},{"type":"code_interpreter","container":{"type":"auto"}}]`))
	if err != nil || len(tools) != 2 || tools[0]["type"] != "web_search_20250305" || tools[1]["name"] != "code_execution" {
		t.Fatalf("alias failed: %v %v", tools, err)
	}
	for _, raw := range []string{`[{"type":"file_search","vector_store_ids":["vs_1"]}]`, `[{"type":"code_interpreter","container":"cntr_1"}]`, `[{"type":"custom","name":"grammar","format":{"type":"grammar","syntax":"lark","definition":"start: WORD"}}]`, `[{"type":"bash_20250124","name":"bash","strict":true}]`, `[{"type":"web_search","external_web_access":false}]`} {
		if _, _, err := nativeTools(json.RawMessage(raw)); err == nil {
			t.Errorf("unsupported semantics silently accepted: %s", raw)
		}
	}
	tools, _, err = nativeTools(json.RawMessage(`[{"type":"custom","name":"original","custom":{"input_schema":{"type":"object","properties":{"value":{"type":"integer"}}}}}]`))
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(tools)
	if !strings.Contains(string(data), `"value"`) {
		t.Fatal("Clove custom schema replaced by free text wrapper")
	}
}

func serverOutputFixture() service.NativeTurn {
	call := service.NativeBlock{Type: "server_tool_use", ID: "search-1", Name: "web_search", Input: json.RawMessage(`{"query":"test"}`)}
	result := service.NativeBlock{Type: "web_search_tool_result"}
	result.Set("tool_use_id", "search-1")
	result.Set("content", []map[string]any{{"type": "web_search_result", "url": "https://example.com", "title": "Example", "encrypted_content": "original-encrypted"}})
	text := service.NativeBlock{Type: "text", Text: "Example"}
	text.Set("citations", []map[string]any{{"type": "web_search_result_location", "url": "https://example.com", "title": "Example", "cited_text": "Example", "encrypted_index": "original-index"}})
	return service.NativeTurn{SessionID: "ns-cloud", Blocks: []service.NativeBlock{call, result, text}, StopReason: "end_turn"}
}

func TestServerToolJSONAndSSEDoNotRequestClientExecution(t *testing.T) {
	out := serverOutputFixture()
	for _, endpoint := range []string{"messages", "chat/completions", "responses"} {
		t.Run(endpoint, func(t *testing.T) {
			obj := nativeObject(endpoint, "model", out, repository.TextUsage{}, "test", 1)
			raw, _ := json.Marshal(obj)
			if !strings.Contains(string(raw), "original-encrypted") {
				t.Fatal("result metadata dropped")
			}
			if endpoint != "messages" && strings.Contains(string(raw), `"tool_calls"`) {
				t.Fatal("cloud execution exposed as client call")
			}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("POST", "/", nil)
			n := newNativeOutput(c, endpoint, "model")
			for i, b := range out.Blocks {
				n.event(service.NativeEvent{Type: "start", Index: i, Block: b})
				n.event(service.NativeEvent{Type: "stop", Index: i, Block: b})
			}
			n.finish(out, repository.TextUsage{}, false)
			stream := w.Body.String()
			if !strings.Contains(stream, "original-encrypted") {
				t.Fatal("stream lost cloud result")
			}
			if endpoint != "messages" && strings.Contains(stream, `"tool_calls"`) {
				t.Fatal("stream requested client cloud execution")
			}
			if endpoint == "responses" && !strings.Contains(stream, "response.web_search_call.completed") {
				t.Fatal("search completion event missing")
			}
		})
	}
}

func TestOfficialAnthropicSDKAccumulatesServerTools(t *testing.T) {
	out := serverOutputFixture()
	r := gin.New()
	r.POST("/v1/messages", func(c *gin.Context) {
		n := newNativeOutput(c, "messages", "model")
		for i, b := range out.Blocks {
			n.event(service.NativeEvent{Type: "start", Index: i, Block: b})
			n.event(service.NativeEvent{Type: "stop", Index: i, Block: b})
		}
		n.finish(out, repository.TextUsage{}, false)
	})
	s := httptest.NewServer(r)
	defer s.Close()
	client := anthropic.NewClient(anto.WithBaseURL(s.URL), anto.WithAPIKey("test"))
	stream := client.Messages.NewStreaming(context.Background(), anthropic.MessageNewParams{Model: "model", MaxTokens: 128, Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("search"))}})
	defer stream.Close()
	var message anthropic.Message
	for stream.Next() {
		if err := message.Accumulate(stream.Current()); err != nil {
			t.Fatal(err)
		}
	}
	if stream.Err() != nil {
		t.Fatal(stream.Err())
	}
	if len(message.Content) != 3 || message.Content[0].Type != "server_tool_use" || message.Content[1].Type != "web_search_tool_result" {
		t.Fatalf("SDK lost server blocks: %+v", message)
	}
}

func TestFreeTextToolCompatibilityRoundTrip(t *testing.T) {
	raw := json.RawMessage(`{"tools":[{"type":"custom","name":"run_text","format":{"type":"text"}}],"input":"run"}`)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", strings.NewReader(string(raw)))
	r, err := prepareNative(c, raw, "responses", "model")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Freeform["run_text"]; !ok || r.Tools[0]["input_schema"] == nil {
		t.Fatal("free text wrapper not created")
	}
	b := service.NativeBlock{Type: "tool_use", ID: "free-1", Name: "run_text", Input: json.RawMessage(`{"input":"print(123)\n"}`), Freeform: true}
	out := service.NativeTurn{Blocks: []service.NativeBlock{b}, StopReason: "tool_use"}
	obj := nativeObject("responses", "model", out, repository.TextUsage{}, "test", 1)
	data, _ := json.Marshal(obj)
	if !strings.Contains(string(data), `"type":"custom_tool_call"`) || strings.Contains(string(data), `"arguments"`) {
		t.Fatal("free text returned as JSON function")
	}
	raw = json.RawMessage(`{"input":[{"type":"custom_tool_call_output","call_id":"free-1","output":"123"}]}`)
	r, err = prepareNative(c, raw, "responses", "model")
	if err != nil || len(r.Results) != 1 || r.Results[0].ID != "free-1" {
		t.Fatalf("free text result lost: %+v %v", r, err)
	}
}

func TestMCPApprovalAndUnknownServerRejectedBeforeNetwork(t *testing.T) {
	for _, raw := range []string{`{"tools":[{"type":"mcp","server_label":"test","server_url":"https://example.com"}]}`, `{"tools":[{"type":"mcp_toolset","mcp_server_name":"missing"}]}`} {
		var body map[string]json.RawMessage
		_ = json.Unmarshal([]byte(raw), &body)
		if _, _, _, err := prepareNativeTools(context.Background(), body, "responses"); err == nil {
			t.Fatal("unsupported MCP configuration accepted")
		}
	}
}

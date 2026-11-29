package adapter

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"claude2api/internal/config"
	"claude2api/internal/service"
	"github.com/gin-gonic/gin"
)

func nativeOwner(c *gin.Context) string {
	key := strings.TrimSpace(c.GetHeader("Authorization"))
	if len(key) >= 7 && strings.EqualFold(key[:7], "Bearer ") {
		key = strings.TrimSpace(key[7:])
	}
	if key == "" {
		key = strings.TrimSpace(c.GetHeader("x-api-key"))
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func useNative(c *gin.Context, raw json.RawMessage) bool {
	return config.Get().ToolMode != "legacy"
}

func nativeTools(raw json.RawMessage) ([]map[string]any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var input []map[string]any
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, fmt.Errorf("tools must be an array")
	}
	out := make([]map[string]any, 0, len(input))
	names := map[string]bool{}
	for _, tool := range input {
		var err error
		tool, err = normalizeBuiltinTool(tool)
		if err != nil {
			return nil, err
		}
		fn := tool
		typ, _ := tool["type"].(string)
		if tool["strict"] == true {
			return nil, fmt.Errorf("strict schema enforcement is not available in the web transport")
		}
		if family, _ := service.BuiltinToolKind(typ); family != "" {
			name, _ := tool["name"].(string)
			if name == "" || names[name] {
				return nil, fmt.Errorf("tools require unique nonempty names")
			}
			names[name] = true
			out = append(out, tool)
			continue
		}
		if typ == "function" {
			if nested, ok := tool["function"].(map[string]any); ok {
				fn = nested
			}
		} else if typ == "custom" {
			if nested, ok := tool["custom"].(map[string]any); ok && nested["name"] != nil {
				fn = nested
			}
		} else if typ != "" {
			return nil, fmt.Errorf("unsupported tool type %q; see /v1/native/capabilities", typ)
		}
		name, _ := fn["name"].(string)
		if name == "" || names[name] {
			return nil, fmt.Errorf("tools require unique nonempty names")
		}
		names[name] = true
		schema, ok := fn["input_schema"]
		if !ok {
			schema, ok = fn["parameters"]
		}
		if !ok {
			if custom, yes := fn["custom"].(map[string]any); yes {
				schema, ok = custom["input_schema"]
			}
		}
		if !ok && typ == "custom" {
			format, _ := fn["format"].(map[string]any)
			if kind, _ := format["type"].(string); kind != "" && kind != "text" {
				return nil, fmt.Errorf("grammar-constrained tools are not supported by the web transport")
			}
			schema = map[string]any{"type": "object", "properties": map[string]any{"input": map[string]any{"type": "string"}}, "required": []string{"input"}, "additionalProperties": false}
			ok = true
		}
		if !ok {
			if custom, yes := fn["custom"].(map[string]any); yes {
				schema, ok = custom["input_schema"]
			}
		}
		obj, yes := schema.(map[string]any)
		if !ok || !yes || obj["type"] != "object" {
			return nil, fmt.Errorf("tool %q requires an object input schema", name)
		}
		outTool := map[string]any{"name": name, "input_schema": schema}
		if description, ok := fn["description"].(string); ok {
			outTool["description"] = description
		} else if custom, ok := fn["custom"].(map[string]any); ok {
			if description, ok := custom["description"].(string); ok {
				outTool["description"] = description
			}
		}
		if strict, ok := fn["strict"].(bool); ok && strict {
			return nil, fmt.Errorf("strict schema enforcement is not available in the web transport")
		}
		for _, key := range []string{"allowed_callers", "input_examples", "cache_control", "eager_input_streaming", "defer_loading"} {
			if value, ok := fn[key]; ok {
				outTool[key] = value
			}
		}
		// Some Claude Code versions send the typed custom envelope. Keep that
		// descriptor intact for the web transport, as Clove does; flattening
		// it discards the distinction between a supplied tool and a web tool.
		if typ == "custom" {
			if fn["input_schema"] != nil {
				outTool["type"] = "custom"
			}
			if custom, ok := tool["custom"].(map[string]any); ok && custom["input_schema"] != nil && custom["name"] == nil {
				outTool["type"] = "custom"
				outTool["custom"] = custom
				delete(outTool, "input_schema")
				delete(outTool, "description")
			}
		}
		out = append(out, outTool)
	}
	return out, nil
}

// The audited Clove web request has no verified tool_choice/strict contract.
// Reject unsupported controls instead of converting them into instructions.
func checkNativeOptions(raw json.RawMessage) error {
	var b map[string]any
	_ = json.Unmarshal(raw, &b)
	if choice, ok := b["tool_choice"]; ok && choice != nil {
		valid := choice == "auto"
		if m, ok := choice.(map[string]any); ok {
			valid = m["type"] == "auto"
		}
		if !valid {
			return fmt.Errorf("native web mode currently supports tool_choice=auto only")
		}
	}
	if b["previous_response_id"] != nil {
		return fmt.Errorf("use X-Native-Session-ID with full input instead of previous_response_id")
	}
	return nil
}

func prepareNative(c *gin.Context, raw json.RawMessage, endpoint, model string) (service.NativeRequest, error) {
	r := service.NativeRequest{Owner: nativeOwner(c), Model: model, ResumeID: c.GetHeader("X-Native-Session-ID")}
	if err := checkNativeOptions(raw); err != nil {
		return r, err
	}
	var body map[string]json.RawMessage
	_ = json.Unmarshal(raw, &body)
	if container := body["container"]; len(container) > 0 && string(container) != "null" {
		if json.Unmarshal(container, &r.ContainerID) != nil {
			return r, fmt.Errorf("container must be the ID returned by this native session; skills/container configuration is not supported")
		}
	}
	var err error
	r.Thinking, err = service.ParseThinking(raw, model)
	if err != nil {
		return r, err
	}
	r.Tools, r.Managed, r.Freeform, err = prepareNativeTools(c.Request.Context(), body, endpoint)
	if err != nil {
		return r, err
	}
	var messages []Message
	var images []string
	switch endpoint {
	case "messages":
		var req anthropicRequest
		_ = json.Unmarshal(raw, &req)
		messages, images = normalizeAnthropicNativeMessages(req.Messages)
		r.System, _ = flattenContent(req.System)
		// Claude Code adds a changing transport/billing header to the system
		// blocks. It is not an instruction or part of session identity.
		lines := strings.Split(r.System, "\n")
		kept := lines[:0]
		for _, line := range lines {
			if !strings.HasPrefix(strings.TrimSpace(line), "x-anthropic-billing-header:") {
				kept = append(kept, line)
			}
		}
		r.System = strings.TrimSpace(strings.Join(kept, "\n"))
		// Preserve complete result blocks, including images and is_error.
		if len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Role == "user" {
			var blocks []map[string]any
			_ = json.Unmarshal(req.Messages[len(req.Messages)-1].Content, &blocks)
			for _, block := range blocks {
				if block["type"] == "tool_result" {
					id, _ := block["tool_use_id"].(string)
					isError, _ := block["is_error"].(bool)
					r.Results = append(r.Results, service.NativeResult{ID: id, Content: block["content"], IsError: isError})
				}
			}
			if len(r.Results) > 0 && len(r.Results) != len(blocks) {
				return r, fmt.Errorf("native tool results cannot be mixed with new user content; send additional text or images in a later user turn")
			}
		}
	case "chat/completions":
		var req openAIChatRequest
		_ = json.Unmarshal(raw, &req)
		messages, images = normalizeOpenAIChatMessages(req.Messages)
		for i := len(req.Messages) - 1; i >= 0 && req.Messages[i].Role == "tool"; i-- {
			m := req.Messages[i]
			var content any
			if json.Unmarshal(m.Content, &content) != nil {
				return r, fmt.Errorf("invalid tool result")
			}
			r.Results = append([]service.NativeResult{{ID: m.ToolCallID, Content: content}}, r.Results...)
		}
	case "responses":
		var req responsesRequest
		_ = json.Unmarshal(raw, &req)
		messages, images = normalizeResponseInput(req.Input)
		r.System = req.Instructions
		var items []map[string]any
		_ = json.Unmarshal(req.Input, &items)
		for i := len(items) - 1; i >= 0 && (items[i]["type"] == "function_call_output" || items[i]["type"] == "custom_tool_call_output"); i-- {
			item := items[i]
			id, _ := item["call_id"].(string)
			r.Results = append([]service.NativeResult{{ID: id, Content: item["output"]}}, r.Results...)
		}
	}
	for _, m := range messages {
		if m.Role == "system" || m.Role == "developer" {
			if r.System != "" {
				r.System += "\n\n"
			}
			r.System += m.Content
		}
		if len(m.ToolCalls) > 0 || m.Role == "tool" {
			r.HasToolHistory = true
		}
		for _, call := range m.ToolCalls {
			r.HistoryID = call.ID
		}
	}
	if id := serverHistoryID(body, endpoint); id != "" && r.HistoryID == "" {
		r.HistoryID = id
		r.HasToolHistory = true
	}
	if len(r.Results) > 0 {
		for _, result := range r.Results {
			if result.ID == "" {
				return r, fmt.Errorf("tool result requires a call ID")
			}
			if result.Content == nil {
				return r, fmt.Errorf("tool result requires content")
			}
		}
		return r, nil
	}
	if r.ResumeID != "" || r.HasToolHistory {
		if endpoint == "messages" {
			var req anthropicRequest
			_ = json.Unmarshal(raw, &req)
			if len(req.Messages) > 0 && req.Messages[len(req.Messages)-1].Role == "assistant" {
				r.Continue = true
				return r, nil
			}
		}
		if len(messages) == 0 || messages[len(messages)-1].Role != "user" {
			return r, fmt.Errorf("continuation requires a final user message")
		}
		r.Text = messages[len(messages)-1].Content
		// Upload only images in the latest user message, not historical images.
		switch endpoint {
		case "messages":
			var req anthropicRequest
			_ = json.Unmarshal(raw, &req)
			_, images = normalizeAnthropicNativeMessages(req.Messages[len(req.Messages)-1:])
		case "chat/completions":
			var req openAIChatRequest
			_ = json.Unmarshal(raw, &req)
			_, images = normalizeOpenAIChatMessages(req.Messages[len(req.Messages)-1:])
		case "responses":
			var items []json.RawMessage
			if json.Unmarshal(body["input"], &items) == nil && len(items) > 0 {
				last, _ := json.Marshal(items[len(items)-1:])
				_, images = normalizeResponseInput(last)
			}
		}
	} else {
		var parts []string
		for _, m := range messages {
			if m.Role == "system" || m.Role == "developer" {
				continue
			}
			if m.Content != "" {
				parts = append(parts, m.Role+": "+m.Content)
			}
		}
		r.Text = strings.Join(parts, "\n\n")
	}
	r.Images, err = prepareImages(images)
	return r, err
}

// Historical signed thinking is retained by the existing web conversation.
// Never turn it into assistant answer text when importing a fresh history.
func normalizeAnthropicNativeMessages(input []anthropicMessage) ([]Message, []string) {
	messages := append([]anthropicMessage(nil), input...)
	for i, message := range messages {
		if message.Role != "assistant" {
			continue
		}
		var blocks []json.RawMessage
		if json.Unmarshal(message.Content, &blocks) != nil {
			continue
		}
		kept := make([]json.RawMessage, 0, len(blocks))
		for _, block := range blocks {
			var header struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(block, &header)
			if header.Type != "thinking" && header.Type != "redacted_thinking" {
				kept = append(kept, block)
			}
		}
		messages[i].Content, _ = json.Marshal(kept)
	}
	return normalizeAnthropicMessages(messages)
}

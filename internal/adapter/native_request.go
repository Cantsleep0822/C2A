package adapter

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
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

func nativeTools(raw json.RawMessage) ([]map[string]any, service.NativeTextFormats, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil, nil
	}
	var input []map[string]any
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, nil, fmt.Errorf("tools must be an array")
	}
	out := make([]map[string]any, 0, len(input))
	names := map[string]int{}
	freeform := service.NativeTextFormats{}
	for _, tool := range input {
		var err error
		tool, err = normalizeBuiltinTool(tool)
		if err != nil {
			return nil, nil, err
		}
		fn := tool
		typ, _ := tool["type"].(string)
		if tool["strict"] == true {
			return nil, nil, fmt.Errorf("strict schema enforcement is not available in the web transport")
		}
		if family, _ := service.BuiltinToolKind(typ); family != "" {
			name, _ := tool["name"].(string)
			if i, exists := names[name]; exists {
				if family == "code_execution" && equivalentCodeExecution(out[i], tool) {
					if previous, _ := out[i]["type"].(string); typ > previous {
						out[i] = tool
					}
					continue
				}
				return nil, nil, fmt.Errorf("duplicate tool name %q; declare one version per name", name)
			}
			names[name] = len(out)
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
			return nil, nil, fmt.Errorf("unsupported tool type %q; see /v1/native/capabilities", typ)
		}
		name, _ := fn["name"].(string)
		if _, exists := names[name]; strings.TrimSpace(name) == "" || exists {
			return nil, nil, fmt.Errorf("tools require unique nonempty names")
		}
		names[name] = len(out)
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
			input, pattern, err := nativeTextInput(name, fn["format"])
			if err != nil {
				return nil, nil, err
			}
			freeform[name] = pattern
			schema = map[string]any{"type": "object", "properties": map[string]any{"input": input}, "required": []string{"input"}, "additionalProperties": false}
			ok = true
		}
		obj, yes := schema.(map[string]any)
		if !ok || !yes || obj["type"] != "object" {
			return nil, nil, fmt.Errorf("tool %q requires an object input schema", name)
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
			return nil, nil, fmt.Errorf("strict schema enforcement is not available in the web transport")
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
	return out, freeform, nil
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
	r := service.NativeRequest{Owner: nativeOwner(c), Model: model, ResumeID: c.GetHeader("X-Native-Session-ID"), OriginalRequest: raw}
	if err := checkNativeOptions(raw); err != nil {
		return r, err
	}
	var body map[string]json.RawMessage
	_ = json.Unmarshal(raw, &body)
	r.OutputLimit = requestedNativeOutputLimit(body, endpoint)
	r.ToolsProvided = len(body["tools"]) > 0 && string(body["tools"]) != "null" || len(body["mcp_servers"]) > 0 && string(body["mcp_servers"]) != "null"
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
	if !r.ToolsProvided && len(r.Tools) == 0 {
		r.Tools = nil // Omitted tools inherit the session; [] explicitly clears it.
	}
	var messages []Message
	var images []string
	switch endpoint {
	case "messages":
		var req anthropicRequest
		_ = json.Unmarshal(raw, &req)
		messages, images = normalizeAnthropicNativeMessages(req.Messages)
		r.System, _ = flattenContent(req.System)
		r.SystemProvided = len(req.System) > 0 && string(req.System) != "null"
	case "chat/completions":
		var req openAIChatRequest
		_ = json.Unmarshal(raw, &req)
		messages, images = normalizeOpenAIChatMessages(req.Messages)
	case "responses":
		var req responsesRequest
		_ = json.Unmarshal(raw, &req)
		messages, images = normalizeResponseInput(req.Input)
		r.System = req.Instructions
		r.SystemProvided = len(body["instructions"]) > 0 && string(body["instructions"]) != "null"
	}
	claudeCode := isClaudeCodeClient(c) || service.IsClaudeCodeInstructions(r.System)
	for _, m := range messages {
		if m.Role == "system" || m.Role == "developer" {
			claudeCode = claudeCode || service.IsClaudeCodeInstructions(m.Content)
		}
	}
	system := nativeSystemInstructions(r.System, claudeCode)
	if system == "" && strings.TrimSpace(r.System) != "" {
		r.SystemProvided = false
	}
	r.System = system
	conversation := make([]Message, 0, len(messages))
	for _, m := range messages {
		if m.Role == "system" || m.Role == "developer" {
			instructions := nativeSystemInstructions(m.Content, claudeCode)
			if instructions == "" && strings.TrimSpace(m.Content) != "" {
				continue // Only transport metadata was present.
			}
			r.SystemProvided = true
			if r.System != "" {
				r.System += "\n\n"
			}
			r.System += instructions
			continue
		}
		conversation = append(conversation, m)
		if len(m.ToolCalls) > 0 || m.Role == "tool" {
			r.HasToolHistory = true
		}
		for _, call := range m.ToolCalls {
			r.HistoryID = call.ID
		}
	}
	messages = conversation
	if nativeActivityRequest(messages, claudeCode) {
		err = prepareNativeActivity(&r, messages, images)
		return r, err
	}
	if id := serverHistoryID(body, endpoint); id != "" && r.HistoryID == "" {
		r.HistoryID = id
		r.HasToolHistory = true
	}
	r.Results, r.ResultContext, r.ResultFollowup, err = nativeResults(body, endpoint, claudeCode)
	if err != nil {
		return r, &nativeResultValidationError{err}
	}
	if len(r.Results) > 0 {
		for _, result := range r.Results {
			if result.ID == "" {
				return r, &nativeResultValidationError{fmt.Errorf("tool result requires a call ID")}
			}
			if result.Content == nil {
				return r, &nativeResultValidationError{fmt.Errorf("tool result requires content")}
			}
		}
		return r, nil
	}
	if r.ResumeID != "" || r.HasToolHistory {
		if endpoint == "messages" && len(messages) > 0 && messages[len(messages)-1].Role == "assistant" {
			r.Continue = true
			return r, nil
		}
		if len(messages) == 0 || messages[len(messages)-1].Role != "user" {
			return r, fmt.Errorf("continuation requires a final user message")
		}
		start := len(messages) - 1
		for start > 0 && messages[start-1].Role == "user" {
			start--
		}
		var texts []string
		for _, message := range messages[start:] {
			texts = append(texts, message.Content)
		}
		r.Text = strings.Join(texts, "\n\n")
		// Upload images from the current consecutive user turn only.
		switch endpoint {
		case "messages":
			var req anthropicRequest
			_ = json.Unmarshal(raw, &req)
			start := len(req.Messages) - 1
			for start > 0 && nativeUserSuffixRole(req.Messages[start-1].Role) {
				start--
			}
			_, images = normalizeAnthropicNativeMessages(req.Messages[start:])
		case "chat/completions":
			var req openAIChatRequest
			_ = json.Unmarshal(raw, &req)
			start := len(req.Messages) - 1
			for start > 0 && nativeUserSuffixRole(req.Messages[start-1].Role) {
				start--
			}
			_, images = normalizeOpenAIChatMessages(req.Messages[start:])
		case "responses":
			var items []json.RawMessage
			if json.Unmarshal(body["input"], &items) == nil && len(items) > 0 {
				start := len(items) - 1
				for start > 0 {
					var item struct{ Type, Role string }
					_ = json.Unmarshal(items[start-1], &item)
					if (item.Type != "" && item.Type != "message") || (item.Role != "" && !nativeUserSuffixRole(item.Role)) {
						break
					}
					start--
				}
				last, _ := json.Marshal(items[start:])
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

var nativeBudgetMetadata = regexp.MustCompile(`^<total_tokens>[0-9]+ tokens left</total_tokens>$`)

// Claude Code 2.1.310 also sends system-role entries inside messages, after
// tool results. Its changing token counter is transport metadata, not a change
// to the caller's instructions. Strip only that exact standalone wrapper.
func nativeSystemInstructions(text string, claudeCode bool) string {
	lines := strings.Split(text, "\n")
	kept := lines[:0]
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "x-anthropic-billing-header:") || (claudeCode && nativeBudgetMetadata.MatchString(trimmed)) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func nativeUserSuffixRole(role string) bool {
	return role == "user" || role == "system" || role == "developer"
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

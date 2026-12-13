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

func useNative() bool {
	return config.Get().ToolMode != "legacy"
}

func nativeTools(input []map[string]any) ([]map[string]any, service.NativeTextFormats, error) {
	out := make([]map[string]any, 0, len(input))
	names := map[string]int{}
	freeform := service.NativeTextFormats{}
	for _, tool := range input {
		if tool["type"] == "mcp" || tool["type"] == "mcp_toolset" {
			continue
		}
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
func checkNativeOptions(body map[string]json.RawMessage) error {
	if raw := body["tool_choice"]; len(raw) != 0 && string(raw) != "null" {
		var choice any
		_ = json.Unmarshal(raw, &choice)
		valid := choice == "auto"
		if m, ok := choice.(map[string]any); ok {
			valid = m["type"] == "auto"
		}
		if !valid {
			return fmt.Errorf("native web mode currently supports tool_choice=auto only")
		}
	}
	if raw := body["previous_response_id"]; len(raw) != 0 && string(raw) != "null" {
		return fmt.Errorf("use X-Native-Session-ID with full input instead of previous_response_id")
	}
	return nil
}

func prepareNative(c *gin.Context, raw json.RawMessage, body map[string]json.RawMessage, endpoint, model string, input any) (service.NativeRequest, error) {
	r := service.NativeRequest{Owner: nativeOwner(c), Model: model, ResumeID: c.GetHeader("X-Native-Session-ID"), OriginalRequest: raw}
	if err := checkNativeOptions(body); err != nil {
		return r, err
	}
	r.OutputLimit = requestedNativeOutputLimit(body, endpoint)
	r.ToolsProvided = len(body["tools"]) > 0 && string(body["tools"]) != "null" || len(body["mcp_servers"]) > 0 && string(body["mcp_servers"]) != "null"
	if container := body["container"]; len(container) > 0 && string(container) != "null" {
		if json.Unmarshal(container, &r.ContainerID) != nil {
			return r, fmt.Errorf("container must be the ID returned by this native session; skills/container configuration is not supported")
		}
	}
	var err error
	r.Thinking, err = service.ParseThinkingOptions(body, model)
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
	var responseItems []map[string]json.RawMessage
	switch req := input.(type) {
	case *anthropicRequest:
		if err := validateNativeSystemMessages(req.Messages); err != nil {
			return r, err
		}
		messages, images = normalizeAnthropicMessages(req.Messages, true)
		r.System, _ = flattenContent(req.System)
		r.SystemProvided = len(req.System) > 0 && string(req.System) != "null"
	case *openAIChatRequest:
		messages, images = normalizeOpenAIChatMessages(req.Messages, true)
	case *responsesRequest:
		messages, images, responseItems = normalizeResponseInput(req.Input, true)
		r.System = req.Instructions
		r.SystemProvided = len(body["instructions"]) > 0 && string(body["instructions"]) != "null"
		if len(messages) == 0 && !r.SystemProvided {
			return r, fmt.Errorf("input must contain a message")
		}
	}
	claudeCode := isClaudeCodeClient(c) || service.IsClaudeCodeInstructions(r.System)
	for _, m := range messages {
		if nativeInstructionRole(m.Role) {
			claudeCode = claudeCode || service.IsClaudeCodeInstructions(m.Content)
		}
	}
	system := service.NativeSystemInstructions(r.System, claudeCode)
	if system == "" && strings.TrimSpace(r.System) != "" {
		r.SystemProvided = false
	}
	// Keep the original instructions distinct from new messages appended after
	// the current tool result. Only the latter can travel with that receipt.
	firstResult := firstCurrentNativeResult(messages)
	var baseInstructions, resultInstructions []string
	if system != "" {
		baseInstructions = append(baseInstructions, system)
	}
	conversation := messages[:0]
	for i, m := range messages {
		if nativeInstructionRole(m.Role) {
			instructions := service.NativeSystemInstructions(m.Content, claudeCode)
			if instructions == "" && strings.TrimSpace(m.Content) != "" {
				continue // Only transport metadata was present.
			}
			if firstResult >= 0 && i > firstResult {
				if instructions != "" {
					resultInstructions = append(resultInstructions, instructions)
				}
				continue
			}
			r.SystemProvided = true
			if instructions != "" {
				baseInstructions = append(baseInstructions, instructions)
			}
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
	r.System = strings.Join(baseInstructions, "\n\n")
	messages = conversation
	if req, ok := input.(*openAIChatRequest); ok && r.HistoryID == "" {
		if id := chatServerHistoryID(req.Messages); id != "" {
			r.HistoryID = id
			r.HasToolHistory = true
		}
	}
	if firstResult >= 0 {
		err = readNativeResults(&r, input, responseItems, endpoint, claudeCode)
		if err != nil {
			return r, &nativeResultValidationError{err}
		}
	}
	if len(r.Results) > 0 {
		r.ResultSystem = strings.Join(resultInstructions, "\n\n")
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
	if len(resultInstructions) > 0 {
		r.System = strings.Join(append(baseInstructions, resultInstructions...), "\n\n")
		r.SystemProvided = true
	}
	kind := nativeRequestKind(r.System)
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
		images = nil
		for _, message := range messages[start:] {
			texts = append(texts, message.Content)
			images = append(images, message.images...)
		}
		r.Text = strings.Join(texts, "\n\n")
	} else {
		if len(r.Tools) == 0 && len(r.Managed) == 0 {
			pref := taskPreference(kind)
			if pref.model != "" && pref.model != r.Model {
				r.Model = pref.model
				// Thinking mode validation also depends on the selected model.
				r.Thinking, err = service.ParseThinkingOptions(body, r.Model)
				if err != nil {
					return r, err
				}
			}
			pref.applyEffort(&r.Thinking)
			// Keep the Chat review format and its historical fallback only
			// when neither the caller nor the administrator chose a level.
			if endpoint == "chat/completions" && kind == "permission_check" {
				r.QuotedConversation = true
				if r.Thinking.Effort == "" {
					r.Thinking.Effort = "high"
				}
			}
		}
		var parts []string
		for _, m := range messages {
			if m.Role != "user" {
				r.QuotedConversation = true
				break
			}
		}
		for _, m := range messages {
			if m.Content == "" {
				continue
			}
			if r.QuotedConversation {
				parts = append(parts, m.Role+": "+m.Content)
			} else {
				parts = append(parts, m.Content)
			}
		}
		r.Text = strings.Join(parts, "\n\n")
	}
	switch kind {
	case "session_title", "permission_check":
		r.QuotedConversation = true
	}
	r.Images, err = prepareImages(images)
	return r, err
}

func nativeUserSuffixRole(role string) bool {
	return role == "user" || nativeInstructionRole(role)
}

func nativeInstructionRole(role string) bool {
	return role == "system" || role == "developer"
}

func firstCurrentNativeResult(messages []Message) int {
	first := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "tool" {
			first = i
		} else if !nativeUserSuffixRole(messages[i].Role) {
			break
		}
	}
	return first
}

func validateNativeSystemMessages(messages []anthropicMessage) error {
	for i, m := range messages {
		if !nativeInstructionRole(m.Role) {
			continue
		}
		if len(m.ClearAt) > 0 && string(m.ClearAt) != "null" {
			return fmt.Errorf("messages[%d].clear_at is not available in the Claude.ai web transport", i)
		}
		if len(m.Content) == 0 || m.Content[0] == '"' {
			continue
		}
		var blocks []struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
		}
		if json.Unmarshal(m.Content, &blocks) != nil {
			return fmt.Errorf("messages[%d] system content must be a string or text blocks", i)
		}
		for _, block := range blocks {
			if block.Type != "text" || block.Text == nil {
				return fmt.Errorf("messages[%d] only supports text in system messages in the Claude.ai web transport", i)
			}
		}
	}
	return nil
}

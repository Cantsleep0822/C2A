package adapter

import (
	"encoding/json"
	"fmt"
	"strings"

	"claude2api/internal/service"
)

// Only inspect the current user/tool suffix. Looking at just the last message
// loses results followed by Claude Code reminders; searching the entire history
// would resubmit already consumed calls.
func nativeResults(body map[string]json.RawMessage, endpoint string) ([]service.NativeResult, string, error) {
	var items []map[string]json.RawMessage
	key := "messages"
	if endpoint == "responses" {
		key = "input"
	}
	if json.Unmarshal(body[key], &items) != nil {
		return nil, "", nil // Responses also accepts a plain input string.
	}
	value := func(raw json.RawMessage) string {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	isSuffix := func(item map[string]json.RawMessage) bool {
		role, kind := value(item["role"]), value(item["type"])
		if endpoint == "responses" {
			return kind == "function_call_output" || kind == "custom_tool_call_output" ||
				((kind == "" || kind == "message") && (role == "" || role == "user"))
		}
		return role == "user" || (endpoint == "chat/completions" && role == "tool")
	}
	start := len(items)
	for start > 0 && isSuffix(items[start-1]) {
		start--
	}
	var results []service.NativeResult
	var context []string
	var contextErr error
	readContext := func(raw json.RawMessage) {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if s != "" {
				context = append(context, s)
			}
			return
		}
		var blocks []map[string]any
		if json.Unmarshal(raw, &blocks) != nil {
			contextErr = fmt.Errorf("invalid content after tool results")
			return
		}
		for _, block := range blocks {
			if block["type"] != "text" && block["type"] != "input_text" {
				contextErr = fmt.Errorf("native tool results support accompanying text; send additional images or documents in the next user turn")
				continue
			}
			text, ok := block["text"].(string)
			if !ok {
				contextErr = fmt.Errorf("user text must be a string")
			} else if text != "" {
				context = append(context, text)
			}
		}
	}
	for _, item := range items[start:] {
		if endpoint == "messages" {
			var blocks []map[string]json.RawMessage
			if json.Unmarshal(item["content"], &blocks) != nil {
				readContext(item["content"])
				continue
			}
			for _, block := range blocks {
				if value(block["type"]) != "tool_result" {
					data, _ := json.Marshal([]any{block})
					readContext(data)
					continue
				}
				result := service.NativeResult{ID: value(block["tool_use_id"]), Content: ""}
				if raw, ok := block["content"]; ok {
					if json.Unmarshal(raw, &result.Content) != nil {
						return nil, "", fmt.Errorf("invalid tool result content")
					}
				}
				_ = json.Unmarshal(block["is_error"], &result.IsError)
				results = append(results, result)
			}
		} else if value(item["role"]) == "tool" || value(item["type"]) == "function_call_output" || value(item["type"]) == "custom_tool_call_output" {
			idKey, contentKey := "tool_call_id", "content"
			if endpoint == "responses" {
				idKey, contentKey = "call_id", "output"
			}
			result := service.NativeResult{ID: value(item[idKey])}
			if json.Unmarshal(item[contentKey], &result.Content) != nil {
				return nil, "", fmt.Errorf("invalid tool result")
			}
			results = append(results, result)
		} else {
			readContext(item["content"])
		}
	}
	if len(results) == 0 {
		return nil, "", nil
	}
	return results, strings.Join(context, "\n\n"), contextErr
}

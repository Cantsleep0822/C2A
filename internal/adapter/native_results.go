package adapter

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"claude2api/internal/service"
)

// Validation failures with identified current receipts can close their waiting
// completion. Ordinary request errors must not cancel an unrelated session.
type nativeResultValidationError struct{ error }

// Only inspect the current user/tool suffix. Looking at just the last message
// loses results followed by Claude Code reminders; searching the entire history
// would resubmit already consumed calls.
func nativeResults(body map[string]json.RawMessage, endpoint string, claudeCode bool) ([]service.NativeResult, string, string, error) {
	var items []map[string]json.RawMessage
	key := "messages"
	if endpoint == "responses" {
		key = "input"
	}
	if json.Unmarshal(body[key], &items) != nil {
		return nil, "", "", nil // Responses also accepts a plain input string.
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
				((kind == "" || kind == "message") && (role == "" || nativeUserSuffixRole(role)))
		}
		return nativeUserSuffixRole(role) || (endpoint == "chat/completions" && role == "tool")
	}
	start := len(items)
	for start > 0 && isSuffix(items[start-1]) {
		start--
	}
	toolNames := map[string]string{}
	if claudeCode && endpoint == "chat/completions" && start > 0 && value(items[start-1]["role"]) == "assistant" {
		var calls []openAIToolCall
		if json.Unmarshal(items[start-1]["tool_calls"], &calls) == nil {
			for _, call := range calls {
				toolNames[call.ID] = call.Function.Name
			}
		}
	}
	type userText struct {
		index int
		text  string
	}
	var results []service.NativeResult
	var context []userText
	var contextErr, resultErr error
	lastResult := -1
	readContext := func(index int, raw json.RawMessage) {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if s != "" {
				context = append(context, userText{index, s})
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
				contextErr = fmt.Errorf("media accompanying tool results must be inside the result or explicitly linked to its current tool call ID")
				continue
			}
			text, ok := block["text"].(string)
			if !ok {
				contextErr = fmt.Errorf("user text must be a string")
			} else if text != "" {
				context = append(context, userText{index, text})
			}
		}
	}
	addResult := func(index int, item map[string]json.RawMessage, idKey, contentKey string) error {
		results = append(results, service.NativeResult{ID: value(item[idKey]), Content: ""})
		result := &results[len(results)-1]
		lastResult = index
		if raw, ok := item[contentKey]; ok || endpoint != "messages" {
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.UseNumber()
			if decoder.Decode(&result.Content) != nil {
				return fmt.Errorf("invalid tool result content")
			}
		}
		if err := normalizeNativeResultContent(result.Content); err != nil {
			return err
		}
		if raw := item["is_error"]; len(raw) > 0 && string(raw) != "null" {
			if json.Unmarshal(raw, &result.IsError) != nil {
				return fmt.Errorf("tool result is_error must be a boolean")
			}
		} else if name := toolNames[result.ID]; name != "" {
			result.IsError = claudeCodeToolFailed(name, result.Content)
		}
		return nil
	}
	for index, item := range items[start:] {
		if role := value(item["role"]); role == "system" || role == "developer" {
			continue // Extracted as system instructions, never as tool/user data.
		}
		if endpoint == "messages" {
			var blocks []map[string]json.RawMessage
			if json.Unmarshal(item["content"], &blocks) != nil {
				readContext(index, item["content"])
				continue
			}
			for _, block := range blocks {
				if value(block["type"]) != "tool_result" {
					data, _ := json.Marshal([]any{block})
					readContext(index, data)
					continue
				}
				if err := addResult(index, block, "tool_use_id", "content"); err != nil {
					if resultErr == nil {
						resultErr = err
					}
				}
			}
		} else if value(item["role"]) == "tool" || value(item["type"]) == "function_call_output" || value(item["type"]) == "custom_tool_call_output" {
			idKey, contentKey := "tool_call_id", "content"
			if endpoint == "responses" {
				idKey, contentKey = "call_id", "output"
			}
			if err := addResult(index, item, idKey, contentKey); err != nil {
				if resultErr == nil {
					resultErr = err
				}
			}
		} else {
			content := item["content"]
			if claudeCode && endpoint == "chat/completions" {
				var err error
				content, err = joinClaudeCodeToolMedia(content, toolNames, results)
				if err != nil && resultErr == nil {
					resultErr = err
				}
			}
			readContext(index, content)
		}
	}
	if len(results) == 0 {
		return nil, "", "", nil
	}
	if resultErr != nil {
		return results, "", "", resultErr
	}
	var accompanying, following []string
	for _, part := range context {
		if part.index > lastResult {
			following = append(following, part.text)
		} else {
			accompanying = append(accompanying, part.text)
		}
	}
	followup := strings.Join(following, "\n\n")
	if !hasNativeFollowup(followup) {
		accompanying = append(accompanying, following...)
		followup = ""
	}
	return results, strings.Join(accompanying, "\n\n"), followup, contextErr
}

func normalizeNativeResultContent(content any) error {
	items, _ := content.([]any)
	for i, item := range items {
		part, _ := item.(map[string]any)
		switch part["type"] {
		case "input_text":
			text, ok := part["text"].(string)
			if !ok {
				return fmt.Errorf("tool result input_text requires a string")
			}
			items[i] = map[string]any{"type": "text", "text": text}
		case "input_image", "image_url":
			url, _ := part["image_url"].(string)
			if image, ok := part["image_url"].(map[string]any); ok {
				url, _ = image["url"].(string)
			}
			if !strings.HasPrefix(url, "data:") {
				return fmt.Errorf("tool result image requires an inline base64 image")
			}
			data, err := imageBytes(url)
			if err != nil {
				return fmt.Errorf("invalid tool result image: %w", err)
			}
			items[i] = map[string]any{
				"type": "image",
				"source": map[string]any{
					"type": "base64", "media_type": http.DetectContentType(data), "data": base64.StdEncoding.EncodeToString(data),
				},
			}
		case "input_file", "input_audio", "encrypted_content":
			return fmt.Errorf("tool result content type %q has no portable Claude web equivalent", part["type"])
		}
	}
	return nil
}

var claudeCodeToolMediaMarker = regexp.MustCompile(`^\[From the result of (.+) \(tool call ([A-Za-z0-9_-]+)\):\]$`)

// Magpie represents a Claude Code image result as a tool placeholder followed
// by a user message with an explicit tool name and ID. Reattach only media in
// that envelope to a result in this suffix, preserving independent user text.
func joinClaudeCodeToolMedia(raw json.RawMessage, names map[string]string, results []service.NativeResult) (json.RawMessage, error) {
	var blocks []any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&blocks) != nil {
		return raw, nil
	}
	remaining := make([]any, 0, len(blocks))
	resultIndex := -1
	for index, item := range blocks {
		block, _ := item.(map[string]any)
		if block["type"] == "text" {
			text, _ := block["text"].(string)
			match := claudeCodeToolMediaMarker.FindStringSubmatch(strings.TrimSpace(text))
			resultIndex = -1
			if match == nil {
				remaining = append(remaining, item)
				continue
			}
			// A marker without following media is ordinary user text.
			var next map[string]any
			if index+1 < len(blocks) {
				next, _ = blocks[index+1].(map[string]any)
			}
			if next["type"] != "image_url" && next["type"] != "image" && next["type"] != "document" {
				remaining = append(remaining, item)
				continue
			}
			if names[match[2]] != match[1] {
				return raw, fmt.Errorf("tool media does not match a tool call in the current assistant turn")
			}
			for i, result := range results {
				if result.ID == match[2] {
					resultIndex = i
					break
				}
			}
			if resultIndex < 0 {
				return raw, fmt.Errorf("tool media requires its matching result in the current turn")
			}
			continue
		}
		if resultIndex < 0 {
			remaining = append(remaining, item)
			continue
		}
		switch block["type"] {
		case "image_url", "image", "document":
		default:
			return raw, fmt.Errorf("unsupported content in a linked tool media result")
		}
		media := []any{item}
		if err := normalizeNativeResultContent(media); err != nil {
			return raw, err
		}
		result := &results[resultIndex]
		var content []any
		switch value := result.Content.(type) {
		case string:
			if value != "" && value != "[The tool returned an image; it follows in the next message.]" {
				content = []any{map[string]any{"type": "text", "text": value}}
			}
		case []any:
			content = value
		default:
			return raw, fmt.Errorf("linked tool media requires text or content blocks in its result")
		}
		result.Content = append(content, media...)
	}
	return json.Marshal(remaining)
}

// A standalone Claude Code reminder is still context for the tool result,
// even when the Chat adapter represents it as a separate user message.
func hasNativeFollowup(text string) bool {
	text = strings.TrimSpace(text)
	const closing = "</system-reminder>"
	for strings.HasPrefix(text, "<system-reminder>") {
		end := strings.Index(text, closing)
		if end < 0 {
			return true
		}
		text = strings.TrimSpace(text[end+len(closing):])
	}
	return text != ""
}

// Chat Completions has no standard error flag on tool messages. Recognize
// the observed Claude Code wrappers only when the caller omitted that flag.
func claudeCodeToolFailed(name string, content any) bool {
	text, _ := content.(string)
	if blocks, ok := content.([]any); ok && len(blocks) == 1 {
		if block, ok := blocks[0].(map[string]any); ok && block["type"] == "text" {
			text, _ = block["text"].(string)
		}
	}
	switch name {
	case "Edit", "MultiEdit", "Write", "NotebookEdit", "Read", "Bash":
		if strings.HasPrefix(text, "<tool_use_error>") && strings.HasSuffix(strings.TrimSpace(text), "</tool_use_error>") {
			return true
		}
	}
	switch name {
	case "Read":
		return text == "File does not exist." || strings.HasPrefix(text, "File does not exist. Note: your current working directory is ")
	case "Bash":
		line, _, _ := strings.Cut(text, "\n")
		code, found := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "Exit code ")
		exitCode, err := strconv.Atoi(code)
		return found && err == nil && exitCode > 0
	case "AskUserQuestion":
		return strings.HasPrefix(text, "The user doesn't want to proceed with this tool use. The tool use was rejected ")
	}
	return false
}

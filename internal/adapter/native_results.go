package adapter

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"claude2api/internal/service"
)

// Validation failures with identified current receipts can close their waiting
// completion. Ordinary request errors must not cancel an unrelated session.
type nativeResultValidationError struct{ error }

// This view borrows the already-bound message content. Prior receipts may
// contain large documents or images and need not be decoded again here.
type nativeReceiptItem struct {
	role, kind, callID string
	content, isError   json.RawMessage
}

func nativeResultSuffix(input any, responseItems []map[string]json.RawMessage, claudeCode bool) ([]nativeReceiptItem, map[string]string) {
	var items []nativeReceiptItem
	var toolNames map[string]string
	switch req := input.(type) {
	case *anthropicRequest:
		for i := len(req.Messages) - 1; i >= 0; i-- {
			m := req.Messages[i]
			if !nativeUserSuffixRole(m.Role) {
				break
			}
			items = append(items, nativeReceiptItem{role: m.Role, content: m.Content})
		}
	case *openAIChatRequest:
		for i := len(req.Messages) - 1; i >= 0; i-- {
			m := req.Messages[i]
			if m.Role != "tool" && !nativeUserSuffixRole(m.Role) {
				if claudeCode && m.Role == "assistant" && len(m.ToolCalls) != 0 {
					toolNames = make(map[string]string, len(m.ToolCalls))
					for _, call := range m.ToolCalls {
						if call.Type == "custom" {
							toolNames[call.ID] = call.Custom.Name
						} else {
							toolNames[call.ID] = call.Function.Name
						}
					}
				}
				break
			}
			items = append(items, nativeReceiptItem{role: m.Role, callID: m.ToolCallID, content: m.Content, isError: m.IsError})
		}
	case *responsesRequest:
		for i := len(responseItems) - 1; i >= 0; i-- {
			m := responseItems[i]
			role, kind := receiptString(m["role"]), receiptString(m["type"])
			// Responses represents parallel calls as adjacent items. Use names
			// only from the call group immediately preceding this receipt suffix.
			if claudeCode && (kind == "function_call" || kind == "custom_tool_call") {
				if toolNames == nil {
					toolNames = make(map[string]string)
				}
				toolNames[receiptString(m["call_id"])] = receiptString(m["name"])
				continue
			}
			result := kind == "function_call_output" || kind == "custom_tool_call_output"
			if toolNames != nil || !result && ((kind != "" && kind != "message") || (role != "" && !nativeUserSuffixRole(role))) {
				break
			}
			item := nativeReceiptItem{role: role, kind: kind, content: m["content"]}
			if result {
				item.callID, item.content, item.isError = receiptString(m["call_id"]), m["output"], m["is_error"]
			}
			items = append(items, item)
		}
	}
	slices.Reverse(items)
	return items, toolNames
}

func receiptString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

// Only inspect the current user/tool suffix. Looking at just the last message
// loses results followed by Claude Code reminders; searching the entire history
// would resubmit already consumed calls.
func readNativeResults(r *service.NativeRequest, input any, responseItems []map[string]json.RawMessage, endpoint string, claudeCode bool) error {
	items, toolNames := nativeResultSuffix(input, responseItems, claudeCode)
	var results []service.NativeResult
	var context []string
	var contextErr, resultErr error
	contextBeforeLastResult, contextAtMessageEnd := 0, 0
	addContext := func(text string) {
		// Only inspect a separate CLI block after a current tool receipt.
		if claudeCode && len(results) > 0 && strings.HasPrefix(strings.TrimSpace(text), "<system-reminder>") {
			update := service.ClaudeCodeReminderContext(text)
			if update != text {
				r.CLIUpdateAdapted = true
				text = update
			}
		}
		if text != "" {
			context = append(context, text)
		}
	}
	readContextBlock := func(kind string, raw json.RawMessage) {
		if kind != "text" && kind != "input_text" {
			contextErr = fmt.Errorf("media accompanying tool results must be inside the result or explicitly linked to its current tool call ID")
			return
		}
		var text string
		if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &text) != nil {
			contextErr = fmt.Errorf("user text must be a string")
		} else {
			addContext(text)
		}
	}
	readContext := func(raw json.RawMessage) {
		var s string
		if len(raw) > 0 && raw[0] != '[' && json.Unmarshal(raw, &s) == nil {
			addContext(s)
			return
		}
		var blocks []map[string]json.RawMessage
		if json.Unmarshal(raw, &blocks) != nil {
			contextErr = fmt.Errorf("invalid content after tool results")
			return
		}
		for _, block := range blocks {
			readContextBlock(receiptString(block["type"]), block["text"])
		}
	}
	addResult := func(callID string, raw, isError json.RawMessage) error {
		results = append(results, service.NativeResult{ID: callID, Content: ""})
		result := &results[len(results)-1]
		contextBeforeLastResult = len(context)
		if len(raw) != 0 && raw[0] == '"' {
			var text string
			if json.Unmarshal(raw, &text) != nil {
				return fmt.Errorf("invalid tool result content")
			}
			result.Content = text
		} else if len(raw) != 0 || endpoint != "messages" {
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.UseNumber()
			if decoder.Decode(&result.Content) != nil {
				return fmt.Errorf("invalid tool result content")
			}
		}
		if err := normalizeNativeResultContent(result.Content); err != nil {
			return err
		}
		if len(isError) > 0 && string(isError) != "null" {
			if json.Unmarshal(isError, &result.IsError) != nil {
				return fmt.Errorf("tool result is_error must be a boolean")
			}
		}
		if name := toolNames[result.ID]; name != "" {
			infer := len(isError) == 0 || string(isError) == "null"
			if infer || result.IsError {
				failed, unavailable := claudeCodeToolOutcome(name, result.Content)
				if infer && failed {
					result.IsError = true
					r.InferredResultErrors++
				}
				if unavailable {
					r.UnavailableChecks++
				}
			}
		}
		return nil
	}
	for _, item := range items {
		if nativeInstructionRole(item.role) {
			continue // Extracted as system instructions, never as tool/user data.
		}
		if endpoint == "messages" {
			var blocks []map[string]json.RawMessage
			if json.Unmarshal(item.content, &blocks) != nil {
				readContext(item.content)
				continue
			}
			previousCount := len(results)
			for _, block := range blocks {
				if kind := receiptString(block["type"]); kind != "tool_result" {
					readContextBlock(kind, block["text"])
					continue
				}
				if err := addResult(receiptString(block["tool_use_id"]), block["content"], block["is_error"]); err != nil {
					if resultErr == nil {
						resultErr = err
					}
				}
			}
			if len(results) != previousCount {
				contextAtMessageEnd = len(context)
			}
		} else if item.role == "tool" || item.kind == "function_call_output" || item.kind == "custom_tool_call_output" {
			contextAtMessageEnd = len(context)
			if err := addResult(item.callID, item.content, item.isError); err != nil {
				if resultErr == nil {
					resultErr = err
				}
			}
		} else {
			content := item.content
			if claudeCode && endpoint == "chat/completions" {
				var err error
				content, err = joinClaudeCodeToolMedia(content, toolNames, results)
				if err != nil && resultErr == nil {
					resultErr = err
				}
			}
			readContext(content)
		}
	}
	r.Results = results // Validation errors still identify the affected pending calls.
	if len(results) == 0 {
		return nil
	}
	if resultErr != nil {
		return resultErr
	}
	// Text after a result can still belong to the same user message. Only a
	// separate question starts a new generation after a terminal tool.
	inline := contextBeforeLastResult
	for claudeCode && inline < len(context) && !hasNativeFollowup(context[inline]) {
		inline++
	}
	next := max(inline, contextAtMessageEnd)
	for claudeCode && next < len(context) && !hasNativeFollowup(context[next]) {
		next++
	}
	r.ResultClientContext = claudeCode && inline > 0
	if r.ResultClientContext {
		for i, text := range context[:inline] {
			if notice, ok := service.ClaudeCodePlaceholderContext(text); ok {
				context[i] = notice
			} else if !service.ClaudeCodeReminderOnly(text) {
				r.ResultClientContext = false
			}
		}
	}
	r.ResultContext = strings.Join(context[:inline], "\n\n")
	if claudeCode && inline < contextAtMessageEnd {
		r.ResultInlineHead = context[inline]
	}
	r.ResultInline = strings.Join(context[inline:next], "\n\n")
	r.ResultFollowup = strings.Join(context[next:], "\n\n")
	// In Chat the receipt has role=tool. Any remaining user message is
	// a sibling, even if the client queued it while a tool was running.
	// Never infer a user role from text inside the receipt itself.
	r.SeparateUserTurn = endpoint == "chat/completions" && claudeCode &&
		contextErr == nil && strings.TrimSpace(r.ResultFollowup) != ""
	return contextErr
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
	if len(raw) == 0 || raw[0] != '[' {
		return raw, nil
	}
	var blocks []any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&blocks) != nil {
		return raw, nil
	}
	remaining := make([]any, 0, len(blocks))
	resultIndex := -1
	linked := false
	for index, item := range blocks {
		block, _ := item.(map[string]any)
		if block["type"] == "text" || block["type"] == "input_text" {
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
		linked = true
	}
	if !linked {
		return raw, nil
	}
	return json.Marshal(remaining)
}

// A standalone Claude Code reminder is still context for the tool result,
// even when the Chat adapter represents it as a separate user message.
func hasNativeFollowup(text string) bool {
	_, placeholder := service.ClaudeCodePlaceholderContext(text)
	return strings.TrimSpace(text) != "" && !placeholder && !service.ClaudeCodeReminderOnly(text)
}

// The second flag distinguishes an unavailable Auto Mode check from a
// command that actually ran and failed. This never grants tool permission.
func claudeCodeToolOutcome(name string, content any) (failed, unavailable bool) {
	text, _ := content.(string)
	if blocks, ok := content.([]any); ok && len(blocks) == 1 {
		if block, ok := blocks[0].(map[string]any); ok && block["type"] == "text" {
			text, _ = block["text"].(string)
		}
	}
	switch name {
	case "Edit", "MultiEdit", "Write", "NotebookEdit", "Read", "Bash", "Workflow", "Agent", "TaskStop", "EnterWorktree", "ExitWorktree":
		if strings.HasPrefix(text, "<tool_use_error>") && strings.HasSuffix(strings.TrimSpace(text), "</tool_use_error>") {
			return true, false
		}
		// A classifier outage prevents execution of the requested tool.
		// Require the exact CLI envelope and the name from the matching
		// tool call. Never infer an authorization decision from this text.
		const pre = " is temporarily unavailable, so auto mode cannot determine the safety of "
		const post = " right now. Wait a moment and then try this action again. If it keeps failing, continue with other tasks that don't require this action and come back to it later. Note: reading files, searching code, and other read-only operations do not require the classifier and can still be used."
		if before, ok := strings.CutSuffix(text, post); ok {
			if model, tool, found := strings.Cut(before, pre); found && tool == name && model != "" && !strings.ContainsAny(model, " \t\r\n") {
				return true, true
			}
		}
	}
	switch name {
	case "EnterWorktree":
		return text == "Cannot create a worktree: not in a git repository and no WorktreeCreate hooks are configured. Configure WorktreeCreate/WorktreeRemove hooks in settings.json to use worktree isolation with other VCS systems.", false
	case "Read":
		return text == "File does not exist." || strings.HasPrefix(text, "File does not exist. Note: your current working directory is "), false
	case "Bash":
		if strings.HasPrefix(text, "Permission for this action was denied by the Claude Code auto mode classifier. Reason: ") &&
			strings.HasSuffix(text, " To allow this type of action in the future, the user can add a permission rule for Bash to their settings.") {
			return true, strings.HasPrefix(text, "Permission for this action was denied by the Claude Code auto mode classifier. Reason: Stage 2 classifier error ")
		}
		line, _, _ := strings.Cut(text, "\n")
		code, found := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "Exit code ")
		exitCode, err := strconv.Atoi(code)
		return found && err == nil && exitCode > 0, false
	case "AskUserQuestion":
		return strings.HasPrefix(text, "The user doesn't want to proceed with this tool use. The tool use was rejected "), false
	}
	return false, false
}

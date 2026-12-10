package service

import (
	"encoding/json"
	"reflect"
	"strings"
)

func nativeVerifiedOpeningTask(history []json.RawMessage) string {
	if len(history) == 0 {
		return ""
	}
	var first struct {
		Role    string        `json:"role"`
		Content []NativeBlock `json:"content"`
	}
	if json.Unmarshal(history[0], &first) != nil || first.Role != "human" || len(first.Content) != 1 || first.Content[0].Type != "text" {
		return ""
	}
	text := first.Content[0].Text
	for _, prefix := range []string{nativeInstructionsStart, "API request instructions:\n" + nativeInstructionsStart} {
		if wrapped, ok := strings.CutPrefix(text, prefix); ok {
			_, text, ok = strings.Cut(wrapped, nativeInstructionsEnd)
			if !ok {
				return ""
			}
			if strings.HasPrefix(prefix, "API request") {
				text = strings.TrimPrefix(text, "API conversation:\n")
			}
			break
		}
	}
	if nativeRecoveryNotification(text) {
		return ""
	}
	return strings.TrimSpace(text)
}

type nativeRecoveryCopy struct {
	section string
	value   any
}

// Keep the verified copy in full. Only remove an identical payload from the
// caller's transcript, where the tool name, ID, error flag and role remain.
// This runs after image extraction so inline media can match by content hash.
func compactNativeRecoveryHistory(value any) {
	record, _ := value.(map[string]any)
	messages, _ := record["messages"].([]any)
	if len(messages) == 0 {
		return
	}
	inputs, results := map[string]nativeRecoveryCopy{}, map[string]nativeRecoveryCopy{}
	verified, _ := record["verified_source_messages"].([]any)
	for _, message := range verified {
		object, _ := message.(map[string]any)
		blocks, _ := object["content"].([]any)
		for _, entry := range blocks {
			block, _ := entry.(map[string]any)
			switch block["type"] {
			case "tool_use":
				addNativeRecoveryCopy(inputs, block["id"], block["input"], "verified_source_messages")
			case "tool_result":
				addNativeRecoveryCopy(results, block["tool_use_id"], recoveryResultValue(block["content"]), "verified_source_messages")
			}
		}
	}
	receipts, _ := record["receipts"].([]any)
	for _, entry := range receipts {
		receipt, _ := entry.(map[string]any)
		call, _ := receipt["tool_call"].(map[string]any)
		addNativeRecoveryCopy(inputs, call["id"], call["input"], "receipts")
		addNativeRecoveryCopy(results, receipt["tool_use_id"], recoveryResultValue(receipt["content"]), "receipts")
	}
	if len(inputs) == 0 && len(results) == 0 {
		return
	}
	for _, message := range messages {
		object, _ := message.(map[string]any)
		blocks, _ := object["content"].([]any)
		for _, entry := range blocks {
			block, _ := entry.(map[string]any)
			switch block["type"] {
			case "tool_use":
				if object["role"] == "assistant" {
					id, _ := block["id"].(string)
					linkNativeRecoveryCopy(block, "input", "recovery_input_from", inputs[id], block["input"])
				}
			case "tool_result":
				if object["role"] == "user" {
					id, _ := block["tool_use_id"].(string)
					linkNativeRecoveryCopy(block, "content", "recovery_content_from", results[id], recoveryResultValue(block["content"]))
				}
			}
		}
	}
}

func addNativeRecoveryCopy(copies map[string]nativeRecoveryCopy, rawID, value any, section string) {
	id, _ := rawID.(string)
	if id != "" && value != nil {
		copies[id] = nativeRecoveryCopy{section: section, value: value}
	}
}

func linkNativeRecoveryCopy(block map[string]any, field, reference string, copy nativeRecoveryCopy, value any) {
	if _, exists := block[reference]; !exists && copy.section != "" && reflect.DeepEqual(value, copy.value) {
		block[reference] = copy.section
		delete(block, field)
	}
}

// A plain string and a single unannotated text block are two wire encodings
// of the same result. Additional client context, media and metadata stay put.
func recoveryResultValue(value any) any {
	if parts, ok := value.([]any); ok && len(parts) == 1 {
		if text, ok := parts[0].(map[string]any); ok && len(text) == 2 && text["type"] == "text" {
			if content, ok := text["text"].(string); ok {
				return content
			}
		}
	}
	return value
}

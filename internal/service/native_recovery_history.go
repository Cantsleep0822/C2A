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
		Prior   *struct {
			Task string `json:"task"`
		} `json:"previous_recovery_record"`
	}
	if json.Unmarshal(history[0], &first) != nil {
		return ""
	}
	if first.Prior != nil && !nativeRecoveryNotification(first.Prior.Task) {
		return first.Prior.Task
	}
	if first.Role != "human" || len(first.Content) != 1 || first.Content[0].Type != "text" {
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
	name    string
	value   any
}

// Keep the verified copy in full. Only remove an identical payload from the
// caller's transcript, where the tool name, ID, error flag and role remain.
// This runs after image extraction so inline media can match by content hash.
func compactNativeRecoveryHistory(value any, system string) {
	record, _ := value.(map[string]any)
	task, _ := record["task"].(string)
	inputs, results := map[string]nativeRecoveryCopy{}, map[string]nativeRecoveryCopy{}
	verified, _ := record["verified_source_messages"].([]any)
	for _, message := range verified {
		object, _ := message.(map[string]any)
		blocks, _ := object["content"].([]any)
		for _, entry := range blocks {
			block, _ := entry.(map[string]any)
			switch block["type"] {
			case "tool_use":
				addNativeRecoveryCopy(inputs, block["id"], block["name"], block["input"], "verified_source_messages")
			case "tool_result":
				addNativeRecoveryCopy(results, block["tool_use_id"], nil, recoveryResultValue(block["content"]), "verified_source_messages")
			}
		}
	}
	receipts, _ := record["receipts"].([]any)
	for _, entry := range receipts {
		receipt, _ := entry.(map[string]any)
		call, _ := receipt["tool_call"].(map[string]any)
		// Only the detached recovery copy is edited. Keep nulls inside the
		// actual arguments and results, including those used to clear fields.
		for key, v := range call {
			if v == nil && key != "input" {
				delete(call, key)
			}
		}
		// A display label that repeats the exact tool name carries no
		// extra information. Keep timestamps and nontrivial descriptions.
		if name, ok := call["name"].(string); ok && name != "" && call["message"] == name {
			delete(call, "message")
		}
		addNativeRecoveryCopy(inputs, call["id"], call["name"], call["input"], "receipts")
		addNativeRecoveryCopy(results, receipt["tool_use_id"], nil, recoveryResultValue(receipt["content"]), "receipts")
	}
	cli := IsClaudeCodeInstructions(system)
	for _, field := range []string{"messages", "input"} {
		list, _ := record[field].([]any)
		kept := list[:0]
		for i, message := range list {
			object, _ := message.(map[string]any)
			if cli && field == "messages" && i > 0 && object["role"] == "user" && len(object) == 2 {
				prev, _ := list[i-1].(map[string]any)
				id, _ := prev["tool_call_id"].(string)
				if prev["role"] == "tool" && id != "" && results[id].section == "receipts" {
					// The raw CLI transcript can still contain a transport
					// counter even though the live result already omitted it.
					if text, ok := object["content"].(string); ok && IsClaudeCodeBudgetReminder(text) {
						continue
					}
					if redundantCLIImageEnvelope(prev, object, id, inputs[id], results[id]) {
						setNativeRecoveryReference(prev, "content", "recovery_content_from", "receipts")
						continue
					}
				}
			}
			if text, ok := object["content"].(string); ok && text != "" {
				switch {
				case i == 0 && object["role"] == "system" && system != "" && NativeSystemInstructions(text, cli) == system:
					setNativeRecoveryReference(object, "content", "recovery_content_from", "active_system")
				case object["role"] == "user" && text == task:
					setNativeRecoveryReference(object, "content", "recovery_content_from", "task")
				}
			}
			kept = append(kept, message)
			if object["role"] == "assistant" {
				calls, _ := object["tool_calls"].([]any)
				for _, item := range calls {
					call, _ := item.(map[string]any)
					id, _ := call["id"].(string)
					if call["type"] == "function" {
						fn, _ := call["function"].(map[string]any)
						linkNativeRecoveryArguments(fn, inputs[id])
					}
				}
			} else if object["role"] == "tool" {
				id, _ := object["tool_call_id"].(string)
				linkNativeRecoveryResult(object, "content", results[id])
			}
			id, _ := object["call_id"].(string)
			switch object["type"] {
			case "function_call":
				linkNativeRecoveryArguments(object, inputs[id])
			case "function_call_output":
				linkNativeRecoveryResult(object, "output", results[id])
			}
			blocks, _ := object["content"].([]any)
			for _, entry := range blocks {
				block, _ := entry.(map[string]any)
				switch block["type"] {
				case "tool_use":
					if object["role"] == "assistant" {
						id, _ := block["id"].(string)
						if copy := inputs[id]; copy.name != "" && copy.name == block["name"] {
							linkNativeRecoveryCopy(block, "input", "recovery_input_from", copy, block["input"])
						}
					}
				case "tool_result":
					if object["role"] == "user" {
						id, _ := block["tool_use_id"].(string)
						linkNativeRecoveryResult(block, "content", results[id])
					}
				}
			}
		}
		if len(kept) != len(list) {
			record[field] = kept
		}
	}
}

// The Chat adapter represents a screenshot twice: a placeholder plus a
// labelled user envelope, and the actual image in the tool receipt. Only
// collapse the exact transport wrapper. The original request, image blocks,
// order, errors, user text and authoritative receipt are never modified.
func redundantCLIImageEnvelope(prev, msg map[string]any, id string, call, result nativeRecoveryCopy) bool {
	if prev["content"] != "[The tool returned an image; it follows in the next message.]" ||
		call.section != "receipts" || call.name == "" || result.section != "receipts" {
		return false
	}
	if _, exists := prev["recovery_content_from"]; exists {
		return false
	}
	blocks, _ := msg["content"].([]any)
	images, _ := result.value.([]any)
	if len(images) == 0 || (len(blocks) != len(images)+1 && len(blocks) != len(images)+2) {
		return false
	}
	marker, _ := blocks[0].(map[string]any)
	want := "[From the result of " + call.name + " (tool call " + id + "):]"
	if len(marker) != 2 || marker["type"] != "text" || marker["text"] != want {
		return false
	}
	if len(blocks) == len(images)+2 {
		last, _ := blocks[len(blocks)-1].(map[string]any)
		text, _ := last["text"].(string)
		if len(last) != 2 || last["type"] != "text" || !IsClaudeCodeBudgetReminder(text) {
			return false
		}
	}
	for i, item := range images {
		image, _ := item.(map[string]any)
		ref, _ := image["image_id"].(string)
		if image["type"] != "recovery_image_reference" || ref == "" || !reflect.DeepEqual(item, blocks[i+1]) {
			return false
		}
	}
	return true
}

func addNativeRecoveryCopy(copies map[string]nativeRecoveryCopy, rawID, rawName, value any, section string) {
	id, _ := rawID.(string)
	if id != "" && value != nil {
		name, _ := rawName.(string)
		if old, ok := copies[id]; ok && (old.name != name || !reflect.DeepEqual(old.value, value)) {
			copies[id] = nativeRecoveryCopy{} // ambiguous ID
			return
		}
		copies[id] = nativeRecoveryCopy{section: section, name: name, value: value}
	}
}

func linkNativeRecoveryArguments(fn map[string]any, copy nativeRecoveryCopy) {
	raw, ok := fn["arguments"].(string)
	if !ok || copy.name == "" || fn["name"] != copy.name || !json.Valid([]byte(raw)) {
		return
	}
	var args map[string]any
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&args) == nil && args != nil {
		linkNativeRecoveryCopy(fn, "arguments", "recovery_input_from", copy, args)
	}
}

func linkNativeRecoveryResult(object map[string]any, field string, copy nativeRecoveryCopy) {
	// withNativeResultContext may have prepended a separate context block.
	// Compare only the payload in that case. The receipt keeps both blocks.
	value := recoveryResultValue(object[field])
	if parts, ok := copy.value.([]any); ok && len(parts) == 2 && copy.section == "receipts" {
		if header, ok := recoveryResultValue(parts[:1]).(string); ok &&
			(strings.HasPrefix(header, "Client context:\n") || strings.HasPrefix(header, "User context:\n")) &&
			strings.HasSuffix(header, "\n\nTool output:") {
			if _, text := value.(string); text {
				copy.value = recoveryResultValue(parts[1:])
			}
		}
	}
	linkNativeRecoveryCopy(object, field, "recovery_content_from", copy, value)
}

func linkNativeRecoveryCopy(block map[string]any, field, reference string, copy nativeRecoveryCopy, value any) {
	if copy.section != "" && reflect.DeepEqual(value, copy.value) {
		setNativeRecoveryReference(block, field, reference, copy.section)
	}
}

func setNativeRecoveryReference(block map[string]any, field, reference, section string) {
	if _, exists := block[reference]; !exists {
		block[reference] = section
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

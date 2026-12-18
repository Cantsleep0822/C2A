package service

import (
	"encoding/json"
	"reflect"
	"slices"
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

// Keep verified calls intact. Link matching payloads and encode changed
// arguments as exact deltas in the detached transcript after image hashing.
func compactNativeRecoveryHistory(value any, system string) {
	record, _ := value.(map[string]any)
	task, _ := record["task"].(string)
	inputs, results := map[string]nativeRecoveryCopy{}, map[string]nativeRecoveryCopy{}
	indexVerifiedCopies(record, inputs, results)
	receipts, _ := record["receipts"].([]any)
	for _, entry := range receipts {
		receipt, _ := entry.(map[string]any)
		call, _ := receipt["tool_call"].(map[string]any)
		// Keep nulls inside the actual arguments, including field resets.
		for key, v := range call {
			if v == nil && key != "input" {
				delete(call, key)
			}
		}
		if receipt["type"] == "" {
			delete(receipt, "type")
		}
		if name, ok := call["name"].(string); ok && name != "" && call["message"] == name {
			delete(call, "message")
		}
		addNativeRecoveryCopy(inputs, call["id"], call["name"], call["input"], "receipts")
		addNativeRecoveryCopy(results, receipt["tool_use_id"], nil, recoveryResultValue(receipt["content"]), "receipts")
	}
	if IsClaudeCodeInstructions(system) {
		for id, result := range results {
			if call := inputs[id]; call.section != "" && call.section == result.section {
				result.name = call.name
				results[id] = result
			}
		}
	}
	compactCallerTranscript(record, inputs, results, system, task)
}

// A completed conversation may itself start with an older recovery. Index
// its verified calls too, so a new client transcript doesn't copy them in
// full at every boundary. An ambiguous ID cannot be used as a reference.
func indexVerifiedCopies(record map[string]any, inputs, results map[string]nativeRecoveryCopy) {
	verified, _ := record["verified_source_messages"].([]any)
	for _, message := range verified {
		object, _ := message.(map[string]any)
		if prior, ok := object["previous_recovery_record"].(map[string]any); ok {
			indexVerifiedCopies(prior, inputs, results)
			receipts, _ := prior["receipts"].([]any)
			for _, item := range receipts {
				r, _ := item.(map[string]any)
				call, _ := r["tool_call"].(map[string]any)
				addNativeRecoveryCopy(inputs, call["id"], call["name"], call["input"], "verified_source_messages")
				addNativeRecoveryCopy(results, r["tool_use_id"], nil, recoveryResultValue(r["content"]), "verified_source_messages")
			}
		}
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
}

func compactCallerTranscript(record map[string]any, inputs, results map[string]nativeRecoveryCopy, system, task string) {
	cli := IsClaudeCodeInstructions(system)
	for _, field := range []string{"messages", "input"} {
		list, _ := record[field].([]any)
		kept := list[:0]
		for i, message := range list {
			object, _ := message.(map[string]any)
			if cli && object["role"] == "system" {
				if compactCLISystemMessage(object) {
					continue
				}
				if i > 0 && field == "messages" {
					prev, _ := list[i-1].(map[string]any)
					if prev["role"] == "user" {
						linkCLIReceiptContext(prev, object, results)
					}
				}
			}
			if cli && field == "messages" && i > 0 && object["role"] == "user" && len(object) == 2 {
				prev, _ := list[i-1].(map[string]any)
				id, _ := prev["tool_call_id"].(string)
				if prev["role"] == "tool" && id != "" && results[id].section != "" {
					if blocks, ok := object["content"].([]any); ok {
						if text, only := recoveryResultValue(blocks).(string); only && IsClaudeCodeReceiptMetadata(text) {
							continue
						}
					}
					// The raw CLI transcript can still contain a transport
					// counter even though the live result already omitted it.
					if text, ok := object["content"].(string); ok {
						if update := ClaudeCodeReminderContext(text); update != text {
							if update == "" {
								continue
							}
							text, object["content"] = update, update
						}
						notice, placeholder := ClaudeCodePlaceholderContext(text)
						if placeholder {
							text = notice
						}
						if (placeholder || ClaudeCodeReminderOnly(text)) && sameReceiptContext(results[id].value, text) {
							setNativeRecoveryReference(object, "content", "recovery_content_from", "preceding_tool_context")
						}
					}
					if redundantCLIImageEnvelope(prev, object, id, inputs[id], results[id]) {
						setNativeRecoveryReference(prev, "content", "recovery_content_from", results[id].section)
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
			if cli && object["role"] == "user" && len(blocks) > 1 {
				// Messages can carry a sibling reminder beside a result in
				// the same user array. Never descend into the result itself.
				keptBlocks := blocks[:0]
				linked := false
				for _, item := range blocks {
					part, _ := item.(map[string]any)
					if part["type"] == "tool_result" {
						id, _ := part["tool_use_id"].(string)
						linked = id != "" && results[id].section != ""
					}
					if linked && part["type"] == "text" {
						if text, ok := part["text"].(string); ok {
							if update := ClaudeCodeReminderContext(text); update != text {
								if update == "" && len(part) == 2 {
									continue
								}
								part["text"] = update
							}
						}
					}
					keptBlocks = append(keptBlocks, item)
				}
				if len(keptBlocks) < len(blocks) {
					blocks, object["content"] = keptBlocks, keptBlocks
				}
			}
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
			if cli && object["role"] == "user" && len(blocks) == 2 {
				linkCLIReceiptContext(object, nil, results)
			}
		}
		if len(kept) != len(list) {
			record[field] = kept
		}
	}
}

// The CLI sends a skill reference beside a receipt or a system update in
// the next message. Only link a complete, byte-identical companion to the
// same verified call. Never scan arbitrary user text or nested tool data.
func linkCLIReceiptContext(user, system map[string]any, results map[string]nativeRecoveryCopy) {
	blocks, _ := user["content"].([]any)
	if len(blocks) == 0 || len(blocks) > 2 {
		return
	}
	receipt, _ := blocks[0].(map[string]any)
	id, _ := receipt["tool_use_id"].(string)
	result := results[id]
	parts, _ := result.value.([]any)
	if _, present := receipt["content"]; present || receipt["type"] != "tool_result" || id == "" || result.name == "" || result.section == "" ||
		receipt["recovery_content_from"] != result.section || len(parts) < 2 {
		return
	}
	// Keep short updates inline when a reference would cost as much.
	const minReferenceBytes = 80
	if system != nil {
		text, _ := recoveryResultValue(system["content"]).(string)
		tail, _ := recoveryResultValue(parts[len(parts)-1:]).(string)
		if len(text) > minReferenceBytes && tail == "<system-reminder>\n"+text+"\n</system-reminder>" {
			setNativeRecoveryReference(system, "content", "recovery_content_from", "preceding_tool_context")
		}
		return
	}
	if result.name != "Skill" || receipt["is_error"] == true || len(blocks) != 2 {
		return
	}
	companion, _ := blocks[1].(map[string]any)
	text, _ := companion["text"].(string)
	skill, _ := recoveryResultValue(parts[1:2]).(string)
	if len(companion) == 2 && companion["type"] == "text" && len(text) > minReferenceBytes && skill == "Skill reference:\n"+text {
		setNativeRecoveryReference(companion, "text", "recovery_content_from", "preceding_tool_context")
	}
}

// The Chat adapter represents a screenshot twice: a placeholder plus a
// labelled user envelope, and the actual image in the tool receipt. Only
// collapse the exact transport wrapper. The original request, image blocks,
// order, errors, user text and authoritative receipt are never modified.
func redundantCLIImageEnvelope(prev, msg map[string]any, id string, call, result nativeRecoveryCopy) bool {
	if prev["content"] != "[The tool returned an image; it follows in the next message.]" ||
		call.section == "" || call.name == "" || result.section != call.section {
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
		if len(last) != 2 || last["type"] != "text" || !IsClaudeCodeReceiptMetadata(text) {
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

// Apply the same CLI projection to the detached transcript as to the live
// request. Keep any other fields, block types and original admission bytes.
func compactCLISystemMessage(object map[string]any) bool {
	if text, ok := object["content"].(string); ok {
		update := ClaudeCodeSystemUpdate(NativeSystemInstructions(text, true))
		object["content"] = update
		return update == "" && len(object) == 2
	}
	blocks, _ := object["content"].([]any)
	kept := blocks[:0]
	for _, item := range blocks {
		block, _ := item.(map[string]any)
		if text, ok := block["text"].(string); ok && (block["type"] == "text" || block["type"] == "input_text") {
			update := ClaudeCodeSystemUpdate(NativeSystemInstructions(text, true))
			if update == "" && len(block) == 2 {
				continue
			}
			block["text"] = update
		}
		kept = append(kept, item)
	}
	if len(kept) < len(blocks) {
		object["content"] = kept
		return len(kept) == 0 && len(object) == 2
	}
	return false
}

func sameReceiptContext(content any, text string) bool {
	parts, _ := content.([]any)
	if len(parts) < 2 {
		return false
	}
	header, _ := recoveryResultValue(parts[:1]).(string)
	tail := recoveryResultValue(parts[len(parts)-1:])
	return tail == text || tail == "Client context:\n"+text ||
		header == "Client context:\n"+text+"\n\nTool output:" ||
		header == "User context:\n"+text+"\n\nTool output:"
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
	if !ok || copy.name == "" || fn["name"] != copy.name || copy.section == "" || !json.Valid([]byte(raw)) {
		return
	}
	var args map[string]any
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&args) != nil || args == nil {
		return
	}
	if reflect.DeepEqual(args, copy.value) {
		setNativeRecoveryReference(fn, "arguments", "recovery_input_from", copy.section)
		return
	}
	// A client may add defaults (e.g. replace_all:false), change cwd or
	// rewrite one argument. Preserve the exact client delta, including nulls
	// and absent keys, without quoting an entire edit a second time.
	original, ok := copy.value.(map[string]any)
	if !ok || len(raw) < 384 {
		return
	}
	for _, k := range []string{"recovery_input_from", "client_overrides", "client_omitted_keys"} {
		if _, exists := fn[k]; exists {
			return
		}
	}
	var missing []string
	for key, old := range original {
		if v, exists := args[key]; !exists {
			missing = append(missing, key)
		} else if reflect.DeepEqual(old, v) {
			delete(args, key)
		}
	}
	slices.Sort(missing)
	delta, err := json.Marshal([]any{args, missing})
	if err != nil || len(delta)+128 >= len(raw) {
		return
	}
	setNativeRecoveryReference(fn, "arguments", "recovery_input_from", copy.section)
	if len(args) > 0 {
		fn["client_overrides"] = args
	}
	if len(missing) > 0 {
		fn["client_omitted_keys"] = missing
	}
}

func linkNativeRecoveryResult(object map[string]any, field string, copy nativeRecoveryCopy) {
	// Keep the old context headings readable for retained sessions.
	value := recoveryResultValue(object[field])
	if parts, ok := copy.value.([]any); ok && len(parts) == 2 && copy.section != "" {
		if tail, ok := recoveryResultValue(parts[1:]).(string); ok && (strings.HasPrefix(tail, "Client context:\n") ||
			copy.name != "" && (ClaudeCodeReminderOnly(tail) || copy.name == "Skill" && strings.HasPrefix(tail, "Skill reference:\n"))) {
			copy.value = recoveryResultValue(parts[:1])
		} else if header, ok := recoveryResultValue(parts[:1]).(string); ok &&
			(strings.HasPrefix(header, "Client context:\n") || strings.HasPrefix(header, "User context:\n")) &&
			strings.HasSuffix(header, "\n\nTool output:") {
			if _, text := value.(string); text {
				copy.value = recoveryResultValue(parts[1:])
			}
		}
	}
	// Only link a transformed fixed status if the verified receipt for
	// this exact call already contains the corresponding wire value.
	if object["is_error"] != true && copy.section != "" {
		switch {
		case copy.name == "ScheduleWakeup" && value == cliNoWakeup && copy.value == cliLoopStopped,
			copy.name == "EnterPlanMode" && value == cliEnteredPlan && copy.value == cliPlanEntered,
			copy.name == "ExitPlanMode" && value == cliExitedNoPlan && copy.value == cliPlanExited:
			value = copy.value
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

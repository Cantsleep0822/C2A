package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"strings"
)

// Long workflows can cross 128 small calls without approaching a byte
// limit. The independent argument, receipt and final record caps still apply.
const nativePendingToolHistoryLimit = 512

type nativeToolAction struct {
	name      string
	arguments [sha256.Size]byte
}

// Keep only fingerprints for client and managed calls in this completion.
type nativePendingToolHistory struct {
	actions         map[nativeToolAction]struct{}
	unavailable     bool
	enforced        bool
	clientConfirmed bool
}

func (s *nativeSession) bufferToolDelivery(b *NativeBlock) bool {
	return b.Type == "tool_use" || s.toolHistory.enforced && b.Type == "mcp_tool_use" ||
		(b.Type == "server_tool_use" || b.Type == "tool_result") && webSandboxName(b.InternalName) != ""
}

func (s *nativeSession) admitToolAction(history *nativePendingToolHistory, block NativeBlock) error {
	name := block.Name
	if block.Type == "mcp_tool_use" && block.InternalName != "" {
		name = block.InternalName
	}
	if block.Type == "tool_use" && block.transportReadCandidate() && IsClaudeCodeInstructions(s.system) && s.transportReplayRead(block) {
		// A new call can observe a file after an intervening write. The caller
		// still executes it, and call IDs are checked before reaching this point.
		return nil
	}
	guard := history.enforced && !(history.clientConfirmed && block.Type == "tool_use")
	return history.admit(name, block.Input, guard, name == "Bash" && s.claudeCodeReplayTool(block))
}

// Trust the caller's registered Claude Code contract, never a claim supplied
// by a model, a managed tool, or a generic client tool of the same name.
func (s *nativeSession) claudeCodeReplayTool(block NativeBlock) bool {
	if block.Type != "tool_use" || block.Freeform || (block.Name != "Read" && block.Name != "Bash") ||
		s.managed[block.Name] != nil || !IsClaudeCodeInstructions(s.system) {
		return false
	}
	for _, tool := range s.tools {
		if tool["name"] != block.Name {
			continue
		}
		schema, _ := tool["input_schema"].(map[string]any)
		if descriptor, ok := tool["custom"].(map[string]any); schema == nil && ok {
			schema, _ = descriptor["input_schema"].(map[string]any)
		}
		if schema["type"] != "object" || schema["additionalProperties"] != false {
			return false
		}
		properties, _ := schema["properties"].(map[string]any)
		if block.Name == "Bash" {
			command, _ := properties["command"].(map[string]any)
			description, _ := properties["description"].(map[string]any)
			return command["type"] == "string" && description["type"] == "string" && sameJSON(schema["required"], []string{"command"})
		}
		if !sameJSON(schema["required"], []string{"file_path"}) || properties["file_path"] == nil {
			return false
		}
		fileReadProperties := map[string]string{
			"file_path": "string", "pages": "string", "offset": "integer", "limit": "integer", "allow_large": "boolean",
		}
		for key, property := range properties {
			descriptor, _ := property.(map[string]any)
			kind, _ := descriptor["type"].(string)
			if want := fileReadProperties[key]; want == "" || (kind != want && (want != "integer" || kind != "number")) {
				return false
			}
		}
		return true
	}
	return false
}

func claudeCodeReadArguments(raw json.RawMessage) bool {
	var input struct {
		FilePath   string `json:"file_path"`
		Pages      string `json:"pages"`
		Offset     int64  `json:"offset"`
		Limit      int64  `json:"limit"`
		AllowLarge bool   `json:"allow_large"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(&input) == nil && strings.TrimSpace(input.FilePath) != ""
}

// Check complete calls before delivering or executing them.
func (h *nativePendingToolHistory) admit(name string, input json.RawMessage, enforce, ignoreDescription bool) error {
	if h.unavailable && !enforce {
		return nil
	}
	action, valid := nativeToolActionFingerprint(name, input, ignoreDescription)
	_, duplicate := h.actions[action]
	if enforce && duplicate {
		return recoveryError("tool_replay_blocked", "Tool action already issued in this completion was blocked")
	}
	if h.unavailable || !valid || (len(h.actions) >= nativePendingToolHistoryLimit && !duplicate) {
		if enforce {
			return recoveryError("tool_history_unavailable", "Cannot verify whether this tool action was already issued")
		}
		h.actions, h.unavailable = nil, true
		return nil
	}
	if !duplicate {
		if h.actions == nil {
			h.actions = make(map[nativeToolAction]struct{})
		}
		h.actions[action] = struct{}{}
	}
	return nil
}

// Inputs have already passed tool validation. Canonical object serialization
// ignores key order and whitespace while retaining the spelling of numbers.
func nativeToolActionFingerprint(name string, input json.RawMessage, ignoreDescription bool) (nativeToolAction, bool) {
	var args map[string]any
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.UseNumber()
	if err := decoder.Decode(&args); err != nil || args == nil {
		return nativeToolAction{}, false
	}
	if ignoreDescription {
		delete(args, "description")
	}
	canonical, err := json.Marshal(args)
	if err != nil {
		return nativeToolAction{}, false
	}
	return nativeToolAction{name: name, arguments: sha256.Sum256(canonical)}, true
}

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

// A cold checkpoint only indexes the last client and server calls. Keep the
// identities exposed by the verified branch so earlier calls cannot be issued
// again by the copied conversation, even when the caller omits its transcript.
func nativeForkToolIDs(branch []nativeForkMessage) map[string]struct{} {
	var ids map[string]struct{}
	for _, message := range branch {
		var blocks []json.RawMessage
		if err := json.Unmarshal(message.Fields["content"], &blocks); err != nil {
			continue
		}
		for _, raw := range blocks {
			var block struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				ToolUseID string `json:"tool_use_id"`
			}
			if err := json.Unmarshal(raw, &block); err != nil {
				continue
			}
			var id string
			switch {
			case block.Type == "tool_use" || block.Type == "server_tool_use" || block.Type == "mcp_tool_use":
				id = block.ID
			case block.Type == "tool_result" || ServerResultType(block.Type):
				id = block.ToolUseID
			}
			if id != "" {
				if ids == nil {
					ids = make(map[string]struct{})
				}
				ids[id] = struct{}{}
			}
		}
	}
	return ids
}

func (b *claudeNativeBackend) hasCopiedToolID(id string) bool {
	_, exists := b.copiedToolIDs[id]
	return exists
}

func nativeCopiedToolID(backend NativeBackend, id string) bool {
	history, ok := backend.(interface{ hasCopiedToolID(string) bool })
	return ok && history.hasCopiedToolID(id)
}

func nativeCopiedToolIDs(backend NativeBackend) map[string]struct{} {
	switch b := backend.(type) {
	case *claudeNativeBackend:
		return b.copiedToolIDs
	case *nativePendingBackend:
		return b.copiedToolIDs
	default:
		return nil
	}
}

type nativeToolAction struct {
	name      string
	arguments [sha256.Size]byte
}

// Keep only fingerprints for client and managed calls in this completion.
// A pending fork needs the history even when the candidate assigns a fresh ID.
type nativePendingToolHistory struct {
	actions         map[nativeToolAction]struct{}
	observed        bool
	unavailable     bool
	enforced        bool
	clientConfirmed bool
}

func (s *nativeSession) bufferToolDelivery(blockType string) bool {
	return blockType == "tool_use" || (s.pendingForkTools.enforced && blockType == "mcp_tool_use")
}

func (s *nativeSession) admitToolAction(history *nativePendingToolHistory, block NativeBlock, probe bool) error {
	name := block.Name
	if block.Type == "mcp_tool_use" && block.InternalName != "" {
		name = block.InternalName
	}
	if block.Type == "tool_use" && block.transportReadCandidate() && IsClaudeCodeInstructions(s.system) && s.transportReplayRead(block) {
		// A new call can observe a file after an intervening write. The caller
		// still executes it, and call IDs are checked before reaching this point.
		if !probe {
			history.observed = true
		}
		return nil
	}
	guard := probe || history.enforced && !(history.clientConfirmed && block.Type == "tool_use")
	return history.admit(name, block.Input, probe, guard, name == "Bash" && s.claudeCodeReplayTool(block))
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

// Probing a candidate must leave the source history untouched. After admission,
// keep checking complete calls before delivering or executing them.
func (h *nativePendingToolHistory) admit(name string, input json.RawMessage, probe, enforce, ignoreDescription bool) error {
	if h.unavailable && !enforce {
		return nil
	}
	action, valid := nativeToolActionFingerprint(name, input, ignoreDescription)
	_, duplicate := h.actions[action]
	if enforce && duplicate {
		return forkError("tool_replay_blocked", "Tool action already issued in this completion was blocked")
	}
	if h.unavailable || !valid || (len(h.actions) >= nativePendingToolHistoryLimit && !duplicate) {
		if enforce {
			return forkError("tool_history_unavailable", "Cannot verify whether this tool action was already issued")
		}
		h.actions, h.unavailable = nil, true
		return nil
	}
	if !probe && !duplicate {
		if h.actions == nil {
			h.actions = make(map[nativeToolAction]struct{})
		}
		h.actions[action] = struct{}{}
		h.observed = true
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

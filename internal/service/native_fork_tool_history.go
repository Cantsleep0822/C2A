package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
)

const nativePendingToolHistoryLimit = 128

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
	actions     map[nativeToolAction]struct{}
	unavailable bool
	enforced    bool
}

func (s *nativeSession) bufferToolDelivery(blockType string) bool {
	return blockType == "tool_use" || (s.pendingForkTools.enforced && blockType == "mcp_tool_use")
}

// Probing a candidate must leave the source history untouched. After admission,
// keep checking complete calls before delivering or executing them.
func (h *nativePendingToolHistory) admit(name string, input json.RawMessage, probe bool) error {
	enforce := h.enforced || probe
	if h.unavailable && !enforce {
		return nil
	}
	action, valid := nativeToolActionFingerprint(name, input)
	_, duplicate := h.actions[action]
	if enforce && duplicate {
		return forkError("tool_replay_blocked", "Candidate repeated a tool action from this completion")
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
	}
	return nil
}

// Inputs have already passed tool validation. Canonical object serialization
// ignores key order and whitespace while retaining the spelling of numbers.
func nativeToolActionFingerprint(name string, input json.RawMessage) (nativeToolAction, bool) {
	var args map[string]any
	decoder := json.NewDecoder(bytes.NewReader(input))
	decoder.UseNumber()
	if err := decoder.Decode(&args); err != nil || args == nil {
		return nativeToolAction{}, false
	}
	canonical, err := json.Marshal(args)
	if err != nil {
		return nativeToolAction{}, false
	}
	return nativeToolAction{name: name, arguments: sha256.Sum256(canonical)}, true
}

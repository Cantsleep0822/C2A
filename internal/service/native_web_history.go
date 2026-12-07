package service

import (
	"encoding/json"
	"maps"
	"regexp"
)

// These are observations of completed upstream tools, never executable client
// calls or transferable sandbox state. Keep them across HTTP tool turns and
// evidence handoffs, but only for the current logical completion.
type nativeWebToolRecord struct {
	Call   NativeBlock  `json:"call"`
	Result *NativeBlock `json:"result,omitempty"`
}

type nativeWebToolHistory struct {
	Records   []nativeWebToolRecord `json:"records,omitempty"`
	Truncated bool                  `json:"truncated,omitempty"`
	Invalid   bool                  `json:"invalid,omitempty"`
	bytes     int
}

func (h *nativeWebToolHistory) keep(block NativeBlock) {
	if !block.WebInternal || h.Truncated || h.Invalid {
		return
	}
	raw, err := json.Marshal(block)
	if err != nil || len(raw)+h.bytes > 1<<20 {
		h.Truncated = true
		return
	}
	block.Extra = maps.Clone(block.Extra)
	if block.Type == "server_tool_use" {
		for _, record := range h.Records {
			if record.Call.ID == block.ID {
				h.Invalid = true
				return
			}
		}
		if len(h.Records) >= 64 {
			h.Truncated = true
			return
		}
		h.Records = append(h.Records, nativeWebToolRecord{Call: block})
	} else {
		id, _ := block.Field("tool_use_id").(string)
		found := false
		for i := range h.Records {
			if h.Records[i].Call.ID == id && h.Records[i].Result == nil {
				h.Records[i].Result = &block
				found = true
				break
			}
		}
		if !found {
			h.Invalid = true
			return
		}
	}
	h.bytes += len(raw)
}

func (s *nativeSession) quotaWebHistoryReason() string {
	h := s.webHistory
	if h.Truncated {
		return "web_history_truncated"
	}
	if h.Invalid {
		return "web_history_invalid"
	}
	paired := make(map[string]bool, len(h.Records))
	for _, record := range h.Records {
		call, result := record.Call, record.Result
		if call.ID == "" || result == nil || call.ToolBlocked || result.Field("tool_use_id") != call.ID {
			return "web_history_incomplete"
		}
		// A complete create_file contains all of its file bytes in the input.
		// Other sandbox tools may depend on processes, files or opaque handles
		// not represented in their results; do not infer portability from stop.
		if nativeWebNoopRecord(call, *result) {
			paired[call.ID] = true
			continue
		}
		var input map[string]json.RawMessage
		if call.Name != "create_file" || json.Unmarshal(call.Input, &input) != nil || input == nil {
			return "web_tool_state_not_portable"
		}
		for key := range input {
			if key != "path" && key != "file_text" && key != "description" {
				return "web_tool_state_not_portable"
			}
		}
		var path string
		var content *string
		if json.Unmarshal(input["path"], &path) != nil || path == "" ||
			json.Unmarshal(input["file_text"], &content) != nil || content == nil {
			return "web_history_incomplete"
		}
		if !nativeWebTextResult(*result) {
			return "web_tool_result_not_text"
		}
		paired[call.ID] = true
	}
	for id := range s.webCalls {
		if !paired[id] {
			return "web_history_incomplete"
		}
	}
	return ""
}

// Only completed literal echo statements (optionally after a failed cd to the
// non-directory /dev/null) have no sandbox state. Substitutions and writes are
// excluded, and arbitrary shell commands remain non-transferable.
var nativeWebNoopCommand = regexp.MustCompile("^(?:cd /dev/null 2>&1;[ \\t]*)?echo[ \\t]+(?:\"[^\"$`\\\\\\r\\n]*\"|'[^'\\r\\n]*')$")

func nativeWebNoopRecord(call, result NativeBlock) bool {
	if call.Name != "bash_tool" || call.Field("tool_origin") != "first_party" ||
		result.Field("tool_origin") != "first_party" || result.Field("is_error") == true || !nativeWebTextResult(result) {
		return false
	}
	var args struct {
		Command     string `json:"command"`
		Description string `json:"description"`
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(call.Input, &args) != nil || json.Unmarshal(call.Input, &fields) != nil {
		return false
	}
	for key := range fields {
		if key != "command" && key != "description" {
			return false
		}
	}
	return nativeWebNoopCommand.MatchString(args.Command)
}

func nativeWebTextResult(block NativeBlock) bool {
	if block.Type != "tool_result" || len(block.Extra["content"]) == 0 {
		return false
	}
	var content any
	if json.Unmarshal(block.Extra["content"], &content) != nil {
		return false
	}
	if _, ok := content.(string); ok {
		return true
	}
	items, ok := content.([]any)
	if !ok || len(items) == 0 {
		return false
	}
	for _, item := range items {
		part, ok := item.(map[string]any)
		if !ok || part["type"] != "text" {
			return false
		}
		if _, ok := part["text"].(string); !ok {
			return false
		}
	}
	return true
}

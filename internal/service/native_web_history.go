package service

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"strings"
)

// These are observations of completed upstream tools, never executable client
// calls or transferable sandbox state. Keep them across HTTP tool turns and
// evidence handoffs, but only for the current logical completion.
type nativeWebToolRecord struct {
	Call   NativeBlock  `json:"call"`
	Result *NativeBlock `json:"result,omitempty"`
}

// Retain the argument and result data without sending web display metadata
// such as timestamps, progress updates or presentation fields to the model.
func (r nativeWebToolRecord) evidence() nativeWebToolRecord {
	call := NativeBlock{Type: r.Call.Type, ID: r.Call.ID, Name: r.Call.Name, Input: r.Call.Input}
	if origin := r.Call.Extra["tool_origin"]; len(origin) > 0 {
		call.Extra = map[string]json.RawMessage{"tool_origin": origin}
	}
	result := NativeBlock{Type: r.Result.Type, Name: r.Result.Name, Extra: make(map[string]json.RawMessage, 4)}
	for _, key := range [...]string{"tool_use_id", "content", "is_error", "tool_origin"} {
		if raw := r.Result.Extra[key]; len(raw) > 0 {
			result.Extra[key] = raw
		}
	}
	return nativeWebToolRecord{Call: call, Result: &result}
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

func (s *nativeSession) quotaWebHistoryReason(observe NativeObserver) string {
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
		if call.ID == "" || paired[call.ID] || result == nil || result.Field("tool_use_id") != call.ID ||
			(result.Name != "" && result.Name != call.Name) || nativeWebIncomplete(call) || nativeWebIncomplete(*result) {
			reportUnverifiedWebTool(observe, call.Name)
			return "web_history_incomplete"
		}
		if reason := nativeWebRecordReason(call, *result); reason != "" {
			reportUnverifiedWebTool(observe, call.Name)
			return reason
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

// Snapshot validation can stop before candidate selection. Report the same
// bounded label there as on a live stream, never arbitrary names or arguments.
func reportUnverifiedWebTool(observe NativeObserver, name string) {
	stage := "web_tool_unverified"
	if name == "bash_tool" {
		stage = "web_shell_unverified"
	}
	observe.record(NativeObservation{Stage: stage, Reason: webToolLabel(name)})
}

func nativeWebIncomplete(block NativeBlock) bool {
	return block.ToolBlocked || block.Field("cut_off") == true || block.Field("truncated") == true
}

var nativePublicSkillTextPath = regexp.MustCompile(`^/mnt/skills/public/(?:[a-zA-Z0-9_][a-zA-Z0-9_.-]*/)+[a-zA-Z0-9_][a-zA-Z0-9_.-]*\.(?:md|txt)$`)

func nativeWebRecordReason(call, result NativeBlock) string {
	if webQueryTool(call.Name) {
		// Both streaming and stored website records can omit tool_origin.
		// Require a closed, matched text observation. Never transfer an
		// outstanding approval, a connector session or an executable tool.
		if !call.WebInternal || !result.WebInternal || call.Type != "server_tool_use" ||
			call.ID == "" || result.Field("tool_use_id") != call.ID || result.Name != "" && result.Name != call.Name ||
			nativeWebIncomplete(call) || nativeWebIncomplete(result) || validateNativeToolArguments(&call, nil) != nil {
			return "web_history_incomplete"
		}
		for _, b := range [...]NativeBlock{call, result} {
			if origin := b.Field("tool_origin"); origin != nil && origin != "first_party" {
				return "web_tool_state_not_portable"
			}
			if hasWebConnectorState(b) {
				return "web_tool_state_not_portable"
			}
		}
		status := result.Field("status")
		if result.Field("awaiting_approval") == true || call.Field("awaiting_approval") == true ||
			status != nil && status != "completed" {
			return "web_history_incomplete"
		}
		if !nativeWebTextResult(result) {
			return "web_tool_result_not_text"
		}
		if call.Name == "list_mcp_resources" || call.Name == "read_resource_link" {
			// A failed lookup/denial has no resource to move. A successful
			// one must belong to an explicitly permitted public source.
			key, _ := call.Field("approval_key").(string)
			if result.Field("is_error") != true && !allowResourceOnce(call, key) {
				return "web_tool_state_not_portable"
			}
		}
		return ""
	}
	if nativeWebNoopRecord(call, result) || nativeWebPathRejected(call, result) || nativeWebBashWorkdirRejected(call, result) {
		return ""
	}
	// A complete create_file contains its text in the input. A view of a
	// bundled public skill contributes only its captured read-only text.
	var input map[string]json.RawMessage
	if (call.Name != "create_file" && call.Name != "view") || json.Unmarshal(call.Input, &input) != nil || input == nil {
		return "web_tool_state_not_portable"
	}
	for key := range input {
		if key != "path" && key != "description" && (call.Name != "create_file" || key != "file_text") {
			return "web_tool_state_not_portable"
		}
	}
	var path string
	if json.Unmarshal(input["path"], &path) != nil || path == "" {
		return "web_history_incomplete"
	}
	if call.Name == "view" {
		if call.Field("tool_origin") != "first_party" || result.Field("tool_origin") != "first_party" || !nativePublicSkillTextPath.MatchString(path) {
			return "web_tool_state_not_portable"
		}
		if result.Field("is_error") != false {
			return "web_history_incomplete"
		}
	} else {
		var content *string
		if json.Unmarshal(input["file_text"], &content) != nil || content == nil {
			return "web_history_incomplete"
		}
	}
	if !nativeWebTextResult(result) {
		return "web_tool_result_not_text"
	}
	return ""
}

// A literal Windows drive path cannot be entered in this Linux sandbox.
// Accept the recorded no-op only when a single command is gated by that
// exact failed cd and the provider confirms the shell did nothing else.
var nativeWebWorkdirCommand = regexp.MustCompile(`^cd[ \t]+([a-zA-Z]:/[a-zA-Z0-9_./-]+)[ \t]+&&[ \t]+node[ \t]+-e[ \t]+"(?:[^"\\$\x60\x00]|\\[^\x00])*"(?:[ \t]+&&[ \t]+node[ \t]+--check[ \t]+[a-zA-Z0-9_./-]+)?(?:[ \t]+&&[ \t]+echo[ \t]+[a-zA-Z0-9_]+)?[ \t]*$`)

func nativeWebBashWorkdirRejected(call, result NativeBlock) bool {
	if call.Name != "bash_tool" || call.Field("tool_origin") != "first_party" ||
		result.Type != "tool_result" || result.Field("tool_origin") != "first_party" ||
		result.Field("tool_use_id") != call.ID || nativeWebIncomplete(call) || nativeWebIncomplete(result) {
		return false
	}
	var args struct {
		Command     string `json:"command"`
		Description string `json:"description"`
	}
	decoder := json.NewDecoder(strings.NewReader(string(call.Input)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&args) != nil {
		return false
	}
	match := nativeWebWorkdirCommand.FindStringSubmatch(args.Command)
	if match == nil {
		return false
	}
	var content []struct{ Type, Text string }
	if json.Unmarshal(result.Extra["content"], &content) != nil || len(content) != 1 || content[0].Type != "text" {
		return false
	}
	var shell struct {
		Code   *int    `json:"returncode"`
		Stdout *string `json:"stdout"`
		Stderr string  `json:"stderr"`
	}
	decoder = json.NewDecoder(strings.NewReader(content[0].Text))
	decoder.DisallowUnknownFields()
	if !json.Valid([]byte(content[0].Text)) || decoder.Decode(&shell) != nil || shell.Code == nil || shell.Stdout == nil {
		return false
	}
	return *shell.Code == 1 && *shell.Stdout == "" &&
		shell.Stderr == "/bin/bash: line 1: cd: "+match[1]+": No such file or directory\n"
}

// This exact first-party validation happens before opening the file. An
// arbitrary is_error result is not proof that a write had no side effects.
func nativeWebPathRejected(call, result NativeBlock) bool {
	if call.Name != "str_replace" || call.Field("tool_origin") != "first_party" ||
		result.Field("tool_origin") != "first_party" || result.Field("is_error") != true ||
		result.Field("tool_use_id") != call.ID {
		return false
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(call.Input, &args) != nil {
		return false
	}
	for key := range args {
		if key != "path" && key != "old_str" && key != "new_str" && key != "description" {
			return false
		}
	}
	var path string
	if json.Unmarshal(args["path"], &path) != nil || len(path) < 3 ||
		!((path[0] >= 'A' && path[0] <= 'Z') || (path[0] >= 'a' && path[0] <= 'z')) ||
		path[1:3] != ":\\" || strings.ContainsAny(path, "\r\n'`\x00") {
		return false
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(result.Extra["content"], &blocks) != nil || len(blocks) != 1 || blocks[0].Type != "text" {
		return false
	}
	return blocks[0].Text == fmt.Sprintf("%s is not an absolute path. Run `realpath '%s'` to get the absolute path, then view that.", path, path)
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

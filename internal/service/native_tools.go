package service

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
)

type nativeToolConfig struct {
	tools    []map[string]any
	managed  map[string]ManagedNativeTool
	freeform NativeTextFormats
}

func sameNativeTextTool(active, requested NativeTextFormats, name string) bool {
	old, wasText := active[name]
	next, isText := requested[name]
	return wasText == isText && (old == next || old != nil && next != nil && old.String() == next.String())
}

func validateNativeToolArguments(block *NativeBlock, freeform NativeTextFormats) error {
	if !block.Freeform {
		// Keep ordinary arguments verbatim, including large file bodies and
		// numbers outside the float64 range. Only the JSON object is required.
		input := bytes.TrimLeft(block.Input, " \t\r\n")
		if len(input) == 0 || input[0] != '{' || !json.Valid(input) {
			return nativeProtocolError("invalid tool arguments")
		}
		return nil
	}
	var object map[string]any
	if json.Unmarshal(block.Input, &object) != nil || object == nil {
		return nativeProtocolError("invalid tool arguments")
	}
	input, ok := object["input"].(string)
	if !ok || len(object) != 1 {
		return nativeProtocolError("free-text tool requires a single string input")
	}
	if pattern := freeform[block.Name]; pattern != nil && !pattern.MatchString(input) {
		return nativeProtocolError("input does not match the grammar for custom tool " + protocolLabel(block.Name))
	}
	return nil
}

// A live web completion cannot replace its tool schema. Claude Code can finish
// discovering MCP tools while a local tool runs, however. Accept additions and
// presentation/transport changes and apply them at the next completion boundary.
// The current stream continues to validate and dispatch against its original set.
func compatibleNativeTools(active, requested []map[string]any) bool {
	byName := make(map[string]map[string]any, len(requested))
	for _, tool := range requested {
		name, _ := tool["name"].(string)
		byName[name] = tool
	}
	for _, tool := range active {
		name, _ := tool["name"].(string)
		next, exists := byName[name]
		if !exists || !sameJSON(nativeToolContract(tool), nativeToolContract(next)) {
			return false
		}
	}
	return true
}

func nativeToolContract(tool map[string]any) map[string]any {
	out := make(map[string]any, len(tool))
	for key, value := range tool {
		switch key {
		case "cache_control", "eager_input_streaming", "description":
			continue
		case "custom":
			if nested, ok := value.(map[string]any); ok {
				value = nativeToolContract(nested)
			}
		}
		out[key] = value
	}
	return out
}

// BuiltinToolKind recognises versioned native tool descriptors. Versions are
// passed through; recognition does not assert that a given web account supports
// the version. Unsupported upstream capabilities remain explicit errors.
func BuiltinToolKind(typ string) (name string, server bool) {
	if typ == "tool_search_tool_regex" || typ == "tool_search_tool_bm25" {
		return typ, true
	}
	if typ == "web_search_v0" {
		return "web_search", true
	}
	for _, family := range []string{"web_search", "web_fetch", "code_execution", "advisor", "tool_search_tool_regex", "tool_search_tool_bm25", "bash", "text_editor", "computer"} {
		version, ok := strings.CutPrefix(typ, family+"_")
		if !ok || len(version) != 8 {
			continue
		}
		valid := true
		for _, c := range version {
			if c < '0' || c > '9' {
				valid = false
			}
		}
		if valid {
			return family, family == "web_search" || family == "web_fetch" || family == "code_execution" || family == "advisor" || strings.HasPrefix(family, "tool_search_tool_")
		}
	}
	return "", false
}

func ServerToolName(tools []map[string]any, name string) bool {
	for _, t := range tools {
		typ, _ := t["type"].(string)
		family, server := BuiltinToolKind(typ)
		if !server {
			continue
		}
		if name == t["name"] || name == "tool_search" && strings.HasPrefix(family, "tool_search_tool_") {
			return true
		}
		if family == "web_search" && name == "web_fetch" {
			return true // The hosted search tool can open pages in the same turn.
		}
		if overriddenServerName(family, name) {
			return true
		}
		// Code execution and dynamic web filtering can emit these child tools.
		if family == "code_execution" || ((family == "web_search" || family == "web_fetch") && typ >= family+"_20260209") {
			if name == "code_execution" || name == "bash_code_execution" || name == "text_editor_code_execution" {
				return true
			}
		}
	}
	return false
}

func ServerResultType(typ string) bool {
	return strings.HasSuffix(typ, "_tool_result") && typ != "tool_result"
}

// Claude.ai may include its own sandbox tools even when a completion supplies
// client schemas. These run upstream and must never be handed to a local tool
// executor. Exact registered client names take precedence when the upstream
// omits tool_origin, as older web streams do.
func webInternalTool(name string) bool {
	switch name {
	case "bash_tool", "view", "create_file", "str_replace", "present_files",
		"Artifact", "artifacts", "repl", "web_search", "web_fetch", "tool_search":
		return true
	}
	return false
}

// Claude Code's terminal tools can end the client loop without a receipt.
// Recognize their specific contracts; ordinary tools with the same name must
// retain the usual wait instead of losing their stream after 45 seconds.
func IsClaudeCodeInstructions(text string) bool {
	const cli = "You are Claude Code, Anthropic's official CLI for Claude"
	return strings.Contains(text, cli+".") ||
		strings.Contains(text, cli+", running within the Claude Agent SDK.") ||
		strings.Contains(text, "You are a Claude agent, built on Anthropic's Claude Agent SDK.")
}

var nativeBudgetMetadata = regexp.MustCompile(`^<total_tokens>[0-9]+ tokens left</total_tokens>$`)

// Claude Code's counters are request metadata, including when they follow a
// tool result. Leave all other instruction lines intact.
func NativeSystemInstructions(text string, claudeCode bool) string {
	if !strings.Contains(text, "x-anthropic-billing-header:") && (!claudeCode || !strings.Contains(text, "<total_tokens>")) {
		return strings.TrimSpace(text)
	}
	lines := strings.Split(text, "\n")
	kept := lines[:0]
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "x-anthropic-billing-header:") || (claudeCode && nativeBudgetMetadata.MatchString(trimmed)) {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func nativeTerminalClientTool(name string, tools []map[string]any, system string) bool {
	if name != "SubagentHandback" && name != "StructuredOutput" {
		return false
	}
	for _, tool := range tools {
		if tool["name"] != name {
			continue
		}
		schema, _ := tool["input_schema"].(map[string]any)
		if name == "StructuredOutput" {
			return IsClaudeCodeInstructions(system) && schema["type"] == "object" && tool["description"] ==
				"Use this tool to return your final response in the requested structured format. You MUST call this tool exactly once at the end of your response to provide the structured output."
		}
		properties, _ := schema["properties"].(map[string]any)
		message, _ := properties["message"].(map[string]any)
		return schema["type"] == "object" && schema["additionalProperties"] == false &&
			len(properties) == 1 && message["type"] == "string" && sameJSON(schema["required"], []string{"message"})
	}
	return false
}

// Web-only tool blocks are kept in diagnostic logs, not in the public content
// arrays consumed and replayed by strict API clients.
func PublicNativeBlocks(blocks []NativeBlock) []NativeBlock {
	out := make([]NativeBlock, 0, len(blocks))
	for _, b := range blocks {
		if !b.WebInternal {
			if b.Extra != nil {
				fields := make(map[string]json.RawMessage, len(b.Extra))
				for key, value := range b.Extra {
					if key != "web_tool_updates" {
						fields[key] = value
					}
				}
				b.Extra = fields
			}
			out = append(out, b)
		}
	}
	return out
}

package service

import "strings"

// BuiltinToolKind recognises versioned native tool descriptors. Versions are
// passed through; recognition does not assert that a given web account supports
// the version. Unsupported upstream capabilities remain explicit errors.
func BuiltinToolKind(typ string) (name string, server bool) {
	if typ == "web_search_v0" {
		return "web_search", true
	}
	for _, family := range []string{"web_search", "web_fetch", "code_execution", "bash", "text_editor", "computer"} {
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
			return family, family == "web_search" || family == "web_fetch" || family == "code_execution"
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
		if name == t["name"] {
			return true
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
// executor. Exact registered client names take precedence over this list.
func webInternalTool(name string) bool {
	switch name {
	case "bash_tool", "view", "create_file", "str_replace", "present_files",
		"artifacts", "repl", "web_search", "web_fetch":
		return true
	}
	return false
}

// Web-only tool blocks are kept in diagnostic logs, not in the public content
// arrays consumed and replayed by strict API clients.
func PublicNativeBlocks(blocks []NativeBlock) []NativeBlock {
	out := make([]NativeBlock, 0, len(blocks))
	for _, b := range blocks {
		if !b.WebInternal {
			out = append(out, b)
		}
	}
	return out
}

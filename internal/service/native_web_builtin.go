package service

import (
	"encoding/json"
	"fmt"
	"strings"
)

// The site accepts ordinary client schemas but rejects the public API's
// versioned client descriptors. Only the wire representation changes. The
// original name, caller restrictions, call ID and result receiver stay fixed.
func webClientBuiltin(family, typ string, tool map[string]any) map[string]any {
	var props map[string]any
	var required []string
	var description string
	str := map[string]any{"type": "string"}
	integer := map[string]any{"type": "integer"}
	position := map[string]any{"type": "array", "items": integer, "minItems": 2, "maxItems": 2}
	switch family {
	case "bash":
		if typ != "bash_20241022" && typ != "bash_20250124" {
			return tool
		}
		description = "Client Bash shell. Send a command, or restart the shell."
		props = map[string]any{"command": str, "restart": map[string]any{"type": "boolean"}}
	case "text_editor":
		switch typ {
		case "text_editor_20241022", "text_editor_20250124", "text_editor_20250429", "text_editor_20250728":
		default:
			return tool
		}
		description = "View or edit a file on the client. Use absolute paths and 1-based line numbers."
		commands := []string{"view", "create", "str_replace", "insert"}
		if typ == "text_editor_20241022" || typ == "text_editor_20250124" {
			commands = append(commands, "undo_edit")
		}
		props = map[string]any{
			"command": map[string]any{"type": "string", "enum": commands},
			"path":    str, "view_range": position, "file_text": str, "old_str": str, "new_str": str, "insert_line": integer,
		}
		required = []string{"command", "path"}
	case "computer":
		switch typ {
		case "computer_20241022", "computer_20250124", "computer_20251124":
		default:
			return tool
		}
		description = fmt.Sprintf("Operate the client display (%v x %v pixels). Coordinates are [x,y] from the top left.", tool["display_width_px"], tool["display_height_px"])
		if display := tool["display_number"]; display != nil {
			description += fmt.Sprintf(" Display %v.", display)
		}
		actions := []string{"key", "type", "mouse_move", "left_click", "left_click_drag", "right_click", "middle_click", "double_click", "screenshot", "cursor_position"}
		props = map[string]any{"coordinate": position, "text": str}
		if typ != "computer_20241022" {
			actions = append(actions, "left_mouse_down", "left_mouse_up", "triple_click", "hold_key", "scroll", "wait")
			props["start_coordinate"] = position
			props["duration"] = map[string]any{"type": "number"}
			props["scroll_direction"] = map[string]any{"type": "string", "enum": []string{"up", "down", "left", "right"}}
			props["scroll_amount"] = integer
		}
		if typ == "computer_20251124" && tool["enable_zoom"] == true {
			actions = append(actions, "zoom")
			props["region"] = map[string]any{"type": "array", "items": integer, "minItems": 4, "maxItems": 4}
		}
		props["action"] = map[string]any{"type": "string", "enum": actions}
		required = []string{"action"}
	default:
		return tool
	}
	schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	} else {
		schema["anyOf"] = []map[string]any{{"required": []string{"command"}}, {"required": []string{"restart"}, "properties": map[string]any{"restart": map[string]any{"const": true}}}}
	}
	wire := map[string]any{"name": tool["name"], "description": description, "input_schema": schema}
	for k, v := range tool {
		switch k {
		case "type", "name", "cache_control", "display_width_px", "display_height_px", "display_number", "enable_zoom":
		case "defer_loading", "allowed_callers", "eager_input_streaming":
			wire[k] = v
		default:
			return tool // An unknown restriction cannot be silently erased.
		}
	}
	return wire
}

func directSandbox(tool map[string]any) bool {
	switch tool["type"] {
	case "code_execution_20250825", "code_execution_20260120", "code_execution_20260521":
	default:
		return false
	}
	for k := range tool {
		if k != "type" && k != "name" && k != "cache_control" && k != "allowed_callers" {
			return false
		}
	}
	return tool["allowed_callers"] == nil || directCallers(tool)
}

func webSandboxName(name string) string {
	switch name {
	case "bash_tool":
		return "bash_code_execution"
	case "view", "str_replace", "create_file":
		return "text_editor_code_execution"
	}
	return ""
}

// A web sandbox call can carry additional display fields. Keep the original
// ID and arguments and add the operation required by API editor consumers.
func normalizeSandboxCall(b *NativeBlock) {
	if b.Name != "text_editor_code_execution" {
		return
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(b.Input, &args) != nil || args == nil {
		return
	}
	op := b.InternalName
	if op == "create_file" {
		op = "create"
	}
	args["command"], _ = json.Marshal(op)
	b.Input, _ = json.Marshal(args)
}

func normalizeSandboxResult(b *NativeBlock) {
	name := webSandboxName(b.InternalName)
	if name == "" {
		return
	}
	var parts []struct{ Text string }
	if json.Unmarshal(b.Extra["content"], &parts) != nil {
		var text string
		if json.Unmarshal(b.Extra["content"], &text) == nil && text != "" {
			parts = []struct{ Text string }{{text}}
		}
	}
	var obj map[string]any
	if len(parts) == 1 && name == "bash_code_execution" {
		_ = json.Unmarshal([]byte(parts[0].Text), &obj)
	}
	result := map[string]any{}
	if raw := b.Extra["content"]; len(raw) > 0 {
		result["native_content"] = raw
	}
	switch {
	case b.Field("is_error") == true:
		result["type"], result["error_code"] = name+"_tool_result_error", "unavailable"
	case name == "bash_code_execution":
		code, ok := obj["returncode"].(float64)
		stdout, hasOut := obj["stdout"].(string)
		stderr, hasErr := obj["stderr"].(string)
		if !ok || !hasOut || !hasErr || float64(int(code)) != code {
			result["type"], result["error_code"] = name+"_tool_result_error", "unavailable"
		} else {
			result = map[string]any{"type": "bash_code_execution_result", "return_code": int(code), "stdout": stdout, "stderr": stderr, "content": []any{}}
		}
	default:
		op := strings.TrimSuffix(b.InternalName, "_file")
		result["type"] = "text_editor_code_execution_" + op + "_result"
		if op == "view" && len(parts) == 1 {
			result["content"] = parts[0].Text
		}
	}
	b.Type = name + "_tool_result"
	b.Name = ""
	b.Set("content", result)
}

package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"claude2api/internal/service"
)

func normalizeBuiltinTool(tool map[string]any) (map[string]any, error) {
	typ, _ := tool["type"].(string)
	if family, _ := service.BuiltinToolKind(typ); family != "" {
		name, _ := tool["name"].(string)
		expected := family
		if strings.HasPrefix(family, "tool_search_tool_") {
			expected = "tool_search"
			if tool["defer_loading"] == true {
				return nil, fmt.Errorf("tool_search itself cannot use defer_loading")
			}
		}
		if family == "text_editor" {
			expected = "str_replace_based_edit_tool"
			if typ == "text_editor_20241022" || typ == "text_editor_20250124" {
				expected = "str_replace_editor"
			}
		}
		if family == "computer" {
			for _, key := range []string{"display_width_px", "display_height_px"} {
				n, ok := tool[key].(float64)
				if !ok || n <= 0 {
					return nil, fmt.Errorf("computer tool requires positive %s", key)
				}
			}
		}
		if name != expected {
			return nil, fmt.Errorf("%s requires name=%s", typ, expected)
		}
		return tool, nil
	}
	switch typ {
	case "web_search", "web_search_preview", "web_search_preview_2025_03_11", "web_search_2025_08_26":
		// Translate the portable subset; never silently discard network/domain controls.
		for key := range tool {
			if key != "type" && key != "name" && key != "user_location" && key != "filters" {
				return nil, fmt.Errorf("web search option %q is not portable to Claude web", key)
			}
		}
		out := map[string]any{"type": "web_search_20250305", "name": "web_search"}
		if loc, ok := tool["user_location"]; ok {
			out["user_location"] = loc
		}
		if filters, ok := tool["filters"].(map[string]any); ok {
			for key, value := range filters {
				if key != "allowed_domains" {
					return nil, fmt.Errorf("unsupported web search filter %q", key)
				}
				out[key] = value
			}
		}
		return out, nil
	case "code_interpreter":
		for key := range tool {
			if key != "type" && key != "container" {
				return nil, fmt.Errorf("code interpreter option %q is not portable", key)
			}
		}
		if container, ok := tool["container"]; ok {
			if obj, ok := container.(map[string]any); !ok || obj["type"] != "auto" || len(obj) != 1 {
				return nil, fmt.Errorf("code_interpreter supports a fresh automatic Claude container only; OpenAI container/file IDs are not portable")
			}
		}
		return map[string]any{"type": "code_execution_20250825", "name": "code_execution"}, nil
	case "file_search":
		return nil, fmt.Errorf("file_search needs a retrieval backend; OpenAI vector_store_ids cannot be used by Claude.ai; connect a retrieval MCP tool instead")
	}
	return tool, nil
}

func prepareNativeTools(ctx context.Context, body map[string]json.RawMessage, endpoint string) ([]map[string]any, map[string]service.ManagedNativeTool, map[string]bool, error) {
	var definitions []map[string]any
	if raw := body["tools"]; len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &definitions); err != nil {
			return nil, nil, nil, fmt.Errorf("tools must be an array")
		}
	}
	var normal []map[string]any
	freeform := map[string]bool{}
	for _, tool := range definitions {
		if tool["type"] == "mcp" || tool["type"] == "mcp_toolset" {
			continue
		}
		fn := tool
		if nested, ok := tool["custom"].(map[string]any); ok && nested["name"] != nil {
			fn = nested
		}
		if tool["type"] == "custom" && fn["input_schema"] == nil && fn["parameters"] == nil && fn["custom"] == nil {
			if endpoint == "messages" {
				return nil, nil, nil, fmt.Errorf("free-text custom tools use the OpenAI Chat or Responses API")
			}
			name, _ := fn["name"].(string)
			freeform[name] = true
		}
		normal = append(normal, tool)
	}
	raw, _ := json.Marshal(normal)
	tools, err := nativeTools(raw)
	if err != nil {
		return nil, nil, nil, err
	}
	managedTools, managed, err := prepareMCPTools(ctx, body["mcp_servers"], definitions)
	if err != nil {
		return nil, nil, nil, err
	}
	names := map[string]bool{}
	for _, tool := range append(tools, managedTools...) {
		name, _ := tool["name"].(string)
		if strings.TrimSpace(name) == "" || names[name] {
			return nil, nil, nil, fmt.Errorf("duplicate or empty tool name %q", name)
		}
		names[name] = true
	}
	return append(tools, managedTools...), managed, freeform, nil
}

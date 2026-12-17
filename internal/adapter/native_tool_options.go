package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"claude2api/internal/service"
)

func normalizeBuiltinTool(tool map[string]any) (map[string]any, error) {
	typ, _ := tool["type"].(string)
	if family, _ := service.BuiltinToolKind(typ); family != "" {
		name, _ := tool["name"].(string)
		expected := family
		if strings.HasPrefix(family, "tool_search_tool_") {
			if tool["defer_loading"] == true {
				return nil, fmt.Errorf("%s cannot use defer_loading", family)
			}
			if name == "tool_search" {
				// Accept the alias from older gateway configurations. The
				// versioned descriptors distinguish the two public names.
				tool = maps.Clone(tool)
				tool["name"], name = family, family
			}
		}
		if family == "text_editor" {
			expected = "str_replace_based_edit_tool"
			if typ == "text_editor_20241022" || typ == "text_editor_20250124" {
				expected = "str_replace_editor"
			}
		}
		if family == "computer" {
			for _, key := range []string{"display_width_px", "display_height_px", "display_number"} {
				if key == "display_number" && tool[key] == nil {
					continue
				}
				value, ok := tool[key].(json.Number)
				n, err := value.Int64()
				if !ok || err != nil || n < 0 || n == 0 && key != "display_number" {
					return nil, fmt.Errorf("invalid computer tool %s", key)
				}
			}
			if zoom, exists := tool["enable_zoom"]; exists && (typ != "computer_20251124" || zoom != true && zoom != false) {
				return nil, fmt.Errorf("enable_zoom must be a boolean on computer_20251124")
			}
		}
		if name != expected {
			return nil, fmt.Errorf("%s requires name=%s", typ, expected)
		}
		if family == "advisor" {
			model, _ := tool["model"].(string)
			if strings.TrimSpace(model) == "" {
				return nil, fmt.Errorf("%s requires an explicit advisor model", typ)
			}
		}
		if family == "web_search" && !validWebSearchMode(tool["mode"]) {
			return nil, fmt.Errorf("web search mode must be standard or extended")
		}
		return tool, nil
	}
	switch typ {
	case "web_search", "web_search_preview", "web_search_preview_2025_03_11", "web_search_2025_08_26":
		// Translate the portable subset; never silently discard network/domain controls.
		out := map[string]any{"type": "web_search_20250305", "name": "web_search"}
		for key, value := range tool {
			switch key {
			case "type", "name":
			case "external_web_access":
				if value != nil && value != true {
					return nil, fmt.Errorf("Claude web search requires external_web_access=true; in Codex select web_search=\"live\" or disable the tool")
				}
			case "mode":
				if !validWebSearchMode(value) {
					return nil, fmt.Errorf("web search mode must be standard or extended")
				}
				out[key] = value
			case "search_context_size":
				if value != nil && value != "medium" {
					return nil, fmt.Errorf("web search context size %v has no portable Claude web equivalent", value)
				}
			case "search_content_types":
				if value == nil {
					continue
				}
				types, ok := value.([]any)
				if !ok || len(types) != 1 || types[0] != "text" {
					return nil, fmt.Errorf("Claude web search supports the OpenAI text search content type")
				}
			case "user_location":
				if value != nil {
					out[key] = value
				}
			case "filters":
				if value == nil {
					continue
				}
				filters, ok := value.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("web search filters must be an object")
				}
				for filter, setting := range filters {
					if filter != "allowed_domains" && filter != "blocked_domains" {
						return nil, fmt.Errorf("unsupported web search filter %q", filter)
					}
					if setting == nil {
						continue
					}
					domains, ok := setting.([]any)
					if !ok {
						return nil, fmt.Errorf("web search %s must be an array", filter)
					}
					for _, domain := range domains {
						if s, ok := domain.(string); !ok || strings.TrimSpace(s) == "" {
							return nil, fmt.Errorf("web search %s must contain nonempty domain names", filter)
						}
					}
					if len(domains) != 0 {
						out[filter] = domains
					}
				}
			default:
				return nil, fmt.Errorf("web search option %q is not portable to Claude web", key)
			}
		}
		if out["allowed_domains"] != nil && out["blocked_domains"] != nil {
			return nil, fmt.Errorf("Claude web search accepts either allowed_domains or blocked_domains per tool")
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

func validWebSearchMode(value any) bool {
	return value == nil || value == "standard" || value == "extended"
}

func equivalentCodeExecution(a, b map[string]any) bool {
	typ, _ := a["type"].(string)
	family, _ := service.BuiltinToolKind(typ)
	if family != "code_execution" || len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if other, exists := b[key]; key != "type" && (!exists || !service.EqualToolJSON(value, other)) {
			return false
		}
	}
	return true
}

func prepareNativeTools(ctx context.Context, body map[string]json.RawMessage, endpoint string) ([]map[string]any, map[string]service.ManagedNativeTool, service.NativeTextFormats, error) {
	var definitions []map[string]any
	if raw := body["tools"]; len(raw) > 0 && string(raw) != "null" {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&definitions); err != nil {
			return nil, nil, nil, fmt.Errorf("tools must be an array")
		}
	}
	if raw := body["mcp_servers"]; len(definitions) == 0 && (len(raw) == 0 || string(raw) == "null") {
		return nil, nil, nil, nil
	}
	tools, freeform, err := nativeTools(definitions)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(freeform) != 0 && endpoint == "messages" {
		return nil, nil, nil, fmt.Errorf("free-text custom tools use the OpenAI Chat or Responses API")
	}
	managedTools, managed, err := prepareMCPTools(ctx, body["mcp_servers"], definitions)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(managedTools) == 0 {
		return tools, nil, freeform, nil
	}
	tools = append(tools, managedTools...)
	names := make(map[string]bool, len(tools))
	for _, tool := range tools {
		name, _ := tool["name"].(string)
		if strings.TrimSpace(name) == "" || names[name] {
			return nil, nil, nil, fmt.Errorf("duplicate or empty tool name %q", name)
		}
		names[name] = true
	}
	return tools, managed, freeform, nil
}

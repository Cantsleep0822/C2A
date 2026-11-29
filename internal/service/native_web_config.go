package service

import (
	"encoding/json"
	"fmt"
	"os"
)

// WebToolOverride is deployment-owned, not request-owned. It lets an operator
// supply a captured web descriptor when upstream changes its private protocol.
// No unverified v0 descriptor is invented for fetch or sandbox execution.
type WebToolOverride struct {
	Type        string         `json:"type"`
	Settings    map[string]any `json:"settings"`
	ServerNames []string       `json:"server_names"`
}

func overriddenServerName(family, name string) bool {
	var overrides map[string]WebToolOverride
	if json.Unmarshal([]byte(os.Getenv("CLAUDE_WEB_TOOL_OVERRIDES")), &overrides) != nil {
		return false
	}
	for _, candidate := range overrides[family].ServerNames {
		if candidate == name {
			return true
		}
	}
	return false
}

func webNativeTools(tools []map[string]any) ([]map[string]any, map[string]any, error) {
	overrides := map[string]WebToolOverride{}
	if value := os.Getenv("CLAUDE_WEB_TOOL_OVERRIDES"); value != "" {
		if json.Unmarshal([]byte(value), &overrides) != nil {
			return nil, nil, fmt.Errorf("invalid CLAUDE_WEB_TOOL_OVERRIDES JSON")
		}
		for family, override := range overrides {
			switch family {
			case "web_search", "web_fetch", "code_execution", "tool_search_tool_regex", "tool_search_tool_bm25", "advisor":
			default:
				return nil, nil, fmt.Errorf("unknown web tool override family")
			}
			if override.Type == "" {
				return nil, nil, fmt.Errorf("web tool override requires type")
			}
		}
	}
	out := make([]map[string]any, 0, len(tools))
	settings := map[string]any{}
	for _, tool := range tools {
		copy := map[string]any{}
		for key, value := range tool {
			copy[key] = value
		}
		typ, _ := tool["type"].(string)
		family, server := BuiltinToolKind(typ)
		if server && family == "web_search" {
			settings["enabled_web_search"] = true
		}
		if override, ok := overrides[family]; ok && server {
			copy["type"] = override.Type
			for key, value := range override.Settings {
				settings[key] = value
			}
		} else if directWebSearch(typ, tool) {
			copy["type"] = "web_search_v0"
			delete(copy, "allowed_callers") // Direct is the v0 invocation path.
		}
		out = append(out, copy)
	}
	return out, settings, nil
}

func directWebSearch(typ string, tool map[string]any) bool {
	if tool["response_inclusion"] != nil {
		return false
	}
	callers := tool["allowed_callers"]
	switch typ {
	case "web_search_20250305":
		return callers == nil || sameJSON(callers, []string{"direct"})
	case "web_search_20260209", "web_search_20260318":
		// Newer versions default to programmatic calls with dynamic filtering.
		return sameJSON(callers, []string{"direct"})
	default:
		return false
	}
}

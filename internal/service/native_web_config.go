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
			if family != "web_search" && family != "web_fetch" && family != "code_execution" {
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
			copy["type"] = "web_search_v0"
			settings["enabled_web_search"] = true
		}
		if override, ok := overrides[family]; ok && server {
			copy["type"] = override.Type
			for key, value := range override.Settings {
				settings[key] = value
			}
		}
		out = append(out, copy)
	}
	return out, settings, nil
}

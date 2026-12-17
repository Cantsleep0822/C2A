package service

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
)

// WebToolOverride is deployment-owned, not request-owned. It lets an operator
// supply a captured web descriptor when upstream changes its private protocol.
type WebToolOverride struct {
	Type        string         `json:"type"`
	Settings    map[string]any `json:"settings"`
	ServerNames []string       `json:"server_names"`
}

func overriddenServerName(family, name string) bool {
	raw := os.Getenv("CLAUDE_WEB_TOOL_OVERRIDES")
	if raw == "" {
		return false
	}
	var overrides map[string]WebToolOverride
	if json.Unmarshal([]byte(raw), &overrides) != nil {
		return false
	}
	for _, candidate := range overrides[family].ServerNames {
		if candidate == name {
			return true
		}
	}
	return false
}

type webToolPlan struct {
	tools, fallbackTools []map[string]any
	settings             map[string]any
	searchMode           string
	search               *webSearchPolicy
	fallbackOmissions    []string
}

func webNativeTools(tools []map[string]any) (webToolPlan, error) {
	overrides := map[string]WebToolOverride{}
	if value := os.Getenv("CLAUDE_WEB_TOOL_OVERRIDES"); value != "" {
		if json.Unmarshal([]byte(value), &overrides) != nil {
			return webToolPlan{}, fmt.Errorf("invalid CLAUDE_WEB_TOOL_OVERRIDES JSON")
		}
		for family, override := range overrides {
			switch family {
			case "web_search", "web_fetch", "code_execution", "tool_search_tool_regex", "tool_search_tool_bm25", "advisor":
			default:
				return webToolPlan{}, fmt.Errorf("unknown web tool override family")
			}
			if override.Type == "" {
				return webToolPlan{}, fmt.Errorf("web tool override requires type")
			}
		}
	}
	plan := webToolPlan{tools: make([]map[string]any, 0, len(tools)), settings: map[string]any{}}
	hasSearch, hasFetch, sharedFetch, clientSearch, directBrowsing := false, false, false, false, false
	canDropOptional := true
	for _, tool := range tools {
		wire := tool
		typ, _ := tool["type"].(string)
		family, server := BuiltinToolKind(typ)
		override, overridden := overrides[family]
		if server && (family == "web_search" || overridden) {
			wire = maps.Clone(tool)
		}
		if tool["defer_loading"] == true || (tool["allowed_callers"] != nil && !directCallers(tool)) {
			canDropOptional = false
		}
		if server && family == "web_search" {
			hasSearch = true
			plan.settings["enabled_web_search"] = true
			plan.searchMode, _ = tool["mode"].(string)
			delete(wire, "mode") // This is a gateway preference, rather than a web tool descriptor field.
		} else if server && family == "web_fetch" {
			hasFetch = true
		} else if !server && tool["name"] == "web_search" {
			clientSearch = true
		}
		if overridden && server {
			wire["type"] = override.Type
			maps.Copy(plan.settings, override.Settings)
		} else if directWebFetch(typ, tool) {
			sharedFetch = true
			continue // Claude.ai makes its own web_fetch available with browsing.
		}
		if family == "web_search" && (!overridden || override.Type == "web_search_v0") && directWebSearch(typ, tool) {
			// The hosted descriptor rejects API search limits even when only
			// one is present. Keep the original contract for receipt matching.
			policy, err := newWebSearchPolicy(tool)
			if err != nil {
				return webToolPlan{}, err
			}
			plan.search = policy
			wire["type"] = "web_search_v0"
			for _, key := range [...]string{"allowed_callers", "cache_control", "max_uses", "allowed_domains", "blocked_domains"} {
				delete(wire, key)
			}
		}
		directBrowsing = directBrowsing || wire["type"] == "web_search_v0"
		if server && !overridden && optionalWebServerTool(family) {
			if plan.fallbackTools == nil {
				plan.fallbackTools = make([]map[string]any, len(plan.tools), len(tools))
				copy(plan.fallbackTools, plan.tools)
			}
			plan.fallbackOmissions = append(plan.fallbackOmissions, typ)
		} else if plan.fallbackTools != nil {
			plan.fallbackTools = append(plan.fallbackTools, wire)
		}
		plan.tools = append(plan.tools, wire)
	}
	if plan.search != nil {
		plan.search.separateFetch = hasFetch
	}
	if sharedFetch && !hasSearch {
		if clientSearch {
			return webToolPlan{}, nativeError(400, "native_web_tool_conflict", "Claude.ai web fetch shares the web_search descriptor; rename the custom web_search function")
		}
		web := map[string]any{"type": "web_search_v0", "name": "web_search"}
		plan.tools = append(plan.tools, web)
		if plan.fallbackTools != nil {
			plan.fallbackTools = append(plan.fallbackTools, web)
		}
		plan.settings["enabled_web_search"] = true
		directBrowsing = true
	}
	if !directBrowsing || !canDropOptional {
		plan.fallbackTools, plan.fallbackOmissions = nil, nil
	}
	return plan, nil
}

func optionalWebServerTool(family string) bool {
	switch family {
	case "code_execution", "tool_search_tool_regex", "tool_search_tool_bm25", "advisor":
		return true
	default:
		return false
	}
}

func directWebSearch(typ string, tool map[string]any) bool {
	if tool["response_inclusion"] != nil {
		return false
	}
	switch typ {
	case "web_search_v0", "web_search_20250305":
		return tool["allowed_callers"] == nil || directCallers(tool)
	case "web_search_20260209", "web_search_20260318":
		// Newer versions default to programmatic calls with dynamic filtering.
		return directCallers(tool)
	default:
		return false
	}
}

func directCallers(tool map[string]any) bool {
	switch callers := tool["allowed_callers"].(type) {
	case []any:
		return len(callers) == 1 && callers[0] == "direct"
	case []string:
		return len(callers) == 1 && callers[0] == "direct"
	default:
		return false
	}
}

func directWebFetch(typ string, tool map[string]any) bool {
	switch typ {
	case "web_fetch_20250910", "web_fetch_20260209", "web_fetch_20260309", "web_fetch_20260318":
	default:
		return false
	}
	// The shared browser tool cannot carry per-fetch restrictions. Preserve
	// explicit options and programmatic versions on the original wire path.
	for key := range tool {
		if key != "type" && key != "name" && key != "allowed_callers" {
			return false
		}
	}
	return (typ == "web_fetch_20250910" && tool["allowed_callers"] == nil) || directCallers(tool)
}

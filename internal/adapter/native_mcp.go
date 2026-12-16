package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"claude2api/internal/service"
)

func prepareMCPTools(ctx context.Context, raw json.RawMessage, definitions []map[string]any) ([]map[string]any, map[string]service.ManagedNativeTool, error) {
	configs := []service.MCPConfig{}
	var servers []struct {
		Name, Type, URL string
		Token           string `json:"authorization_token"`
		Tools           struct {
			Enabled *bool    `json:"enabled"`
			Allowed []string `json:"allowed_tools"`
		} `json:"tool_configuration"`
	}
	if len(raw) > 0 && string(raw) != "null" {
		if json.Unmarshal(raw, &servers) != nil {
			return nil, nil, fmt.Errorf("invalid mcp_servers")
		}
	}
	for _, server := range servers {
		if server.Type != "url" {
			return nil, nil, fmt.Errorf("MCP server type must be url")
		}
		if server.Tools.Enabled != nil && !*server.Tools.Enabled {
			continue
		}
		cfg := service.MCPConfig{Name: server.Name, URL: server.URL, Token: server.Token, Allowed: server.Tools.Allowed, Restricted: server.Tools.Allowed != nil, Disabled: map[string]bool{}}
		for _, tool := range definitions {
			if tool["type"] == "mcp_toolset" && tool["mcp_server_name"] == server.Name {
				if defaults, ok := tool["default_config"].(map[string]any); ok {
					if defaults["defer_loading"] == true {
						return nil, nil, fmt.Errorf("MCP deferred loading is not supported")
					}
					if defaults["enabled"] == false {
						cfg.Restricted = true
						cfg.Allowed = []string{}
					}
				}
				if overrides, ok := tool["configs"].(map[string]any); ok {
					for name, value := range overrides {
						if settings, ok := value.(map[string]any); ok {
							if settings["defer_loading"] == true {
								return nil, nil, fmt.Errorf("MCP deferred loading is not supported")
							}
							if settings["enabled"] == false {
								cfg.Disabled[name] = true
							} else if settings["enabled"] == true {
								cfg.Allowed = append(cfg.Allowed, name)
							}
						}
					}
				}
			}
		}
		configs = append(configs, cfg)
	}
	for _, tool := range definitions {
		if tool["type"] == "mcp_toolset" {
			found := false
			for _, server := range servers {
				if tool["mcp_server_name"] == server.Name {
					found = true
				}
			}
			if !found {
				return nil, nil, fmt.Errorf("mcp_toolset references an unknown server")
			}
			continue
		}
		if tool["type"] != "mcp" {
			continue
		}
		if tool["require_approval"] != "never" {
			return nil, nil, fmt.Errorf("remote MCP currently requires explicit require_approval=never; interactive approval requests are not implemented")
		}
		cfg := service.MCPConfig{Name: strValue(tool["server_label"]), URL: strValue(tool["server_url"]), Token: strValue(tool["authorization"]), Headers: map[string]string{}}
		if headers, ok := tool["headers"].(map[string]any); ok {
			for k, v := range headers {
				value, ok := v.(string)
				if !ok {
					return nil, nil, fmt.Errorf("MCP headers must be strings")
				}
				cfg.Headers[k] = value
			}
		}
		if allowed, ok := tool["allowed_tools"]; ok {
			var names []any
			switch value := allowed.(type) {
			case []any:
				names = value
			case map[string]any:
				for key := range value {
					if key != "tool_names" {
						return nil, nil, fmt.Errorf("unsupported MCP tool filter %q", key)
					}
				}
				names, _ = value["tool_names"].([]any)
			default:
				return nil, nil, fmt.Errorf("invalid MCP allowed_tools")
			}
			cfg.Restricted = true
			for _, name := range names {
				v, ok := name.(string)
				if !ok {
					return nil, nil, fmt.Errorf("MCP allowed tool names must be strings")
				}
				cfg.Allowed = append(cfg.Allowed, v)
			}
		}
		configs = append(configs, cfg)
	}
	if len(configs) > 8 {
		return nil, nil, fmt.Errorf("at most 8 remote MCP servers are supported")
	}
	if len(configs) == 0 {
		return nil, nil, nil
	}
	tools := []map[string]any{}
	managed := map[string]service.ManagedNativeTool{}
	names := map[string]bool{}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for _, cfg := range configs {
		sort.Strings(cfg.Allowed)
		if cfg.Name == "" || names[cfg.Name] {
			return nil, nil, fmt.Errorf("MCP server names must be unique and nonempty")
		}
		names[cfg.Name] = true
	}
	type discovery struct {
		list     []map[string]any
		handlers map[string]service.ManagedNativeTool
	}
	results := make([]discovery, len(configs))
	err := prepareConcurrently(ctx, len(configs), func(ctx context.Context, i int) error {
		cfg := configs[i]
		if cfg.Restricted && len(cfg.Allowed) == 0 {
			return nil
		}
		list, handlers, err := service.DiscoverMCP(ctx, cfg)
		if err != nil {
			return fmt.Errorf("MCP discovery for %q failed: %w", cfg.Name, err)
		}
		results[i] = discovery{list, handlers}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	for _, result := range results {
		tools = append(tools, result.list...)
		for name, handler := range result.handlers {
			managed[name] = handler
		}
	}
	return tools, managed, nil
}

package service

import (
	"encoding/json"
	"fmt"
	"strings"

	"claude2api/internal/config"
)

// ThinkingOptions travels with each turn. Effort is never encoded in a model
// name, converted to a prompt, or silently reduced to a different level.
type ThinkingOptions struct {
	Type        string
	Effort      string
	EffortField string
	Explicit    bool // A fixed effort or mode requests the extended preference. Auto leaves it alone.
}

// Keep "auto" in request diagnostics and out of both web request formats.
func (o ThinkingOptions) UpstreamEffort() string {
	if o.Effort == "auto" {
		return ""
	}
	return o.Effort
}

func CanonicalModel(model string) string {
	return strings.TrimSuffix(strings.TrimSpace(model), "-thinking")
}

func ParseThinking(raw json.RawMessage, model string) (ThinkingOptions, error) {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		return ThinkingOptions{}, fmt.Errorf("invalid request body")
	}
	return ParseThinkingOptions(body, model)
}

func ParseThinkingOptions(body map[string]json.RawMessage, model string) (ThinkingOptions, error) {
	out := ThinkingOptions{Type: "adaptive"}
	// The adapter may already have canonicalized the model used for routing.
	var requestedModel string
	_ = json.Unmarshal(body["model"], &requestedModel)
	out.Explicit = strings.HasSuffix(strings.TrimSpace(model), "-thinking") || strings.HasSuffix(strings.TrimSpace(requestedModel), "-thinking")
	setEffort := func(field string, value json.RawMessage) error {
		if len(value) == 0 || string(value) == "null" {
			return nil
		}
		var level string
		if json.Unmarshal(value, &level) != nil {
			return fmt.Errorf("%s must be a string", field)
		}
		if !config.ValidEffort(level) {
			return fmt.Errorf("%s must be one of %s", field, strings.Join(config.EffortLevels(), ", "))
		}
		if out.Effort != "" && out.Effort != level {
			return fmt.Errorf("conflicting effort parameters")
		}
		out.Effort, out.Explicit = level, true
		if out.EffortField == "" {
			out.EffortField = field
		}
		return nil
	}
	for _, field := range []string{"output_config", "reasoning"} {
		if value := body[field]; len(value) > 0 && string(value) != "null" {
			var config map[string]json.RawMessage
			if json.Unmarshal(value, &config) != nil || config == nil {
				return out, fmt.Errorf("%s must be an object", field)
			}
			if err := setEffort(field+".effort", config["effort"]); err != nil {
				return out, err
			}
		}
	}
	for _, field := range []string{"reasoning_effort", "effort"} {
		if err := setEffort(field, body[field]); err != nil {
			return out, err
		}
	}
	if value := body["thinking"]; len(value) > 0 && string(value) != "null" {
		var config struct {
			Type   string          `json:"type"`
			Budget json.RawMessage `json:"budget_tokens"`
		}
		if json.Unmarshal(value, &config) != nil {
			return out, fmt.Errorf("thinking must be an object")
		}
		switch config.Type {
		case "adaptive":
		case "enabled":
			if strings.HasPrefix(CanonicalModel(model), "claude-sonnet-5") {
				return out, fmt.Errorf("Sonnet 5 uses adaptive thinking; set output_config.effort instead of thinking.type=%s", config.Type)
			}
		case "disabled":
			return out, fmt.Errorf("disabled thinking is not supported by native web mode; use adaptive thinking with low effort")
		case "between_tools":
			return out, fmt.Errorf("between_tools is not available in the Claude.ai web transport; use adaptive thinking with output_config.effort")
		default:
			return out, fmt.Errorf("unsupported thinking.type %q", config.Type)
		}
		if len(config.Budget) > 0 && string(config.Budget) != "null" {
			return out, fmt.Errorf("manual thinking budgets are not available in the web transport; use output_config.effort")
		}
		out.Type = config.Type
		out.Explicit = true
	}
	if out.Effort == "auto" {
		out.Explicit = false
	} else if out.Explicit && out.Effort == "" {
		out.Effort = "high"
	}
	return out, nil
}

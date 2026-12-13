package adapter

import (
	"encoding/json"
	"strings"

	"claude2api/internal/config"
	"claude2api/internal/service"
)

type modelPreference struct {
	model, effort, field string
}

// Read the model and effort as a pair, even during a concurrent settings edit.
func taskPreference(kind string) modelPreference {
	switch kind {
	case "permission_check":
		cfg := config.Get()
		return modelPreference{cfg.AutoModeModel, cfg.AutoModeEffort, "config.auto_mode_effort"}
	case "session_title":
		cfg := config.Get()
		return modelPreference{cfg.SessionTitleModel, cfg.SessionTitleEffort, "config.session_title_effort"}
	}
	return modelPreference{}
}

func (p modelPreference) applyEffort(thinking *service.ThinkingOptions) {
	if p.effort != "" {
		thinking.Effort, thinking.EffortField = p.effort, p.field
		thinking.Explicit = p.effort != "auto"
	}
}

// Legacy handlers have already normalized system instructions in buildPrompt.
// Don't override an ongoing tool conversation even if it omitted tools this turn.
func legacyModelOptions(raw json.RawMessage, model string, messages []Message, standalone bool) (string, service.ThinkingOptions, error) {
	var pref modelPreference
	if standalone {
		var instructions []string
		for _, msg := range messages {
			if msg.Role == "tool" || len(msg.ToolCalls) != 0 {
				instructions = nil
				break
			}
			if nativeInstructionRole(msg.Role) && msg.Content != "" {
				instructions = append(instructions, msg.Content)
			}
		}
		pref = taskPreference(nativeRequestKind(strings.Join(instructions, "\n\n")))
	}
	if pref.model != "" {
		model = pref.model
	}
	thinking, err := service.ParseThinking(raw, model)
	if err == nil {
		pref.applyEffort(&thinking)
	}
	return model, thinking, err
}

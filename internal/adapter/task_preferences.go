package adapter

import (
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
	case "session_title", "session_name":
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

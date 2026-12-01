package service

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"claude2api/internal/repository"
)

const quotaTimeHorizon = 35 * 24 * time.Hour

func quotaTime(value any, now time.Time) time.Time {
	var end time.Time
	switch v := value.(type) {
	case float64:
		if v > 1e12 {
			v /= 1000
		}
		if v > 0 && v < 1e11 {
			end = time.Unix(int64(v), 0)
		}
	case string:
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			return quotaTime(n, now)
		}
		end, _ = time.Parse(time.RFC3339Nano, v)
		if end.IsZero() {
			end, _ = http.ParseTime(v)
		}
	}
	if !end.After(now) || end.After(now.Add(quotaTimeHorizon)) {
		return time.Time{}
	}
	return end.UTC()
}

func retryAfterTime(value string, now time.Time) time.Time {
	if seconds, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil {
		if seconds > 0 && seconds <= quotaTimeHorizon.Seconds() {
			return now.Add(time.Duration(seconds * float64(time.Second))).UTC()
		}
		return time.Time{}
	}
	return quotaTime(value, now)
}

func quotaScope(key string) (string, bool) {
	key = strings.ToLower(key)
	for _, family := range []string{"sonnet", "opus", "haiku"} {
		if strings.HasPrefix(key, "claude-"+family+"-") {
			return family, true
		}
	}
	switch key {
	case "", "all", "global", "5h", "7d", "five_hour", "seven_day", "session", "weekly":
		return "all", true
	case "sonnet", "7d_sonnet", "seven_day_sonnet":
		return "sonnet", true
	case "opus", "7d_opus", "seven_day_opus":
		return "opus", true
	case "haiku", "7d_haiku", "seven_day_haiku":
		return "haiku", true
	}
	return "", false
}

func parseMessageLimit(data []byte, now time.Time) *repository.AccountUsage {
	var usage repository.AccountUsage
	if json.Unmarshal(data, &usage) != nil {
		return nil
	}
	if usage.Windows == nil {
		usage.Windows = map[string]repository.UsageWindow{}
	}
	// Some plans expose a single reset instead of the window map.
	if usage.Type == "exceeded_limit" && !usage.OverageInUse && len(usage.Windows) == 0 {
		for _, limit := range responseQuotaHints("", data, now) {
			if old := usage.Windows[limit.Scope]; limit.Until.Unix() > old.ResetsAt {
				usage.Windows[limit.Scope] = repository.UsageWindow{Status: "exceeded_limit", ResetsAt: limit.Until.Unix()}
			}
		}
	}
	if len(usage.Windows) == 0 && usage.Type == "" {
		return nil
	}
	return &usage
}

func quotaApplies(scope, model string) bool {
	return scope == "all" || model == "" || strings.HasPrefix(CanonicalModel(model), "claude-"+scope+"-")
}

func usageLimits(usage *repository.AccountUsage, at, now time.Time) []repository.AccountRateLimit {
	var limits []repository.AccountRateLimit
	visitUsageLimits(usage, at, now, func(limit repository.AccountRateLimit) { limits = append(limits, limit) })
	return limits
}

func visitUsageLimits(usage *repository.AccountUsage, at, now time.Time, add func(repository.AccountRateLimit)) {
	if usage == nil || usage.OverageInUse || usage.Type == "within_limit" {
		return
	}
	for key, window := range usage.Windows {
		scope, known := quotaScope(key)
		until := quotaTime(float64(window.ResetsAt), now)
		if known && window.Status == "exceeded_limit" && !until.IsZero() {
			add(repository.AccountRateLimit{Scope: scope, Until: until, ObservedAt: at, Source: "usage_window", Window: key})
		}
	}
}

// Only structured, allowlisted timing fields are retained. Error prose, HTML,
// cookies and prompts never become quota metadata or diagnostic messages.
func responseQuotaHints(retryAfter string, data []byte, now time.Time) []repository.AccountRateLimit {
	var limits []repository.AccountRateLimit
	var walk func(map[string]any, string, int)
	walk = func(obj map[string]any, scope string, depth int) {
		if depth > 4 {
			return
		}
		for _, field := range []string{"scope", "model"} {
			if v, ok := obj[field].(string); ok {
				if s, known := quotaScope(v); known {
					scope = s
				} else {
					return
				}
			}
		}
		for _, field := range []string{"resets_at", "resetsAt", "reset_at", "resetAt"} {
			if end := quotaTime(obj[field], now); !end.IsZero() {
				limits = append(limits, repository.AccountRateLimit{Scope: scope, Until: end, ObservedAt: now, Source: "official_reset"})
			}
		}
		if value, ok := obj["retry_after"]; ok {
			var text string
			switch v := value.(type) {
			case string:
				text = v
			case float64:
				text = strconv.FormatFloat(v, 'f', -1, 64)
			}
			if end := retryAfterTime(text, now); !end.IsZero() {
				limits = append(limits, repository.AccountRateLimit{Scope: scope, Until: end, ObservedAt: now, Source: "retry_after"})
			}
		}
		if windows, ok := obj["windows"].(map[string]any); ok && obj["overageInUse"] != true {
			for key, raw := range windows {
				window, ok := raw.(map[string]any)
				if s, known := quotaScope(key); ok && known && window["status"] == "exceeded_limit" {
					walk(window, s, depth+1)
				}
			}
		}
		for _, key := range []string{"error", "details", "message_limit", "limit"} {
			if child, ok := obj[key].(map[string]any); ok {
				walk(child, scope, depth+1)
			}
		}
		// Some web errors encode the quota object as a JSON message string.
		if message, ok := obj["message"].(string); ok && strings.HasPrefix(strings.TrimSpace(message), "{") {
			var child map[string]any
			if json.Unmarshal([]byte(message), &child) == nil {
				walk(child, scope, depth+1)
			}
		}
	}
	var obj map[string]any
	if len(data) <= 1<<20 && json.Unmarshal(data, &obj) == nil {
		walk(obj, "all", 0)
	}
	if end := retryAfterTime(retryAfter, now); !end.IsZero() {
		limits = append(limits, repository.AccountRateLimit{Scope: "all", Until: end, ObservedAt: now, Source: "retry_after"})
	}
	return limits
}

// The usage endpoint expresses utilization in percent; SSE windows use 0..1.
// Null/unknown windows are not evidence of recovery (notably on Free plans).
func parseAccountUsage(data []byte, now time.Time) *repository.AccountUsage {
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) != nil {
		return nil
	}
	usage := repository.AccountUsage{}
	if limit := parseMessageLimit(raw["message_limit"], now); limit != nil {
		usage = *limit
	}
	if usage.Windows == nil {
		usage.Windows = map[string]repository.UsageWindow{}
	}
	for key, dest := range map[string]string{"five_hour": "5h", "seven_day": "7d", "seven_day_sonnet": "7d_sonnet", "seven_day_opus": "7d_opus", "seven_day_haiku": "7d_haiku"} {
		var window struct {
			Utilization *float64 `json:"utilization"`
			ResetsAt    any      `json:"resets_at"`
		}
		if json.Unmarshal(raw[key], &window) != nil || window.Utilization == nil {
			continue
		}
		end := quotaTime(window.ResetsAt, now)
		if end.IsZero() {
			continue
		}
		status := "within_limit"
		if *window.Utilization >= 100 {
			status = "exceeded_limit"
		}
		usage.Windows[dest] = repository.UsageWindow{Status: status, ResetsAt: end.Unix(), Utilization: *window.Utilization / 100}
	}
	if len(usage.Windows) == 0 {
		return nil
	}
	return &usage
}

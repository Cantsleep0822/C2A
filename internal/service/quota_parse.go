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

func responseAccountUsage(data []byte, now time.Time) *repository.AccountUsage {
	if len(data) > 1<<20 {
		return nil
	}
	var find func([]byte, int) *repository.AccountUsage
	find = func(data []byte, depth int) *repository.AccountUsage {
		if depth > 8 {
			return nil
		}
		var raw map[string]json.RawMessage
		if json.Unmarshal(data, &raw) != nil {
			return nil
		}
		if usage := parseMessageLimit(data, now); usage != nil && (len(usage.Windows) > 0 || usage.Type == "exceeded_limit" || usage.Type == "within_limit") {
			return usage
		}
		for _, field := range []string{"error", "details", "message_limit"} {
			if usage := find(raw[field], depth+1); usage != nil {
				return usage
			}
		}
		var message string
		if json.Unmarshal(raw["message"], &message) == nil && strings.HasPrefix(strings.TrimSpace(message), "{") {
			return find([]byte(message), depth+1)
		}
		return nil
	}
	return find(data, 0)
}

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
	var payload struct {
		repository.AccountUsage
		Resolved *struct {
			Status string         `json:"status"`
			Limit  map[string]any `json:"limit"`
		} `json:"resolved"`
	}
	if json.Unmarshal(data, &payload) != nil {
		return nil
	}
	usage := payload.AccountUsage
	if usage.Windows == nil {
		usage.Windows = map[string]repository.UsageWindow{}
	}
	if payload.Resolved != nil {
		addResolvedUsageWindow(&usage, payload.Resolved.Limit, payload.Resolved.Status == "exceeded", now)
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
			add(repository.AccountRateLimit{Scope: scope, Until: until, ObservedAt: usageWindowTime(window, at), Source: "usage_window", Window: key})
		}
	}
}

// Only structured, allowlisted timing fields are retained. Error prose, HTML,
// cookies and prompts never become quota metadata or diagnostic messages.
func responseQuotaHints(retryAfter string, data []byte, now time.Time) []repository.AccountRateLimit {
	var limits []repository.AccountRateLimit
	scopes := map[string]bool{}
	unscoped := map[string]time.Time{"retry_after": retryAfterTime(retryAfter, now)}
	record := func(scope, source string, end time.Time) {
		if end.IsZero() {
			return
		}
		if scope != "" {
			limits = append(limits, repository.AccountRateLimit{Scope: scope, Until: end, ObservedAt: now, Source: source})
		} else if end.After(unscoped[source]) {
			unscoped[source] = end
		}
	}
	var walk func(map[string]any, string, int)
	walk = func(obj map[string]any, scope string, depth int) {
		if depth > 8 || obj["overageInUse"] == true || obj["type"] == "within_limit" {
			return
		}
		// A representative reset can belong to a single model or to a short
		// concurrency limit. Prefer the exhausted windows over that summary.
		windows, _ := obj["windows"].(map[string]any)
		windowLimit := false
		for key, raw := range windows {
			window, ok := raw.(map[string]any)
			if s, known := quotaScope(key); ok && known && window["status"] == "exceeded_limit" {
				scopes[s] = true
				before := len(limits)
				walk(window, s, depth+1)
				windowLimit = windowLimit || len(limits) > before
			}
		}
		if resolved, ok := obj["resolved"].(map[string]any); ok && !windowLimit && resolved["status"] == "exceeded" {
			if limit, ok := resolved["limit"].(map[string]any); ok {
				if name, ok := limit["scope"].(string); ok && limit["is_active"] != false {
					if s, known := quotaScope(name); known {
						scopes[s] = true
					}
				}
				usage := &repository.AccountUsage{Windows: map[string]repository.UsageWindow{}}
				addResolvedUsageWindow(usage, limit, true, now)
				hints := usageLimits(usage, now, now)
				limits = append(limits, hints...)
				windowLimit = len(hints) > 0
			}
		}
		if claim, ok := obj["representativeClaim"].(string); ok && !windowLimit {
			if s, known := quotaScope(claim); known {
				scope = s
			} else {
				return
			}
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
		if scope != "" {
			scopes[scope] = true
		}
		if !windowLimit {
			for _, field := range []string{"resets_at", "resetsAt", "reset_at", "resetAt", "reset"} {
				record(scope, "official_reset", quotaTime(obj[field], now))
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
			record(scope, "retry_after", retryAfterTime(text, now))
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
		walk(obj, "", 0)
	}
	for _, hint := range limits {
		scopes[hint.Scope] = true
	}
	// Explicit scope still applies when only the response header gives a delay.
	if len(scopes) == 0 || scopes["all"] {
		scopes = map[string]bool{"all": true}
	}
	for _, source := range []string{"retry_after", "official_reset"} {
		for scope := range scopes {
			record(scope, source, unscoped[source])
		}
	}
	return limits
}

// Current web responses also describe the active limit as resolved.limit or
// /usage limits[]. Only chat session/weekly windows have scheduling meaning.
func addResolvedUsageWindow(usage *repository.AccountUsage, limit map[string]any, exceeded bool, now time.Time) {
	if limit["is_active"] == false {
		return
	}
	kind, _ := limit["kind"].(string)
	key := map[string]string{"session": "5h", "weekly": "7d", "five_hour": "5h", "seven_day": "7d"}[kind]
	if key == "" {
		return
	}
	if model, ok := limit["scope"].(string); ok && model != "" {
		scope, known := quotaScope(model)
		if !known || scope != "all" && key != "7d" {
			return
		}
		if scope != "all" {
			key += "_" + scope
		}
	} else if limit["scope"] != nil {
		return
	}
	end := quotaTime(limit["resets_at"], now)
	percent, hasPercent := limit["percent"].(float64)
	hasPercent = hasPercent && percent >= 0
	if !hasPercent && (!exceeded || end.IsZero()) {
		return
	}
	// The explicit windows map is more precise than the summary.
	if window, present := usage.Windows[key]; !present {
		usage.Windows[key] = reportedUsageWindow(percent, hasPercent, end, exceeded)
	} else if window.Utilization == nil && hasPercent && window.ResetsAt > 0 && window.ResetsAt == end.Unix() {
		value := percent / 100
		window.Utilization = &value
		usage.Windows[key] = window
	}
}

func reportedUsageWindow(percent float64, hasPercent bool, reset time.Time, exceeded bool) repository.UsageWindow {
	window := repository.UsageWindow{Status: "within_limit"}
	if exceeded || percent >= 100 {
		window.Status = "exceeded_limit"
	}
	if !reset.IsZero() {
		window.ResetsAt = reset.Unix()
	}
	if hasPercent {
		value := percent / 100
		window.Utilization = &value
	}
	return window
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
	var limits []map[string]any
	if json.Unmarshal(raw["limits"], &limits) == nil {
		for _, limit := range limits {
			addResolvedUsageWindow(&usage, limit, false, now)
		}
	}
	for key, dest := range map[string]string{"five_hour": "5h", "seven_day": "7d", "seven_day_sonnet": "7d_sonnet", "seven_day_opus": "7d_opus", "seven_day_haiku": "7d_haiku"} {
		var window struct {
			Utilization *float64 `json:"utilization"`
			ResetsAt    any      `json:"resets_at"`
		}
		if json.Unmarshal(raw[key], &window) != nil || window.Utilization == nil || *window.Utilization < 0 {
			continue
		}
		usage.Windows[dest] = reportedUsageWindow(*window.Utilization, true, quotaTime(window.ResetsAt, now), false)
	}
	if len(usage.Windows) == 0 {
		return nil
	}
	return &usage
}

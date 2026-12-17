package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/utils"
)

// Only consult the local snapshot. No extra /usage call is made while
// handling a failed generation. Keep its timestamp separate from the error.
func (q *accountQuotaTracker) recentLimitUsage(email, model string, now time.Time) []repository.LimitBucket {
	q.mu.RLock()
	defer q.mu.RUnlock()
	e := q.entries[email]
	if e == nil || e.usage == nil {
		return nil
	}
	var buckets []repository.LimitBucket
	for _, name := range []string{"5h", "7d", "7d_sonnet", "7d_opus", "7d_haiku"} {
		w, ok := e.usage.Windows[name]
		scope, _ := quotaScope(name)
		if !ok || !quotaApplies(scope, model) || w.Utilization == nil || *w.Utilization < 0 || *w.Utilization > 10 {
			continue
		}
		at := usageWindowTime(w, e.usageAt)
		if w.UtilizationAt != nil {
			at = *w.UtilizationAt
		}
		if at.IsZero() || at.After(now) || now.Sub(at) > 15*time.Minute || w.ResetsAt > 0 && w.ResetsAt <= now.Unix() {
			continue
		}
		pct := *w.Utilization * 100
		buckets = append(buckets, repository.LimitBucket{Name: name, Percent: &pct, ObservedAt: at.UTC().Format(time.RFC3339), Reset: normalizedReset(float64(w.ResetsAt), now)})
	}
	return buckets
}

// Shared by the native fhttp client and the mirror's net/http transport.
type limitHeaders interface{ Get(string) string }

func safeLimitLabel(s string) string {
	s = strings.ToLower(s)
	if kind := throttleKind(s); kind != "" {
		return kind
	}
	switch s {
	case "rate_limit_error", "rate_limit_exceeded", "too_many_requests", "resource_exhausted", "overloaded_error", "exceeded_limit", "within_limit", "usage_limit", "usage_limit_error", "message_limit_error",
		"exceeded", "rejected", "allowed", "allowed_warning", "warning", "throttled", "concurrency_limit_reached", "session_limit", "weekly_limit", "spend_limit", "spend_cap", "acceleration_limit", "capacity", "rate_limit", "organization", "account", "workspace", "model", "global", "all", "session", "weekly", "sonnet", "haiku", "opus":
		return s
	}
	return usageClaimWindow(s)
}

// Treat wording only as a display hint. Do not schedule or authorize retries
// from prose, which can contain echoed user data or change by locale.
func limitMessageHint(s string) string {
	s = strings.ToLower(s)
	switch {
	case strings.Contains(s, "too many concurrent"), strings.Contains(s, "concurrent request limit"), strings.Contains(s, "concurrent conversation"), strings.Contains(s, "simultaneous requests"), strings.Contains(s, "concurrency limit"), strings.Contains(s, "parallel conversations"):
		return "concurrency"
	case strings.Contains(s, "tokens per minute"), strings.Contains(s, "tokens/minute"):
		return "tokens_per_minute"
	case strings.Contains(s, "requests per minute"), strings.Contains(s, "requests/minute"):
		return "requests_per_minute"
	case strings.Contains(s, "weekly limit"), strings.Contains(s, "weekly usage"):
		return "weekly_limit"
	case strings.Contains(s, "5-hour limit"), strings.Contains(s, "five-hour limit"), strings.Contains(s, "session limit"):
		return "session_limit"
	case strings.Contains(s, "acceleration limit"):
		return "acceleration_limit"
	case strings.Contains(s, "spend limit"), strings.Contains(s, "spend cap"):
		return "spend_limit"
	case strings.Contains(s, "overloaded"), strings.Contains(s, "at capacity"):
		return "capacity"
	}
	return ""
}

func evidenceCounter(s string) *int64 {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n < 0 || n > 1e15 {
		return nil
	}
	return &n
}

func normalizedReset(v any, now time.Time) string {
	if t := quotaTime(v, now); !t.IsZero() {
		return t.Format(time.RFC3339)
	}
	return ""
}

func (e *NativeError) captureLimit(data []byte, headers limitHeaders, now time.Time) {
	if !e.IsUpstreamQuota() {
		return
	}
	info := &repository.UpstreamLimitEvidence{}
	e.limitEvidence = info
	add := func(k, v string) {
		if v == "" || len(info.Signals) >= 16 {
			return
		}
		item := k + "=" + v
		if !slices.Contains(info.Signals, item) {
			info.Signals = append(info.Signals, item)
		}
	}
	fingerprint := func(s string) {
		if s != "" && len(s) <= 256 && info.RequestFingerprint == "" {
			hash := sha256.Sum256([]byte(s))
			info.RequestFingerprint = hex.EncodeToString(hash[:8])
		}
	}
	if headers != nil {
		for _, name := range []string{"request-id", "x-request-id", "anthropic-request-id"} {
			fingerprint(headers.Get(name))
		}
		if raw := headers.Get("retry-after"); raw != "" {
			info.RetryAfterPresent = true
			if at := retryAfterTime(raw, now); !at.IsZero() {
				info.RetryAfterSec = max(1, int(at.Sub(now).Seconds()+0.999))
			}
		}
		switch strings.ToLower(strings.TrimSpace(headers.Get("x-should-retry"))) {
		case "false":
			v := false
			info.ShouldRetry = &v
			e.NoRetry = true
		case "true":
			v := true
			info.ShouldRetry = &v
		}
		for _, key := range []string{"anthropic-ratelimit-unified-representative-claim", "anthropic-ratelimit-unified-status", "x-ratelimit-limit-type", "anthropic-ratelimit-type"} {
			v := headers.Get(key)
			add("header."+key, safeLimitLabel(v))
			if e.throttleKind == "" {
				e.throttleKind = throttleKind(v)
			}
		}
		// These are diagnostic snapshots, not a reason to extend Retry-After.
		// Token balances can be rounded to zero while a request still fits.
		for _, name := range []string{"requests", "tokens", "input-tokens", "output-tokens", "unified", "unified-5h", "unified-7d"} {
			prefix := "anthropic-ratelimit-" + name + "-"
			b := repository.LimitBucket{Name: name, Limit: evidenceCounter(headers.Get(prefix + "limit")), Remaining: evidenceCounter(headers.Get(prefix + "remaining")),
				Reset: normalizedReset(headers.Get(prefix+"reset"), now), Status: safeLimitLabel(headers.Get(prefix + "status"))}
			if b.Limit != nil || b.Remaining != nil || b.Reset != "" || b.Status != "" {
				info.Buckets = append(info.Buckets, b)
			}
		}
	}
	if usage := e.quotaUsage; usage != nil {
		for _, name := range []string{"5h", "7d", "7d_sonnet", "7d_opus", "7d_haiku", "five_hour", "seven_day", "seven_day_sonnet", "seven_day_opus", "seven_day_haiku"} {
			window, ok := usage.Windows[name]
			if !ok {
				continue
			}
			b := repository.LimitBucket{Name: usageClaimWindow(name), Status: safeLimitLabel(window.Status), Reset: normalizedReset(float64(window.ResetsAt), now)}
			if v := window.Utilization; v != nil && *v >= 0 && *v <= 10 {
				p := *v * 100
				b.Percent = &p
			}
			info.Buckets = append(info.Buckets, b)
		}
	}
	var body map[string]any
	if len(data) == 0 {
		info.BodyFormat = "empty"
		return
	}
	if len(data) > 1<<20 || json.Unmarshal(data, &body) != nil || body == nil {
		info.BodyFormat = "non_json"
		if len(data) >= 32<<10 {
			info.BodyFormat = "large_or_incomplete"
		}
		return
	}
	info.BodyFormat = "json"
	var visit func(map[string]any, string, int)
	visit = func(obj map[string]any, path string, depth int) {
		if depth > 7 || len(info.Signals) >= 16 {
			return
		}
		if id, ok := obj["request_id"].(string); ok {
			fingerprint(id)
		}
		for _, key := range []string{"type", "code", "reason", "limit_type", "rate_limit_type", "limitType", "rateLimitType", "representativeClaim", "representative_claim", "kind", "scope", "status", "stop_reason"} {
			if v, ok := obj[key].(string); ok {
				if label := safeLimitLabel(v); label != "" {
					add(path+key, label)
				} else if key != "type" && v != "" {
					add(path+key, "unrecognized")
				}
			}
		}
		for _, key := range []string{"limit", "remaining", "current", "max_concurrent", "concurrent_requests", "retry_after_ms"} {
			if v, ok := obj[key].(float64); ok && v >= 0 && v <= 1e15 && float64(int64(v)) == v {
				add(path+key, strconv.FormatInt(int64(v), 10))
			}
		}
		if v, ok := obj["retry_after"]; ok {
			if n := retryAfterTime(limitDelayText(v), now); !n.IsZero() {
				add(path+"retry_after", strconv.Itoa(max(1, int(n.Sub(now).Seconds()+0.999))))
			}
		}
		for _, key := range []string{"reset", "resetsAt", "resets_at", "reset_at", "resetAt"} {
			if v, ok := obj[key]; ok {
				add(path+key, normalizedReset(v, now))
			}
		}
		for _, key := range []string{"is_active", "overageInUse"} {
			if v, ok := obj[key].(bool); ok {
				add(path+key, strconv.FormatBool(v))
			}
		}
		for _, key := range []string{"error", "details", "message_limit", "resolved", "limit", "rate_limit", "metadata", "delta", "message"} {
			switch child := obj[key].(type) {
			case map[string]any:
				visit(child, path+key+".", depth+1)
			case string:
				if key != "message" {
					continue
				}
				var inner map[string]any
				if strings.HasPrefix(strings.TrimSpace(child), "{") && json.Unmarshal([]byte(child), &inner) == nil {
					info.BodyFormat = "nested_json"
					visit(inner, path+key+".", depth+1)
				} else if info.MessageHint == "" {
					info.MessageHint = limitMessageHint(child)
				}
			}
		}
	}
	visit(body, "", 0)
}

func limitDelayText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return ""
}

// A prior SSE notice describes the stream, not necessarily the final
// error. Label it separately, without changing dispatch based on it.
func appendLimitNotice(info *repository.UpstreamLimitEvidence, data []byte, now time.Time) {
	notice := NativeError{Status: 429, Code: "upstream_rate_limited", quotaUsage: parseMessageLimit(data, now)}
	notice.captureLimit(data, nil, now)
	for _, item := range notice.limitEvidence.Signals {
		if len(info.Signals) >= 16 {
			break
		}
		info.Signals = append(info.Signals, "prior_message_limit."+item)
	}
	for _, bucket := range notice.limitEvidence.Buckets {
		bucket.Name = "prior_message_limit." + bucket.Name
		info.Buckets = append(info.Buckets, bucket)
	}
}

// Errors only. Successful streams don't copy response headers or parse
// additional data. Preserve the non-sensitive classification across layers.
func (e *nativeWireEvent) captureWireLimit(data []byte, now time.Time) {
	e.quotaHints, e.throttleKind = responseLimitDetails("", data, now)
	e.quotaUsage = responseAccountUsage(data, now)
	var limit *NativeError
	if e.Type == "error" {
		if e.Error.Type == "rate_limit_error" || e.Error.Type == "rate_limit_exceeded" {
			switch label := utils.UpstreamErrorLabel(data); label {
			case "usage_limit", "usage_limit_error", "message_limit_error":
				e.Error.Type = label
			}
		}
		limit, _ = nativeStreamError(e.Error.Type).(*NativeError)
	} else {
		limit = nativeStopError(e.stopReason())
	}
	if limit != nil && limit.IsUpstreamQuota() {
		limit.quotaUsage = e.quotaUsage
		limit.captureLimit(data, nil, now)
		e.limitEvidence = limit.limitEvidence
	}
}

package utils

import (
	"encoding/json"
	"strings"
)

// Extract only known classifications. Arbitrary upstream messages can contain
// tokens, cookies, user prompts or HTML, so they never enter diagnostic logs.
func UpstreamErrorLabel(data []byte) string {
	// Fixed classifications only, including interstitials which do not carry
	// JSON. Do not store their HTML, IP address, challenge tokens or cookies.
	text := strings.ToLower(string(data[:min(len(data), 32<<10)]))
	if strings.Contains(text, "<html") || strings.Contains(text, "<!doctype html") {
		switch {
		case strings.Contains(text, "web application firewall"), strings.Contains(text, "<title>blocked</title>"):
			return "upstream_waf_blocked"
		case strings.Contains(text, "just a moment"), strings.Contains(text, "cf-chl-"):
			return "upstream_browser_challenge"
		case strings.Contains(text, "cloudflare") && strings.Contains(text, "access denied"):
			return "upstream_access_denied"
		}
	}
	var body struct {
		Code    string          `json:"code"`
		Type    string          `json:"type"`
		Message json.RawMessage `json:"message"`
		Error   struct {
			Type    string          `json:"type"`
			Code    string          `json:"code"`
			Message json.RawMessage `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &body) != nil {
		return ""
	}
	// Some 429 envelopes carry an object at message. A non-string detail
	// must not erase a valid sibling code or type.
	var nested, outer string
	_ = json.Unmarshal(body.Error.Message, &nested)
	_ = json.Unmarshal(body.Message, &outer)
	message := strings.ToLower(nested + " " + outer)
	if (strings.Contains(message, "already") || strings.Contains(message, "active") || strings.Contains(message, "another")) && (strings.Contains(message, "in progress") || strings.Contains(message, "streaming") || strings.Contains(message, "running")) {
		return "generation_already_in_progress"
	}
	if strings.Contains(message, "account") && (strings.Contains(message, "mismatch") || strings.Contains(message, "expected account")) {
		return "account_mismatch"
	}
	// These explicit quota labels can coexist with a generic rate_limit_error.
	// Keep the same classification for HTTP errors and SSE prelude events.
	labels := [...]string{body.Error.Code, body.Error.Type, body.Code, body.Type}
	for _, value := range labels {
		switch value {
		case "usage_limit", "usage_limit_error", "message_limit_error":
			return value
		}
	}
	for _, value := range labels {
		switch value {
		case "not_found", "not_found_error", "invalid_request_error", "authentication_error", "permission_error", "permission_denied", "unauthenticated", "conflict_error", "already_exists", "failed_precondition", "aborted", "unavailable", "overloaded_error", "rate_limit_error", "resource_exhausted", "api_error", "account_mismatch", "generation_already_in_progress":
			return value
		}
	}
	return ""
}

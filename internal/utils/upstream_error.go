package utils

import (
	"encoding/json"
	"strings"
)

// Extract only known classifications. Arbitrary upstream messages can contain
// tokens, cookies, user prompts or HTML, so they never enter diagnostic logs.
func UpstreamErrorLabel(data []byte) string {
	var body struct {
		Code    string `json:"code"`
		Type    string `json:"type"`
		Message string `json:"message"`
		Error   struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &body) != nil {
		return ""
	}
	message := strings.ToLower(body.Error.Message + " " + body.Message)
	if strings.Contains(message, "already") && (strings.Contains(message, "in progress") || strings.Contains(message, "streaming") || strings.Contains(message, "running")) {
		return "generation_already_in_progress"
	}
	if strings.Contains(message, "account") && (strings.Contains(message, "mismatch") || strings.Contains(message, "expected account")) {
		return "account_mismatch"
	}
	for _, value := range []string{body.Error.Code, body.Error.Type, body.Code, body.Type} {
		switch value {
		case "not_found", "not_found_error", "invalid_request_error", "authentication_error", "permission_error", "permission_denied", "unauthenticated", "conflict_error", "already_exists", "failed_precondition", "aborted", "unavailable", "overloaded_error", "rate_limit_error", "resource_exhausted", "api_error", "account_mismatch", "generation_already_in_progress":
			return value
		}
	}
	return ""
}

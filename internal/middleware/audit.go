package middleware

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/internal/utils"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type auditWriter struct {
	gin.ResponseWriter
	body bytes.Buffer
}

func (w *auditWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *auditWriter) Write(data []byte) (int, error) {
	if w.Status() >= http.StatusBadRequest && w.body.Len() < 32768 {
		w.body.Write(data[:min(len(data), 32768-w.body.Len())])
	}
	return w.ResponseWriter.Write(data)
}
func (w *auditWriter) WriteString(data string) (int, error) {
	if w.Status() >= http.StatusBadRequest && w.body.Len() < 32768 {
		w.body.WriteString(data[:min(len(data), 32768-w.body.Len())])
	}
	return w.ResponseWriter.WriteString(data)
}

// Audit before authentication so malformed bodies, missing keys and unmatched
// API routes are observable as well as failures inside the completion handler.
func APIAudit() gin.HandlerFunc {
	return func(c *gin.Context) {
		api := c.Request.URL.Path == "/v1" || strings.HasPrefix(c.Request.URL.Path, "/v1/") || c.Request.URL.Path == "/api/usage/token"
		mirror := c.FullPath() == "" && (!api || MirrorRequest(c.Request))
		if !api && !mirror {
			c.Next()
			return
		}
		id := "req_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		c.Header("request-id", id)
		c.Header("X-Request-ID", id)
		c.Set("request_id", id)
		started := time.Now()
		if api && !mirror {
			c.Set("api_started", started)
		}
		w := &auditWriter{ResponseWriter: c.Writer}
		c.Writer = w
		c.Next()
		if w.Status() < 400 || c.GetBool("api_logged") {
			return
		}
		if c.GetBool("responses_websocket_fallback") && w.Status() == http.StatusUpgradeRequired {
			slog.Debug("[HTTP] Responses WebSocket fallback to SSE", "request_id", id)
			return
		}
		if c.GetBool("billing_usage_probe") && w.Status() == http.StatusNotImplemented {
			slog.Debug("[HTTP] unsupported balance probe", "request_id", id, "path", c.Request.URL.Path)
			return
		}
		finished := time.Now()
		entry := repository.APILog{Endpoint: strings.TrimPrefix(c.Request.URL.Path, "/v1/"), StatusCode: w.Status(), DurationMs: finished.Sub(started).Milliseconds(), CreatedAt: finished.UTC().Format(time.RFC3339)}
		entry.RequestID = id
		entry.Method, entry.Path, entry.Source = c.Request.Method, c.Request.URL.Path, "api"
		auditValue, _ := c.Get("native_admission_audit")
		admission, _ := auditValue.(*repository.APILog)
		if admission != nil {
			entry.Model, entry.Stream = admission.Model, admission.Stream
			entry.NativeDiagnostics = admission.NativeDiagnostics
		}
		if mirror {
			entry.Source, entry.Endpoint = "mirror", "mirror"
			if trace := MirrorAuditFrom(c.Request); trace != nil {
				if trace.ClientCanceled {
					slog.Debug("[mirror] client cancelled the request", "request_id", id, "path", c.Request.URL.Path)
					return
				}
				if expectedMirrorReadFailure(c.Request, w.Status(), trace) {
					slog.Debug("[mirror] optional read unavailable", "request_id", id, "path", c.Request.URL.Path, "status", w.Status(), "error", trace.UpstreamError)
					return
				}
				entry.Account, entry.ConversationID, entry.Model = trace.Account, trace.ConversationID, trace.Model
				if trace.LimitDiagnostics != nil {
					entry.NativeDiagnostics = trace.LimitDiagnostics
					entry.NativeDiagnostics.Timeline[0].AtMs = entry.DurationMs
				}
				if config.Get().DetailedAPILog {
					data, _ := json.Marshal(trace)
					entry.Response = string(data)
				}
			}
		}
		var response struct {
			Error json.RawMessage `json:"error"`
		}
		if !mirror && json.Unmarshal(w.body.Bytes(), &response) == nil && len(response.Error) > 0 {
			entry.Error = string(response.Error)
			var details struct {
				Cause struct {
					Code   string `json:"code"`
					Status int    `json:"status"`
				} `json:"cause"`
				ContinuationStatus    string `json:"continuation_status"`
				ContinuationPhase     string `json:"continuation_phase"`
				QuotaPhase            string `json:"quota_phase"`
				RecoveryBlockedReason string `json:"recovery_blocked_reason"`
				PreviousFailure       bool   `json:"previous_failure"`
			}
			if json.Unmarshal(response.Error, &details) == nil {
				entry.CauseCode, entry.CauseStatus = details.Cause.Code, details.Cause.Status
				entry.ContinuationStatus, entry.ContinuationPhase, entry.QuotaPhase = details.ContinuationStatus, details.ContinuationPhase, details.QuotaPhase
				if details.PreviousFailure || details.RecoveryBlockedReason != "" {
					if entry.NativeDiagnostics == nil {
						entry.NativeDiagnostics = &repository.NativeLogDiagnostics{}
					}
					entry.NativeDiagnostics.PreviousFailure = details.PreviousFailure
					entry.NativeDiagnostics.RecoveryBlockedReason = details.RecoveryBlockedReason
				}
			}
		} else {
			entry.Error = "Request rejected before completion"
			if mirror {
				code := w.Header().Get("X-Mirror-Error")
				switch code {
				case "mirror_auth_required":
					entry.Error = "mirror_auth_required: Gateway login cookie is missing or invalid; sign in again"
				case "mirror_account_required":
					entry.Error = "mirror_account_required: No valid selected account; select a mirror account"
				case "mirror_database_unavailable":
					entry.Error = "mirror_database_unavailable: Account database read failed; selected account was preserved"
				case "mirror_account_rate_limited":
					entry.Error = "mirror_account_rate_limited: Gateway cooldown blocked this mirror generation locally; no upstream request was sent"
				case "upstream_session_expired":
					entry.Error = "upstream_session_expired: Claude.ai redirected to login; refresh the account session"
				case "upstream_connection_error":
					entry.Error = "upstream_connection_error: Check outbound connectivity and CLAUDE_PROXY"
				case "upstream_timeout":
					entry.Error = "upstream_timeout: Claude.ai did not return response headers in time"
				default:
					entry.Error = fmt.Sprintf("Mirror request failed (HTTP %d)", w.Status())
					if code == fmt.Sprintf("upstream_http_%d", w.Status()) {
						entry.Error = fmt.Sprintf("%s: Upstream rejected the mirror request", code)
					}
				}
			}
		}
		if mirror {
			if trace := MirrorAuditFrom(c.Request); trace != nil {
				if trace.UpstreamError != "" {
					entry.Error += "; upstream_error=" + trace.UpstreamError
				}
				if len(trace.Validation) > 0 {
					entry.Error += "; validation=" + strings.Join(trace.Validation, ", ")
				}
				if trace.BlockedUntil != "" {
					entry.Error += "; retry_at=" + trace.BlockedUntil
				}
			}
		}
		if value, ok := c.Get("api_ingress"); ok {
			if ingress, ok := value.(*repository.RequestIngress); ok {
				if entry.NativeDiagnostics == nil {
					entry.NativeDiagnostics = &repository.NativeLogDiagnostics{}
				}
				ingress.ElapsedMs = entry.DurationMs
				entry.NativeDiagnostics.Ingress = ingress
			}
		}
		if value, ok := c.Get("api_request"); ok {
			if raw, ok := value.([]byte); ok {
				if admission == nil {
					var request struct {
						Model  string `json:"model"`
						Stream bool   `json:"stream"`
					}
					_ = json.Unmarshal(raw, &request)
					entry.Model, entry.Stream = request.Model, request.Stream
				}
				if config.Get().DetailedAPILog {
					entry.Request, _ = utils.RequestLog(raw)
				}
			}
		}
		if original := c.GetString("native_original_request_id"); original != "" {
			entry.OriginalRequestID = original
			entry.NativeSessionID = w.Header().Get("X-Native-Session-ID")
		}
		entry.Error = utils.RedactMedia(entry.Error).(string)
		slog.Warn("[HTTP] request rejected", "request_id", id, "source", entry.Source, "method", entry.Method, "path", entry.Path, "status", entry.StatusCode, "error", entry.Error)
		repository.RecordAPICall(entry, nil)
	}
}

func expectedMirrorReadFailure(r *http.Request, status int, trace *MirrorAudit) bool {
	if trace.UpstreamStatus != status || trace.Account == "" || trace.UpstreamHost != "claude.ai" {
		return false
	}
	path := r.URL.Path
	if status == http.StatusForbidden && r.Method == http.MethodGet && trace.UpstreamError == "permission_error" {
		// The mirror shell probes subscription status independently of chat. Keep
		// the upstream denial for the browser and recognize only the selected org.
		if org, err := uuid.Parse(trace.OrganizationID); err == nil && org != uuid.Nil {
			return path == "/api/organizations/"+org.String()+"/subscription_status"
		}
		return false
	}
	if status != http.StatusNotFound {
		return false
	}
	// The mirror shell probes optional kept-page support without a body.
	// Preserve the upstream 404 while excluding this HEAD probe from calls.
	if r.Method == http.MethodHead && path == "/edge-api/kept-page/new" {
		return true
	}
	// The browser may read the timeline through a server-streaming Connect
	// RPC using POST. Preserve its response and keep it out of model logs.
	if r.Method == http.MethodPost && path == "/claudeai-rpc/anthropic.bard.api.v1alpha.ConversationService/StreamTimeline" {
		return trace.UpstreamError == "" || trace.UpstreamError == "not_found" || trace.UpstreamError == "not_found_error"
	}
	if r.Method != http.MethodGet || trace.UpstreamError != "not_found_error" {
		return false
	}
	if path == "/api/auth/mfa" || path == "/api/auth/mfa/keys" {
		return true
	}
	if trace.ConversationID != "" && mirrorConversationRead(path, trace.ConversationID) {
		return true
	}
	for _, route := range []struct{ prefix, key string }{
		{"/api/stripe/", "balance"},
		{"/api/stripe/", "invoices"},
		{"/api/claude_code/organizations/", "user_settings"},
	} {
		if suffix, ok := strings.CutPrefix(path, route.prefix); ok {
			id, leaf, _ := strings.Cut(suffix, "/")
			if _, err := uuid.Parse(id); err == nil && leaf == route.key {
				return true
			}
		}
	}
	return false
}

// Opening an old chat can issue both a conversation read and a composer notice
// read. An unavailable conversation is still a 404 on both browser requests.
func mirrorConversationRead(path, conversation string) bool {
	suffix, ok := strings.CutPrefix(path, "/api/organizations/")
	if !ok {
		return false
	}
	org, suffix, _ := strings.Cut(suffix, "/")
	if _, err := uuid.Parse(org); err != nil {
		return false
	}
	collection, suffix, _ := strings.Cut(suffix, "/")
	if collection != "chat_conversations" && collection != "chat_conversations_v2" {
		return false
	}
	id, action, hasAction := strings.Cut(suffix, "/")
	chat, err := uuid.Parse(id)
	return err == nil && chat.String() == conversation && (!hasAction || action == "composer_notices")
}

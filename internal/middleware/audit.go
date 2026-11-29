package middleware

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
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

func (w *auditWriter) Write(data []byte) (int, error) {
	if w.body.Len() < 32768 {
		w.body.Write(data[:min(len(data), 32768-w.body.Len())])
	}
	return w.ResponseWriter.Write(data)
}
func (w *auditWriter) WriteString(data string) (int, error) { return w.Write([]byte(data)) }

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
		w := &auditWriter{ResponseWriter: c.Writer}
		c.Writer = w
		c.Next()
		if w.Status() < 400 || c.GetBool("api_logged") {
			return
		}
		entry := repository.APILog{Endpoint: strings.TrimPrefix(c.Request.URL.Path, "/v1/"), StatusCode: w.Status(), DurationMs: time.Since(started).Milliseconds()}
		entry.RequestID = id
		entry.Method, entry.Path, entry.Source = c.Request.Method, c.Request.URL.Path, "api"
		if mirror {
			entry.Source, entry.Endpoint = "mirror", "mirror"
			if trace := MirrorAuditFrom(c.Request); trace != nil {
				entry.Account, entry.ConversationID, entry.Model = trace.Account, trace.ConversationID, trace.Model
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
				case "upstream_session_expired":
					entry.Error = "upstream_session_expired: Claude.ai redirected to login; refresh the account session"
				case "upstream_connection_error":
					entry.Error = "upstream_connection_error: Check outbound connectivity and CLAUDE_PROXY"
				default:
					entry.Error = fmt.Sprintf("Mirror request failed (HTTP %d)", w.Status())
					if code == fmt.Sprintf("upstream_http_%d", w.Status()) {
						entry.Error = fmt.Sprintf("%s: Upstream rejected the mirror request", code)
					}
				}
			}
		}
		if mirror {
			if trace := MirrorAuditFrom(c.Request); trace != nil && trace.UpstreamError != "" {
				entry.Error += "; upstream_error=" + trace.UpstreamError
			}
		}
		if value, ok := c.Get("api_request"); ok {
			if raw, ok := value.([]byte); ok {
				var request struct {
					Model  string `json:"model"`
					Stream bool   `json:"stream"`
				}
				_ = json.Unmarshal(raw, &request)
				entry.Model, entry.Stream = request.Model, request.Stream
				if config.Get().DetailedAPILog {
					entry.Request, _ = utils.RequestLog(raw)
				}
			}
		}
		entry.Error = utils.RedactMedia(entry.Error).(string)
		slog.Warn("[HTTP] request rejected", "request_id", id, "source", entry.Source, "method", entry.Method, "path", entry.Path, "status", entry.StatusCode, "error", entry.Error)
		repository.InsertAPILog(entry)
	}
}

package middleware

import (
	"bytes"
	"encoding/json"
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
		if !strings.HasPrefix(c.Request.URL.Path, "/v1/") {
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
		var response struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(w.body.Bytes(), &response) == nil && len(response.Error) > 0 {
			entry.Error = string(response.Error)
		} else {
			entry.Error = "Request rejected before completion"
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
		slog.Warn("[API] request rejected", "request_id", id, "endpoint", entry.Endpoint, "status", entry.StatusCode, "error", entry.Error)
		repository.InsertAPILog(entry)
	}
}

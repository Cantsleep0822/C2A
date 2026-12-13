package adapter

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"claude2api/internal/repository"
	"github.com/gin-gonic/gin"
)

// Bound an upload stall, not the total upload or the time spent generating.
// Renew at most once every five seconds on a progressing connection.
// The extra interval ensures the last successful read always has at
// least 90 seconds of slack. There is no deadline on subsequent SSE.
const (
	bodyIdleTimeout   = 90 * time.Second
	bodyRenewInterval = 5 * time.Second
)

type idleBodyReader struct {
	body    io.Reader
	ctrl    *http.ResponseController
	renewed time.Time
}

// Correlation hint only. Do not use forwarding headers for authorization,
// routing or timeouts, and never store the unbounded header map.
func railwayRequestID(h http.Header) string {
	id := h.Get("X-Railway-Request-Id")
	if len(id) == 0 || len(id) > 128 || h.Get("X-Railway-Edge") == "" {
		return ""
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return ""
		}
	}
	return id
}

func (r *idleBodyReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)
	if n > 0 && err == nil && time.Since(r.renewed) >= bodyRenewInterval {
		r.renewed = time.Now()
		_ = r.ctrl.SetReadDeadline(r.renewed.Add(bodyIdleTimeout + bodyRenewInterval))
	}
	return n, err
}

func bodyFailureCode(err error) string {
	var limit *http.MaxBytesError
	var netErr net.Error
	switch {
	case errors.As(err, &limit):
		return "request_body_too_large"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "request_body_incomplete"
	case errors.Is(err, context.Canceled):
		return "request_cancelled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "request_body_timeout"
	default:
		return "request_body_read_error"
	}
}

func handleBodyReadError(c *gin.Context) bool {
	value, _ := c.Get("api_ingress")
	ingress, _ := value.(*repository.RequestIngress)
	if ingress == nil || ingress.Failure == "" || ingress.Failure == "invalid_request_json" {
		return false
	}
	// A partial HTTP/1 body cannot be reused. Do not wait to drain it on
	// the error path. HTTP/2 owns the stream independently of its peers.
	if c.Request.ProtoMajor == 1 {
		c.Header("Connection", "close")
		_ = http.NewResponseController(c.Writer).SetReadDeadline(time.Now())
	}
	status, kind, message := http.StatusBadRequest, "invalid_request_error", "请求体读取失败，未发起模型请求"
	switch ingress.Failure {
	case "request_body_too_large":
		status, kind, message = http.StatusRequestEntityTooLarge, "request_too_large", "请求体超过允许大小"
	case "request_body_timeout":
		status, kind, message = http.StatusRequestTimeout, "timeout_error", "请求体传输超时，未发起模型请求"
	case "request_cancelled":
		status, kind, message = 499, "api_error", "请求在转发前已取消"
	case "request_body_incomplete":
		message = "请求体未传输完整，未发起模型请求"
	}
	c.JSON(status, gin.H{"type": "error", "request_id": c.GetString("request_id"),
		"error": gin.H{"type": kind, "code": ingress.Failure, "message": message}})
	return true
}

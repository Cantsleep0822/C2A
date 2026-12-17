package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"claude2api/internal/utils"
	fhttp "github.com/bogdanfinn/fhttp"
	tlsclient "github.com/bogdanfinn/tls-client"
)

var upstreamHeaderTimeout = 45 * time.Second

type upstreamBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *upstreamBody) Close() error { b.cancel(); return b.ReadCloser.Close() }

type upstreamDuplex struct {
	io.ReadWriteCloser
	cancel context.CancelFunc
}

func (b *upstreamDuplex) Close() error { b.cancel(); return b.ReadWriteCloser.Close() }

// Bound connection/response-header waiting without limiting an active SSE or
// WebSocket to that deadline. A 101 body must keep its Writer implementation.
func doUpstream(client tlsclient.HttpClient, req *fhttp.Request) (*fhttp.Response, error) {
	ctx, cancelCause := context.WithCancelCause(req.Context())
	cancel := func() { cancelCause(nil) }
	timer := time.AfterFunc(upstreamHeaderTimeout, func() { cancelCause(context.DeadlineExceeded) })
	resp, err := client.Do(req.WithContext(ctx))
	if !timer.Stop() {
		cancelCause(context.DeadlineExceeded)
	}
	if cause := context.Cause(ctx); cause != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		cancel()
		return nil, cause
	}
	if err != nil {
		cancel()
		return nil, err
	}
	if duplex, ok := resp.Body.(io.ReadWriteCloser); ok {
		resp.Body = &upstreamDuplex{duplex, cancel}
	} else {
		resp.Body = &upstreamBody{resp.Body, cancel}
	}
	return resp, nil
}

func upstreamRejection(status int, stage string) error {
	if status < 300 {
		return nativeError(502, "native_protocol_error", fmt.Sprintf("Claude.ai %s returned an unexpected HTTP status (%d)", stage, status))
	}
	if status < 400 {
		return nativeError(502, "upstream_redirect", "Claude.ai "+stage+" redirected instead of returning an API response; check account authentication and proxy routing")
	}
	code := "native_upstream_rejected"
	message := fmt.Sprintf("Claude.ai %s rejected (HTTP %d)", stage, status)
	switch status {
	case 401:
		code = "upstream_session_expired"
		message += "; refresh the account session"
	case 403:
		code = "upstream_access_denied"
		message += "; the upstream denied access to this operation"
	case 429:
		code = "upstream_rate_limited"
		message += "; upstream rate limit"
	case 503, 529:
		code = "upstream_overloaded"
		message += "; retry shortly"
	}
	return nativeError(status, code, message)
}

func upstreamHTTPRejection(status int, stage string, data []byte, headers limitHeaders) error {
	rejection := upstreamRejection(status, stage)
	if failure, ok := rejection.(*NativeError); ok {
		var retryAfter string
		if headers != nil {
			retryAfter = headers.Get("Retry-After")
		}
		if label := utils.UpstreamErrorLabel(data); label != "" {
			failure.upstreamLabel = label
			failure.Message += "; upstream_error=" + label
		}
		if status == 400 {
			if issues := utils.UpstreamValidationIssues(data); len(issues) > 0 {
				failure.upstreamValidation = issues
				failure.Message += "; validation=" + strings.Join(issues, ",")
			}
		}
		now := time.Now().UTC()
		failure.quotaHints, failure.throttleKind = responseLimitDetails(retryAfter, data, now)
		if status == 429 {
			failure.quotaUsage = responseAccountUsage(data, now)
			failure.captureLimit(data, headers, now)
			// These are local operation labels. Never retain request paths,
			// account identifiers or arbitrary provider error text.
			switch stage {
			case "conversation creation", "thinking settings", "session initialization", "account lookup", "image upload", "completion", "tool_result":
				failure.limitStage = strings.ReplaceAll(stage, " ", "_")
			case "":
				failure.limitStage = "conversation_settings"
			default:
				failure.limitStage = "upstream_http"
			}
		}
		for _, hint := range failure.quotaHints {
			failure.RetryAfter = max(failure.RetryAfter, max(1, int(time.Until(hint.Until).Seconds()+0.999)))
		}
	}
	return rejection
}

type nativeSetupStage string

const (
	nativeThinkingSetup     nativeSetupStage = "thinking_settings"
	nativeConversationSetup nativeSetupStage = "conversation_creation"
)

func nativeSetupRejection(status int, stage nativeSetupStage, headers limitHeaders, data []byte) error {
	err := upstreamHTTPRejection(status, strings.ReplaceAll(string(stage), "_", " "), data, headers)
	if failure, ok := err.(*NativeError); ok && failure.Status == 403 &&
		(failure.upstreamLabel == "permission_error" || failure.upstreamLabel == "permission_denied") {
		// These two responses definitively reject account setup before a
		// generation. Other 403s and ambiguous failures keep their own policy.
		failure.setupDenial, failure.NoRetry = stage, true
	}
	return err
}

func nativeSetupError(err error, stage string) error {
	var ne *NativeError
	if errors.As(err, &ne) {
		return err
	}
	return nativeError(502, "upstream_connection_error", "Claude.ai "+stage+" failed; check outbound DNS/TLS/proxy connectivity")
}

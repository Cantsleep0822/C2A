package service

import (
	"context"
	"errors"
	"net/http"
	"time"
)

const nativeFailureTTL = 15 * time.Minute
const nativeQuotaPausedStop = "quota_paused"
const nativeContinuationPausedStop = "continuation_paused"

func pauseNativeToolResult(cause *NativeError) *NativeError {
	if cause.IsPaused() {
		return cause
	}
	failure := *cause
	failure.Status, failure.Code = http.StatusFailedDependency, "native_tool_result_paused"
	failure.ContinuationPaused, failure.NoRetry, failure.RetryAfter = true, true, 0
	if failure.CauseCode == "" {
		failure.CauseCode, failure.CauseStatus = cause.Code, cause.Status
	}
	failure.Message = "Task paused because the pending tool result could not be continued. " + cause.Message +
		". The gateway closes this session and requests a stop for any active completion. Inspect the recorded results before resuming to avoid repeating tools that already ran."
	return &failure
}

func pauseNativeQuota(cause *NativeError) *NativeError {
	if cause.QuotaPaused {
		return cause
	}
	failure := *cause
	failure.Status = http.StatusFailedDependency
	failure.Code = "native_quota_paused"
	failure.QuotaPaused, failure.NoRetry, failure.RetryAfter = true, true, 0
	if failure.CauseCode == "" {
		failure.CauseCode, failure.CauseStatus = cause.Code, cause.Status
	}
	if cause.QuotaPhase == nativeQuotaBeforeGeneration {
		// A new message was refused before generation. A later turn can use
		// the retained parent once the original account is available again.
		failure.Message = "The new message could not be continued safely. " + cause.Message +
			". Check the original conversation before sending another message. Do not replay earlier tool results."
		return &failure
	}
	failure.Message = "Task paused because a safe quota continuation could not be confirmed. " + cause.Message +
		". Inspect the original session and the recorded tool results before resuming. Repeating this request will not resume the task."
	return &failure
}

func pauseNativeContinuation(cause *NativeError) *NativeError {
	failure := *cause
	failure.Status, failure.Code = http.StatusFailedDependency, "native_continuation_paused"
	failure.ContinuationPaused, failure.NoRetry, failure.RetryAfter = true, true, 0
	if failure.CauseCode == "" {
		failure.CauseCode, failure.CauseStatus = cause.Code, cause.Status
	}
	failure.Message = "Task paused because a verified continuation could not be completed. " + cause.Message +
		". Inspect the recorded tool results before resuming. Repeating this request will not resume the task."
	return &failure
}

// Keep confirmed terminal failures when the outer deadline fires.
func nativeContextError(ctx context.Context, err error) error {
	if err == nil || ctx.Err() == nil {
		return err
	}
	var ne *NativeError
	if errors.As(err, &ne) && ne.NoRetry {
		return err
	}
	if errors.Is(context.Cause(ctx), errNativeTurnDeadline) {
		return nativeError(504, "native_turn_timeout", "The generation turn exceeded its time limit; the upstream stream was closed")
	}
	return nativeError(499, "request_cancelled", "Request cancelled")
}

func closedToolStreamFailure(ne *NativeError) *NativeError {
	failure := *ne
	failure.NoRetry = true
	// Retry advice may be lost when an API is forwarded through another
	// gateway. A dead tool stream cannot recover even when account quota resets:
	// keep the cause, but never advertise it as a fresh, retryable 429/5xx.
	if ne.Status == 408 || ne.Status == 409 || ne.Status == 429 || ne.Status >= 500 {
		failure.Status = 422
		failure.Code = "native_session_failed"
		failure.CauseCode, failure.CauseStatus = ne.Code, ne.Status
		failure.Message = "The original native tool stream is closed after " + ne.Code + ": " + ne.Message +
			". Repeating this tool result cannot restore it and will not call upstream. Start a new conversation; do not repeat tools that already ran."
	}
	failure.RetryAfter = 0
	return &failure
}

// Keep only bounded diagnostic tombstones, never streams, credentials, tool
// content or replayable work. A retry must not execute the same tool twice.
func (m *NativeManager) rememberFailure(s *nativeSession, err error, stopReason, requestID string) {
	var ne *NativeError
	if !errors.As(err, &ne) {
		return
	}
	failure := nativeFailure{
		requestID: requestID,
		code:      ne.Code[:min(len(ne.Code), 128)], message: ne.Message[:min(len(ne.Message), 2048)], expires: time.Now().Add(nativeFailureTTL),
		causeCode: ne.CauseCode, causeStatus: ne.CauseStatus, quotaPhase: ne.QuotaPhase, quotaRetryAt: ne.QuotaRetryAt, quotaPaused: ne.QuotaPaused,
		continuationPaused: ne.ContinuationPaused, continuationPhase: ne.ContinuationPhase,
		recoveryBlockedReason: ne.RecoveryBlockedReason,
	}
	if ne.NoRetry {
		failure.resultStatus = ne.Status
		failure.turn = &NativeTurn{SessionID: s.id, Account: s.account, ConversationID: s.conversationID(), StopReason: stopReason, NoModelUsage: true}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failures == nil {
		m.failures = map[string]nativeFailure{}
	}
	put := func(kind, id string) {
		if len(m.failures) >= 4096 {
			var oldest string
			var deadline time.Time
			for key, item := range m.failures {
				if oldest == "" || item.expires.Before(deadline) {
					oldest, deadline = key, item.expires
				}
			}
			delete(m.failures, oldest)
		}
		m.failures[s.owner+"\x00"+kind+"\x00"+id] = failure
	}
	put("session", s.id)
	for _, id := range s.callIDs[max(0, len(s.callIDs)-128):] {
		put("call", id)
	}
}

// Called under m.mu. The owner is part of the key to preserve tenant isolation.
func (m *NativeManager) previousFailure(owner, kind, id string, result bool) error {
	f, ok := m.failures[owner+"\x00"+kind+"\x00"+id]
	if !ok || time.Now().After(f.expires) {
		return nil
	}
	if (result || f.quotaPaused || f.continuationPaused) && f.turn != nil {
		return &NativeError{
			Status: f.resultStatus, Code: f.code, Message: f.message, NoRetry: true, previousTurn: f.turn,
			CauseCode: f.causeCode, CauseStatus: f.causeStatus, QuotaPhase: f.quotaPhase, QuotaRetryAt: f.quotaRetryAt, QuotaPaused: f.quotaPaused,
			ContinuationPaused: f.continuationPaused, ContinuationPhase: f.continuationPhase,
			RecoveryBlockedReason: f.recoveryBlockedReason, PreviousFailure: true, OriginalRequestID: f.requestID,
		}
	}
	message := "The previous native turn failed before saving a resumable point after " + f.code + ": " + f.message + ". Start a new conversation."
	if result {
		message = "The original native stream was closed after " + f.code + ": " + f.message + ". Repeating this tool result cannot restore it; start a new conversation."
	}
	return nativeError(409, "native_session_failed", message)
}

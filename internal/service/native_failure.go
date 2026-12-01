package service

import (
	"errors"
	"time"
)

const nativeFailureTTL = 15 * time.Minute

func closedToolStreamFailure(ne *NativeError) *NativeError {
	failure := *ne
	failure.NoRetry = true
	switch ne.Code {
	case "upstream_rate_limited":
		failure.Message += ". The original tool stream is closed; repeating this tool result does not call upstream. Start a new conversation to use another available account."
	case "native_empty_response":
		failure.Message += " The original tool stream is closed. Start a new conversation."
	}
	return &failure
}

// Keep only bounded diagnostic tombstones, never streams, credentials, tool
// content or replayable work. A retry must not execute the same tool twice.
func (m *NativeManager) rememberFailure(s *nativeSession, err error, stopReason string) {
	var ne *NativeError
	if !errors.As(err, &ne) {
		return
	}
	failure := nativeFailure{code: ne.Code[:min(len(ne.Code), 128)], message: ne.Message[:min(len(ne.Message), 2048)], expires: time.Now().Add(nativeFailureTTL)}
	if ne.RetryAfter > 0 {
		failure.retryAt = time.Now().Add(time.Duration(ne.RetryAfter) * time.Second)
	}
	if ne.NoRetry && (ne.Code == "upstream_rate_limited" || ne.Code == "native_empty_response") {
		failure.resultStatus = ne.Status
		failure.turn = &NativeTurn{SessionID: s.id, Account: s.account, ConversationID: s.conversationID(), StopReason: stopReason}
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
	if result && f.turn != nil {
		return &NativeError{Status: f.resultStatus, Code: f.code, Message: f.message, NoRetry: true, previousTurn: f.turn, RetryAfter: max(0, int(time.Until(f.retryAt).Seconds()+0.999))}
	}
	message := "The previous native turn failed before saving a resumable point after " + f.code + ": " + f.message + ". Start a new conversation."
	if result {
		message = "The original native stream was closed after " + f.code + ": " + f.message + ". Repeating this tool result cannot restore it; start a new conversation."
	}
	return nativeError(409, "native_session_failed", message)
}

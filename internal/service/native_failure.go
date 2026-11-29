package service

import (
	"errors"
	"time"
)

const nativeFailureTTL = 15 * time.Minute

// Keep only bounded diagnostic tombstones, never streams, credentials, tool
// content or replayable work. A retry must not execute the same tool twice.
func (m *NativeManager) rememberFailure(s *nativeSession, err error) {
	var ne *NativeError
	if !errors.As(err, &ne) {
		return
	}
	failure := nativeFailure{code: ne.Code[:min(len(ne.Code), 128)], message: ne.Message[:min(len(ne.Message), 2048)], expires: time.Now().Add(nativeFailureTTL)}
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
	message := "The previous native turn failed before saving a resumable point after " + f.code + ": " + f.message + ". Start a new conversation."
	if result {
		message = "The original native stream was closed after " + f.code + ": " + f.message + ". Repeating this tool result cannot restore it; start a new conversation."
	}
	return nativeError(409, "native_session_failed", message)
}

package service

import (
	"os"
	"strconv"
	"time"
)

type nativeRecoveryPolicy struct {
	enabled         bool
	contextRecovery bool
	budget          time.Duration
	attempts        int
	quotaAttempts   int // Only for private evidence reads stopped by a confirmed quota limit.
}

func loadNativeRecoveryPolicy() nativeRecoveryPolicy {
	p := nativeRecoveryPolicy{
		enabled: true, contextRecovery: os.Getenv("NATIVE_QUOTA_CONTEXT_RECOVERY") != "false",
		budget: 8 * time.Second, attempts: 2, quotaAttempts: 4,
	}
	if os.Getenv("NATIVE_QUOTA_FORK") == "false" {
		p.enabled = false
	}
	if n, err := strconv.Atoi(os.Getenv("NATIVE_QUOTA_FORK_TIMEOUT_MS")); err == nil && n >= 250 && n <= 30000 {
		p.budget = time.Duration(n) * time.Millisecond
	}
	if n, err := strconv.Atoi(os.Getenv("NATIVE_QUOTA_FORK_ATTEMPTS")); err == nil && n >= 1 && n <= 4 {
		p.attempts, p.quotaAttempts = n, n
	}
	return p
}

func (m *NativeManager) canCheckCompleted(s *nativeSession) bool {
	return m.recoveryPolicy.enabled && s.events == nil && len(s.pending) == 0 &&
		len(s.serverPending) == 0 && !s.paused && (s.parentKnown || s.completed != nil) && s.parent != ""
}

func preserveNativeSource(backend NativeBackend) {
	if b, ok := backend.(*claudeNativeBackend); ok {
		b.deleteChat = false
	}
}

// Preserve the existing machine-readable error codes for saved failures and API clients.
func recoveryError(code, message string) *NativeError {
	return &NativeError{Status: 409, Code: "native_fork_" + code, Message: message}
}

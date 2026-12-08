package adapter

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"claude2api/internal/service"
	"github.com/gin-gonic/gin"
)

const (
	nativeRequestLimit     = 4096
	nativeRequestTTL       = 15 * time.Minute
	nativeRetryWindow      = 90 * time.Second
	nativeReplayLimit      = 1 << 20
	nativeReplayBudget     = 32 << 20
	nativePendingReplayTTL = 60 * time.Minute
)

var nativeRequests = nativeRequestRegistry{entries: make(map[nativeRequestKey]*nativeRequestEntry)}

type nativeRequestKey struct {
	owner, endpoint, explicitID string
	automatic                   [32]byte
}

type nativeRequestEntry struct {
	digest                      [32]byte
	requestID, sessionID, cause string
	causeStatus                 int
	terminal                    *service.NativeError
	replay                      []byte
	done                        chan struct{}
	expires                     time.Time // Zero while the request owns the admission.
}

type nativeRequestRegistry struct {
	mu          sync.Mutex
	entries     map[nativeRequestKey]*nativeRequestEntry
	nextSweep   time.Time
	replayBytes int
}

func (r *nativeRequestRegistry) remove(key nativeRequestKey) {
	if entry := r.entries[key]; entry != nil {
		r.replayBytes -= len(entry.replay)
		delete(r.entries, key)
	}
}

type nativeRequestAdmission struct {
	registry *nativeRequestRegistry
	key      nativeRequestKey
	entry    *nativeRequestEntry
}

func nativeAdmissionKey(c *gin.Context, raw json.RawMessage, endpoint string) (nativeRequestKey, [32]byte, error) {
	var digest [32]byte
	var key nativeRequestKey
	claudeClient := isClaudeCodeClient(c)
	keys := c.Request.Header.Values("Idempotency-Key")
	if len(keys) > 0 {
		id := strings.TrimSpace(keys[0])
		if len(keys) != 1 || id == "" || len(id) > 128 || strings.ContainsFunc(id, func(r rune) bool { return r <= ' ' || r > '~' || r == ',' }) {
			return key, digest, &service.NativeError{Status: http.StatusBadRequest, Code: "invalid_idempotency_key", Message: "Idempotency-Key must be a single value of 1 to 128 printable ASCII characters", NoRetry: true}
		}
		key.explicitID = id
	} else if !claudeClient && (endpoint != "chat/completions" || !service.IsClaudeCodeInstructions(string(raw))) {
		return key, digest, nil
	}

	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		// The normal request parser supplies the validation error.
		return nativeRequestKey{}, digest, nil
	}
	if key.explicitID == "" {
		if !claudeClient && !containsClaudeCodeSystemMessage(body["messages"]) {
			return key, digest, nil
		}
		// Claude Code can change delivery and maximum length during fallback.
		// These fields do not change the native generation.
		delete(body, "stream")
		delete(body, "stream_options")
		delete(body, "max_tokens")
		delete(body, "max_completion_tokens")
		var thinking map[string]json.RawMessage
		if json.Unmarshal(body["thinking"], &thinking) == nil && thinking["display"] != nil {
			delete(thinking, "display")
			body["thinking"], _ = json.Marshal(thinking)
		}
	}
	data, err := json.Marshal(body)
	if err != nil {
		return nativeRequestKey{}, digest, err
	}
	h := sha256.New()
	h.Write([]byte(c.GetHeader("X-Native-Session-ID")))
	h.Write([]byte{0})
	if key.explicitID == "" {
		for _, name := range []string{"X-Claude-Code-Session-ID", "X-Claude-Code-Agent-ID", "X-Session-ID"} {
			h.Write([]byte(c.GetHeader(name)))
			h.Write([]byte{0})
		}
	}
	h.Write(data)
	h.Sum(digest[:0])
	key.owner, key.endpoint = nativeOwner(c), endpoint
	if key.explicitID == "" {
		key.automatic = digest
	}
	return key, digest, nil
}

func isClaudeCodeClient(c *gin.Context) bool {
	return strings.HasPrefix(c.Request.UserAgent(), "claude-cli/") || c.GetHeader("X-Claude-Code-Session-ID") != ""
}

func containsClaudeCodeSystemMessage(raw json.RawMessage) bool {
	var messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &messages) != nil {
		return false
	}
	// The Messages-to-Chat translation can omit Claude Code's session headers.
	for _, message := range messages {
		if (message.Role == "system" || message.Role == "developer") && service.IsClaudeCodeInstructions(string(message.Content)) {
			return true
		}
	}
	return false
}

func (r *nativeRequestRegistry) admit(key nativeRequestKey, digest [32]byte, requestID string, now time.Time, lookupOnly bool) (*nativeRequestAdmission, nativeRequestEntry, error) {
	if key == (nativeRequestKey{}) {
		return nil, nativeRequestEntry{}, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !now.Before(r.nextSweep) || len(r.entries) >= nativeRequestLimit {
		for k, entry := range r.entries {
			if !entry.expires.IsZero() && !now.Before(entry.expires) {
				r.remove(k)
			}
		}
		r.nextSweep = now.Add(time.Minute)
	}
	if prior := r.entries[key]; prior != nil {
		if !prior.expires.IsZero() && !now.Before(prior.expires) {
			r.remove(key)
		} else {
			failure := &service.NativeError{
				Status: http.StatusUnprocessableEntity, NoRetry: true,
				Code: "native_request_already_processed", Message: "The original native request already ended. Inspect its result before starting new work.",
				CauseCode: prior.cause, CauseStatus: prior.causeStatus,
			}
			switch {
			case digest != prior.digest:
				failure.Code = "native_idempotency_conflict"
				failure.Message = "This Idempotency-Key already belongs to a different request."
			case prior.expires.IsZero():
				failure.Code = "native_request_in_progress"
				failure.Message = "The original native request is still running. Inspect that request before submitting again."
			case prior.terminal != nil:
				// Claude Code probes thinking compatibility on 400/422 and
				// retries with a changed body. An automatic replay depends on
				// the original generation, which has already been terminated.
				if key.explicitID == "" {
					failure.Status = http.StatusFailedDependency
				}
				failure.Message = fmt.Sprintf("Replay blocked for original request %s (%s, HTTP %d). %s", prior.requestID, prior.terminal.Code, prior.terminal.Status, prior.terminal.Message)
				failure.CauseCode, failure.CauseStatus = prior.terminal.Code, prior.terminal.Status
				failure.QuotaPhase, failure.QuotaRetryAt, failure.QuotaPaused = prior.terminal.QuotaPhase, prior.terminal.QuotaRetryAt, prior.terminal.QuotaPaused
				failure.ContinuationPaused = prior.terminal.ContinuationPaused
				failure.ContinuationPhase = prior.terminal.ContinuationPhase
				failure.RecoveryBlockedReason = prior.terminal.RecoveryBlockedReason
				failure.PreviousFailure = true
			}
			return nil, *prior, failure
		}
	}
	if lookupOnly {
		return nil, nativeRequestEntry{}, nil
	}
	if len(r.entries) >= nativeRequestLimit {
		return nil, nativeRequestEntry{}, &service.NativeError{Status: http.StatusServiceUnavailable, Code: "native_request_tracking_full", Message: "Native request tracking is temporarily full", RetryAfter: 15}
	}
	entry := &nativeRequestEntry{digest: digest, requestID: requestID, done: make(chan struct{})}
	r.entries[key] = entry
	return &nativeRequestAdmission{registry: r, key: key, entry: entry}, nativeRequestEntry{}, nil
}

func (a *nativeRequestAdmission) ready(sessionID string) {
	a.registry.mu.Lock()
	a.entry.sessionID = sessionID
	a.registry.mu.Unlock()
}

func (a *nativeRequestAdmission) finish(out service.NativeTurn, failure *service.NativeError, ran bool, now time.Time) {
	r := a.registry
	r.mu.Lock()
	defer r.mu.Unlock()
	if !a.entry.expires.IsZero() || r.entries[a.key] != a.entry {
		return
	}
	defer close(a.entry.done)
	terminalFailure := failure != nil && failure.NoRetry && (failure.IsUpstreamQuota() || failure.IsPaused())
	uncertain := failure != nil && (failure.Status == 499 || failure.Code == "native_completion_unconfirmed" || failure.Code == "native_session_failed")
	if !ran || (failure != nil && a.entry.sessionID == "" && !uncertain && !terminalFailure) {
		r.remove(a.key)
		return
	}
	if out.SessionID != "" {
		a.entry.sessionID = out.SessionID
	}
	if failure == nil && out.StopReason == "tool_use" && len(a.entry.replay) == 0 && nativeReadReplayCandidate(out) {
		copy := out
		copy.Blocks = service.PublicNativeBlocks(out.Blocks)
		if data, err := json.Marshal(copy); err == nil && len(data) <= nativeReplayLimit && r.replayBytes+len(data) <= nativeReplayBudget {
			a.entry.replay = data
			r.replayBytes += len(data)
		}
	}
	ttl := nativeRetryWindow
	if a.key.explicitID != "" || failure != nil || out.StopReason == "tool_use" {
		ttl = nativeRequestTTL
	}
	if len(a.entry.replay) > 0 {
		// A network outage may exceed 15 minutes. Keep the bounded read-only
		// response for the pending session's lifetime; every delivery still
		// verifies that its original calls have not received a receipt.
		ttl = nativePendingReplayTTL
	}
	if failure != nil {
		a.entry.cause, a.entry.causeStatus = failure.Code, failure.Status
		if terminalFailure {
			a.entry.terminal = &service.NativeError{
				Status: failure.Status, Code: failure.Code, Message: failure.Message,
				QuotaPhase: failure.QuotaPhase, QuotaRetryAt: failure.QuotaRetryAt, QuotaPaused: failure.QuotaPaused,
				ContinuationPaused: failure.ContinuationPaused, ContinuationPhase: failure.ContinuationPhase,
				RecoveryBlockedReason: failure.RecoveryBlockedReason,
			}
			if failure.CauseCode != "" {
				a.entry.terminal.Code, a.entry.terminal.Status = failure.CauseCode, failure.CauseStatus
			}
		}
	}
	a.entry.expires = now.Add(ttl)
}

func nativeReadReplayCandidate(out service.NativeTurn) bool {
	found := false
	for _, block := range out.Blocks {
		if block.Type != "tool_use" || block.WebInternal || block.ToolBlocked {
			continue
		}
		if block.Freeform || (block.Name != "Read" && block.Name != "Glob" && block.Name != "Grep") {
			return false
		}
		found = true
	}
	return found
}

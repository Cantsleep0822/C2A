package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"github.com/google/uuid"
)

// NativeManager adapts Claude.ai's long-running completion + tool_result
// exchange to separate API turns, following Clove's web protocol. Live
// connections intentionally stay in memory; a database cannot restore them.
type NativeManager struct {
	mu             sync.Mutex
	cleanup        sync.WaitGroup
	sessions       map[string]*nativeSession
	calls          map[string]string
	busy           map[string]int
	stopping       map[string]int
	maxPerAccount  int
	nextAccount    int
	cooldown       map[string]time.Time
	setupDenied    map[string]nativeSetupWindow
	quotas         *accountQuotaTracker
	accounts       func(context.Context) ([]repository.Account, error)
	accountLookup  func(context.Context, string) (*repository.Account, error)
	backend        nativeBackendFactory
	resumeBackend  func(context.Context, *repository.Account, *repository.NativeContinuation) (NativeBackend, error)
	maxSessions    int
	ttl            time.Duration
	toolTTL        time.Duration
	stop           chan struct{}
	changed        chan struct{}
	waitTimeout    time.Duration
	turnTimeout    time.Duration
	refreshModels  func(context.Context, repository.Account) bool
	lastRefresh    map[string]time.Time
	failures       map[string]nativeFailure
	recoveryPolicy nativeRecoveryPolicy
}

type nativeFailure struct {
	requestID             string
	code, message         string
	expires               time.Time
	resultStatus          int
	turn                  *NativeTurn
	causeCode             string
	causeStatus           int
	quotaPhase            string
	continuationPhase     string
	quotaRetryAt          time.Time
	quotaPaused           bool
	continuationPaused    bool
	recoveryBlockedReason string
}

type nativeSession struct {
	responseID                                string // Latest live Responses turn, protected by NativeManager.mu.
	thinking                                  ThinkingOptions
	serverPending                             map[string]bool
	webWait                                   webToolWait
	metadata                                  map[string]json.RawMessage
	paused                                    bool
	mu                                        sync.Mutex
	id, owner, account, model, parent, system string
	selected                                  *repository.Account // Fresh snapshot, released before opening a new backend.
	priorSystems                              map[[sha256.Size]byte]struct{}
	lastResultSystemBytes                     int
	tools                                     []map[string]any
	nextTools                                 *nativeToolConfig
	managed                                   map[string]ManagedNativeTool
	freeform                                  NativeTextFormats
	serverCalls                               map[string]string
	webCalls                                  map[string]bool
	webHistory                                nativeWebToolHistory
	closedBlocks                              map[int]string
	backend                                   NativeBackend
	cancel                                    context.CancelFunc
	stream                                    io.ReadCloser
	events                                    <-chan nativePacket
	pending                                   map[string]bool
	terminalToolPending                       bool
	clientWorkspace                           bool
	noTools                                   bool
	workflowReplyOnly                         bool
	permissionCheck                           bool // Immutable while the session is in the pool.
	callIDs                                   []string
	lastClientCall, lastServerCall            string
	lastReceiptID, lastReceiptRequest         string
	completed                                 *repository.NativeContinuation
	restored, parentKnown                     bool
	last                                      time.Time
	generationStarted                         time.Time
	closed                                    bool
	opening                                   bool
	reserved                                  bool
	streamContext                             context.Context
	readerDone                                <-chan struct{}
	protectCheckpoint                         bool
	receipts                                  []nativeRecoveryReceipt
	receiptBytes                              int
	receiptToolBytes                          int
	receiptsTruncated                         bool
	recoveryRequest                           json.RawMessage
	recoveryRequestOmitted                    bool
	recoveryTask                              string
	recoveryParent                            string // Last completed turn omitted by an incremental request.
	recoveryHistory                           []json.RawMessage
	quotaContextActive                        bool
	retriedRecoveryWebTool                    bool
	quotaContextReader                        *nativeQuotaContextReader
	recoveryImages                            nativeRecoveryImages
	contextToolIDs                            map[string]struct{}
	recoveryConversation                      string
	pendingCalls                              map[string]NativeBlock
	toolHistory                               nativePendingToolHistory
	quotaFailure                              *NativeError
	closedPending                             bool
	timeoutHistory                            []NativeBlock
	pendingStopInFlight                       bool
	nextPendingProbe                          time.Time
	toolCorrections                           int
}
type nativePacket struct {
	event nativeWireEvent
	err   error
	size  int
}

type nativeBackendFactory func(ctx context.Context, account *repository.Account, request NativeRequest) (NativeBackend, error)

func newNativeManager() *NativeManager {
	m := &NativeManager{sessions: map[string]*nativeSession{}, calls: map[string]string{}, busy: map[string]int{}, maxPerAccount: 4, cooldown: map[string]time.Time{}, accounts: repository.LoadAccountsContext, accountLookup: AccountByEmailContext, maxSessions: 32, ttl: 5 * time.Minute, stop: make(chan struct{}), changed: make(chan struct{}), waitTimeout: 3 * time.Second}
	m.backend = m.newNativeBackend
	m.stopping = map[string]int{}
	m.resumeBackend = resumeNativeBackend
	m.turnTimeout = 20 * time.Minute
	m.toolTTL = 60 * time.Minute
	m.quotas = newAccountQuotaTracker()
	m.cleanup.Go(func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		lastRecoveryPrune := time.Now()
		for {
			select {
			case <-m.stop:
				return
			case now := <-ticker.C:
				m.expire(now)
				m.pruneSetupDenials(now)
				if now.Sub(lastRecoveryPrune) >= time.Hour {
					_ = repository.PruneNativeRecoveries(context.Background())
					lastRecoveryPrune = now
				}
			}
		}
	})
	return m
}

var nativeManagerMu sync.Mutex
var defaultNativeManager *NativeManager
var errNativeTurnDeadline = errors.New("native turn deadline exceeded")

const NativeTerminalToolWait = 45 * time.Second

// Auto Mode can spend a full minute reviewing an agent's report before its
// real receipt arrives. This only affects cleanup of idle terminal calls.
func TerminalReceiptWait(name string) time.Duration {
	if name == "SubagentHandback" {
		return 75 * time.Second
	}
	return NativeTerminalToolWait
}

func DefaultNativeManager() *NativeManager {
	nativeManagerMu.Lock()
	defer nativeManagerMu.Unlock()
	if defaultNativeManager == nil {
		defaultNativeManager = newNativeManager()
		defaultNativeManager.refreshModels = refreshNativeModels
		defaultNativeManager.quotas = accountQuotas
		defaultNativeManager.recoveryPolicy = loadNativeRecoveryPolicy()
	}
	return defaultNativeManager
}
func CloseNativeSessions() {
	nativeManagerMu.Lock()
	m := defaultNativeManager
	defaultNativeManager = nil
	nativeManagerMu.Unlock()
	if m != nil {
		m.Close()
	}
}

func (m *NativeManager) Close() {
	m.mu.Lock()
	select {
	case <-m.stop:
	default:
		close(m.stop)
	}
	sessions := make([]*nativeSession, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.mu.Unlock()
	for _, s := range sessions {
		s.mu.Lock()
		m.drop(s)
		s.mu.Unlock()
	}
	// The process must not exit before bounded upstream stop requests finish.
	m.cleanup.Wait()
}

func (m *NativeManager) expire(now time.Time) {
	m.mu.Lock()
	for key, failure := range m.failures {
		if !now.Before(failure.expires) {
			delete(m.failures, key)
		}
	}
	sessions := make([]*nativeSession, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.mu.Unlock()
	for _, s := range sessions {
		if s.mu.TryLock() {
			if s.closed {
				s.mu.Unlock()
				continue
			}
			dead := s.streamContext != nil && s.events != nil && s.streamContext.Err() != nil
			quota := s.quotaFailure
			select {
			case <-s.readerDone:
				if len(s.pending) > 0 {
					dead = true
					_, quota = closedStreamQuota(s.events)
				}
			default:
			}
			idle := now.Sub(s.last)
			m.stopStalePending(s, now)
			terminal := s.terminalToolPending && idle >= TerminalReceiptWait(s.pendingCalls[s.lastClientCall].Name)
			ttl := m.ttl
			if len(s.pending) > 0 || s.paused {
				ttl = m.toolTTL
			}
			if idle > ttl || dead || terminal {
				code, message := "native_session_expired", "Native session exceeded its idle timeout"
				if dead {
					code, message = "native_stream_closed", "Upstream connection closed while waiting for tool results"
				} else if terminal {
					code, message = "native_terminal_tool_expired", "Claude Code's terminal handoff received no tool result at the gateway"
				}
				if quota != nil {
					quota.QuotaPhase = nativeQuotaAwaitingToolResult
					m.cooldownAfter(s, quota)
					if m.recoveryPolicy.enabled && idle <= ttl && !terminal {
						preserveNativeSource(s.backend)
						s.quotaFailure = quota
						s.closeStream()
						m.releaseCompletion(s)
						s.mu.Unlock()
						continue
					}
					m.queueQuotaRecovery(s, quota)
					m.rememberFailure(s, pauseNativeQuota(quota), nativeQuotaPausedStop, "")
					s.closeStream()
				} else if _, canRead := s.backend.(nativeSnapshotReader); dead && canRead && len(s.pending) > 0 &&
					m.recoveryPolicy.enabled && m.recoveryPolicy.contextRecovery && idle <= ttl && !terminal {
					// Keep the pending identity until the real local result arrives.
					// Read-only verification then distinguishes an upstream timeout
					// from cancellation; never submit to this closed receiver.
					preserveNativeSource(s.backend)
					s.closedPending = true
					s.closeStream()
					m.releaseCompletion(s)
					s.mu.Unlock()
					continue
				} else if s.events != nil || s.paused || s.closedPending {
					m.rememberFailure(s, nativeError(409, code, message), "", "")
					if code == "native_terminal_tool_expired" {
						slog.Info("[native] terminal tool receipt wait expired", "session", s.id, "wait_ms", idle.Milliseconds())
					}
				}
				m.drop(s)
			}
			s.mu.Unlock()
		}
	}
}

// Once readerDone is closed there can still be terminal events queued while
// the client was running a tool. Keep the upstream diagnosis before eviction.
func closedStreamQuota(events <-chan nativePacket) (string, *NativeError) {
	for packet := range events {
		event := packet.event
		switch event.Type {
		case "message_delta", "message_stop":
			reason := event.stopReason()
			if limit := nativeStopError(reason); limit != nil {
				limit.quotaHints, limit.quotaUsage = event.quotaHints, event.quotaUsage
				limit.limitEvidence = event.limitEvidence
				return reason, limit
			}
		case "error":
			if ne, ok := nativeStreamError(event.Error.Type).(*NativeError); ok && ne.Code == "upstream_rate_limited" {
				ne.quotaHints, ne.quotaUsage, ne.throttleKind = event.quotaHints, event.quotaUsage, event.throttleKind
				ne.limitEvidence = event.limitEvidence
				ne.limitStage, ne.upstreamLabel = "stream_error", protocolLabel(event.Error.Type)
				return "", ne
			}
		}
	}
	return "", nil
}

func (m *NativeManager) drop(s *nativeSession) {
	if s.closed {
		return
	}
	s.closed = true
	active := s.events != nil || s.opening
	s.closeStream()
	m.mu.Lock()
	delete(m.sessions, s.id)
	m.retireBackendLocked(s, active)
	for _, id := range s.callIDs {
		delete(m.calls, s.owner+"\x00"+id)
	}
	m.notifyCapacity()
	m.mu.Unlock()
}

type nativeCompletionAborter interface {
	Abort(context.Context) error
}

// Called with m.mu and s.mu held. Detach the reservation from the session,
// which may immediately adopt a new backend. A scoped stop still occupies a
// slot until its bounded request finishes. Chat deletion never holds a slot.
func (m *NativeManager) retireBackendLocked(s *nativeSession, active bool) {
	backend, account, sessionID := s.backend, s.account, s.id
	aborter, canAbort := backend.(nativeCompletionAborter)
	if web, ok := backend.(*claudeNativeBackend); ok && web.completionID == "" {
		active = false // Rejected before generation or already stopped.
	}
	stopping := active && canAbort
	hold := stopping && s.reserved
	if hold {
		if m.stopping == nil {
			m.stopping = make(map[string]int)
		}
		m.stopping[account]++
	} else if s.reserved {
		m.freeSlotLocked(account)
	}
	s.reserved = false
	if backend == nil {
		return
	}
	m.cleanup.Add(1)
	go func() {
		defer m.cleanup.Done()
		if stopping {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := aborter.Abort(ctx)
			cancel()
			if hold {
				m.mu.Lock()
				m.stopping[account]--
				if m.stopping[account] == 0 {
					delete(m.stopping, account)
				}
				m.freeSlotLocked(account)
				m.notifyCapacity()
				m.mu.Unlock()
			}
			if err != nil {
				slog.Warn("[native] upstream stop could not be confirmed", "session", sessionID)
			}
		}
		backend.Close()
	}()
}

func (m *NativeManager) freeSlotLocked(account string) {
	m.busy[account]--
	if m.busy[account] == 0 {
		delete(m.busy, account)
	}
}

// Under pressure, let a pending stop complete before spending the last
// slot on a new generation. Existing receivers never wait on this gate.
func (m *NativeManager) atCapacity(account string) bool {
	n := m.busy[account]
	return n >= m.maxPerAccount || n+1 == m.maxPerAccount && m.stopping[account] > 0
}

func (s *nativeSession) conversationID() string {
	if backend, ok := s.backend.(interface{ ConversationID() string }); ok {
		return backend.ConversationID()
	}
	return ""
}

func (s *nativeSession) closeStream() {
	s.recoveryImages = nil
	if s.cancel != nil {
		s.cancel()
	}
	if s.stream != nil {
		s.stream.Close()
	}
	s.stream, s.events, s.cancel, s.streamContext, s.readerDone = nil, nil, nil, nil, nil
}

func (m *NativeManager) releaseCompletion(s *nativeSession) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.reserved {
		m.freeSlotLocked(s.account)
		s.reserved = false
		m.notifyCapacity()
	}
}

// Called with m.mu held. Waiters sleep without polling Turso or holding a lock.
func (m *NativeManager) notifyCapacity() {
	close(m.changed)
	m.changed = make(chan struct{})
}

// locate returns a locked session. A new session must be locked before it is
// published so a status read cannot strand its reserved completion slot.
func (m *NativeManager) locate(ctx context.Context, r NativeRequest) (*nativeSession, error) {
	// Database access must not hold the global session lock: tool continuations
	// and cancellation must remain available while Turso is slow.
	var accounts []repository.Account
	newSession := r.PreviousResponseID == "" && r.ResumeID == "" && r.HistoryID == "" && len(r.Results) == 0 && !r.HasToolHistory
	if newSession {
		var err error
		accounts, err = m.accounts(ctx)
		if err != nil {
			return nil, &NativeError{Status: 503, Code: "native_database_unavailable", Message: "Cannot read account database; check Turso connectivity and credentials", RetryAfter: 5}
		}
		accounts, err = m.refreshMissingModels(ctx, accounts, r.Model)
		if err != nil {
			return nil, err
		}
		for _, account := range accounts {
			m.quotas.hydrate(account)
		}
	}
	waited := false
	timer := time.NewTimer(m.waitTimeout)
	defer timer.Stop()
	for {
		if ctx.Err() != nil {
			return nil, nativeError(499, "request_cancelled", "Request cancelled while waiting for an account")
		}
		m.expire(time.Now())
		if newSession {
			m.reclaimIdleCapacity()
		}
		m.mu.Lock()
		changed := m.changed
		m.mu.Unlock()
		s, err := m.tryLocate(r, accounts)
		if waited && s != nil && newSession {
			// Refresh only the winner after waiting, not every woken contender.
			a, checkErr := m.accountLookup(ctx, s.account)
			if checkErr != nil || !AccountUsable(a) || !AccountSupportsModel(a, r.Model) {
				m.drop(s)
				s.mu.Unlock()
				if checkErr != nil {
					return nil, nativeError(503, "native_database_unavailable", "Cannot verify account after waiting for capacity")
				}
				return nil, nativeError(409, "account_unavailable", "Selected account is no longer available")
			}
			s.selected = a
			m.quotas.hydrate(*a)
		}
		var ne *NativeError
		if errors.As(err, &ne) && ne.Code == "native_session_lost" {
			if restored, restoreErr := m.restoreCompleted(ctx, r); restored != nil || restoreErr != nil {
				s, err = restored, restoreErr
			}
		}
		if !errors.As(err, &ne) || (ne.Code != "native_accounts_busy" && ne.Code != "native_capacity") || m.waitTimeout <= 0 {
			return s, err
		}
		select {
		case <-ctx.Done():
			return nil, nativeError(499, "request_cancelled", "Request cancelled while waiting for an account")
		case <-m.stop:
			return nil, nativeError(503, "native_manager_closed", "Service is shutting down")
		case <-timer.C:
			return nil, err
		case <-changed:
			waited = true
		}
	}
}

func (m *NativeManager) tryLocate(r NativeRequest, accounts []repository.Account) (*nativeSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	select {
	case <-m.stop:
		return nil, nativeError(503, "native_manager_closed", "Service is shutting down")
	default:
	}
	id := r.ResumeID
	// Validate and lock under the same manager lock. A response ID names
	// exactly one completed turn, never whatever happens to be current later.
	if r.PreviousResponseID != "" {
		var linked string
		for _, session := range m.sessions {
			if session.owner == r.Owner && session.responseID == r.PreviousResponseID {
				linked = session.id
				break
			}
		}
		if linked == "" || id != "" && linked != id {
			return nil, &NativeError{Status: 404, Code: "previous_response_not_found", NoRetry: true, Message: "Response is unavailable or no longer the latest turn of a live session"}
		}
		id = linked
	}
	if id == "" && len(r.Results) == 0 && r.HistoryID != "" {
		id = m.calls[r.Owner+"\x00"+r.HistoryID]
		if id == "" {
			if failure := m.previousFailure(r.Owner, "call", r.HistoryID, false); failure != nil {
				return nil, failure
			}
			return nil, nativeError(409, "native_session_lost", "No retained native conversation matches this tool history; start a new conversation")
		}
	}
	for _, result := range r.Results {
		found := m.calls[r.Owner+"\x00"+result.ID]
		if found == "" {
			if failure := m.previousFailure(r.Owner, "call", result.ID, true); failure != nil {
				return nil, failure
			}
		}
		if found == "" || (id != "" && id != found) {
			return nil, nativeError(409, "native_session_lost", "Tool call is unknown, expired, or belongs to another session; start a new conversation")
		}
		id = found
	}
	if id != "" {
		s := m.sessions[id]
		if s == nil || s.owner != r.Owner {
			if failure := m.previousFailure(r.Owner, "session", id, len(r.Results) > 0); failure != nil {
				return nil, failure
			}
			return nil, nativeError(409, "native_session_lost", "Native session is unavailable; start a new conversation")
		}
		return lockNativeSession(s)
	}
	if r.HasToolHistory {
		return nil, nativeError(409, "native_session_lost", "Tool history cannot be replayed as text; send X-Native-Session-ID to continue the original conversation")
	}
	if len(m.sessions) >= m.maxSessions {
		return nil, &NativeError{Status: 429, Code: "native_capacity", Message: "Native session capacity reached; retry after existing sessions finish", RetryAfter: 2}
	}
	chosen, err := m.chooseAccount(accounts, r.Model, time.Now(), nativeAccountUse{create: true, extended: r.Thinking.Explicit, review: r.PermissionCheck})
	if err != nil {
		return nil, err
	}
	s := &nativeSession{id: "ns_" + strings.ReplaceAll(uuid.NewString(), "-", ""), owner: r.Owner, account: chosen.Email, selected: chosen, model: r.Model, system: r.System, tools: r.Tools, managed: r.Managed, freeform: r.Freeform, serverCalls: map[string]string{}, pending: map[string]bool{}, last: time.Now()}
	s.permissionCheck = r.PermissionCheck
	s.mu.Lock()
	m.sessions[s.id] = s
	m.busy[chosen.Email]++
	s.reserved = true
	return s, nil
}

func lockNativeSession(s *nativeSession) (*nativeSession, error) {
	if !s.mu.TryLock() {
		return nil, nativeError(409, "native_session_busy", "Another request is already consuming this session")
	}
	return s, nil
}

// Caller holds s.mu. The dashboard counts exactly the same idle sessions
// that the manager can release to make room for a new conversation.
func (s *nativeSession) reclaimable() bool {
	return !s.closed && !s.reserved && !s.paused && s.events == nil && len(s.pending) == 0
}

// Idle completed conversations are resumable until expiry or capacity pressure.
// Never evict a running request, pause_turn or a pending tool-result stream.
func (m *NativeManager) reclaimIdleCapacity() {
	m.mu.Lock()
	if len(m.sessions) < m.maxSessions {
		m.mu.Unlock()
		return
	}
	sessions := make([]*nativeSession, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.mu.Unlock()
	var oldest *nativeSession
	var oldestTime time.Time
	for _, s := range sessions {
		if !s.mu.TryLock() {
			continue
		}
		if s.reclaimable() && (oldest == nil || s.last.Before(oldestTime)) {
			oldest, oldestTime = s, s.last
		}
		s.mu.Unlock()
	}
	if oldest != nil && oldest.mu.TryLock() {
		if oldest.reclaimable() {
			m.drop(oldest)
		}
		oldest.mu.Unlock()
	}
}

// Run serializes each session. Each custom tool is yielded as soon as its
// structured block completes, like Clove. Parallel results not issued by this
// session are rejected before any upstream write.
func (m *NativeManager) Run(ctx context.Context, r NativeRequest, emit func(NativeEvent)) (out NativeTurn, err error) {
	r.Model = CanonicalModel(r.Model)
	retries := config.Get().RetryCount
	if retries > 8 {
		retries = 8
	}
	var previousOut NativeTurn
	var previousErr error
	var upstreamQuotaObserved bool
	for attempt := 0; ; attempt++ {
		visible := false
		forward := func(e NativeEvent) {
			if e.Type != "ready" && e.Type != "metadata" && e.Type != "handoff_progress" {
				visible = true
			}
			if emit != nil {
				emit(e)
			}
		}
		out, err = m.runOnce(ctx, r, forward)
		upstreamQuotaObserved = upstreamQuotaObserved || out.UpstreamQuotaObserved
		out.UpstreamQuotaObserved = upstreamQuotaObserved
		var unavailable *NativeError
		if previousErr != nil && errors.As(err, &unavailable) && (unavailable.Code == "native_accounts_busy" || unavailable.Code == "native_accounts_cooling_down" || unavailable.Code == "native_quota_exceeded" || unavailable.Code == "native_account_setup_denied") {
			return previousOut, previousErr
		}
		if err == nil || out.generationStarted || out.toolResultAccepted || out.managedToolRan || visible || len(out.Blocks) > 0 ||
			r.PreviousResponseID != "" || r.ResumeID != "" || r.HistoryID != "" || len(r.Results) > 0 || r.HasToolHistory || r.Continue || ctx.Err() != nil {
			return out, err
		}
		var ne *NativeError
		if !errors.As(err, &ne) {
			return out, err
		}
		retryLimit := retries
		if ne.setupDenial != "" {
			r.Observe.record(NativeObservation{Stage: "account_setup_denied", Attempt: attempt + 1, Phase: string(ne.setupDenial), Status: ne.Status, Reason: ne.setupAccountCheck, UpstreamError: ne.upstreamLabel})
			return out, err
		}
		if ne.NoRetry || ne.unscopedThrottle(r.Model) || (ne.Code != "upstream_connection_error" && ne.Code != "upstream_rate_limited" && ne.Code != "upstream_overloaded" && ne.Code != "native_account_rate_limited") {
			return out, err
		}
		if ne.QuotaPhase == nativeQuotaBeforeGeneration || ne.Code == "native_account_rate_limited" {
			// A confirmed first-turn quota rejection can try the next account
			// even when general retries are disabled.
			retryLimit = max(retries, m.recoveryPolicy.attempts, 1)
		}
		if attempt >= retryLimit {
			return out, err
		}
		previousOut, previousErr = out, err
	}
}

func (m *NativeManager) runOnce(ctx context.Context, r NativeRequest, emit func(NativeEvent)) (out NativeTurn, err error) {
	// Bound each API turn, not the entire completion + tool execution loop.
	// An upstream connection must survive successful tool yields and renewals.
	if m.turnTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, m.turnTimeout, errNativeTurnDeadline)
		defer cancel()
	}
	defer func() {
		err = nativeContextError(ctx, err)
	}()
	s, err := m.locate(ctx, r)
	if err != nil {
		var ne *NativeError
		if errors.As(err, &ne) && ne.previousTurn != nil {
			out = *ne.previousTurn
		}
		return out, err
	}
	defer s.mu.Unlock()
	defer func() {
		if err != nil {
			return
		}
		out.ResponseID, out.PreviousResponseID = r.ResponseID, r.PreviousResponseID
		m.mu.Lock()
		s.responseID = ""
		if !s.closed && !r.NoResponseLink && (s.parentKnown || len(s.pending) != 0) {
			s.responseID = r.ResponseID
		}
		m.mu.Unlock()
	}()
	// New sessions reserve a slot before validation. Invalid container/continue
	// requests must release it even when no backend has been opened yet.
	defer func() {
		if err != nil && s.backend == nil && s.completed == nil {
			m.drop(s)
		}
	}()
	out.SessionID = s.id
	out.Account = s.account
	out.NoModelUsage = true // Local validation and backend setup have not submitted model input.
	defer func() { out.ConversationID = s.conversationID() }()
	if s.closed {
		return out, nativeError(409, "native_session_lost", "Native session expired")
	}
	if r.Model != s.model {
		return out, nativeError(409, "native_session_mismatch", "Cannot change model inside a native session")
	}
	// Recheck local access before a retained conversation can accept another turn
	// or tool result. New connections already perform this check when opened.
	var retainedAccount *repository.Account
	if s.backend != nil || s.restored {
		account, checkErr := m.accountLookup(ctx, s.account)
		if checkErr != nil {
			return out, nativeError(503, "native_database_unavailable", "Cannot verify account access")
		}
		if !AccountUsable(account) || account.Email != s.account {
			return out, nativeError(409, "account_unavailable", "The account is no longer available")
		}
		if web, ok := s.backend.(*claudeNativeBackend); ok && !web.matchesAccount(account) {
			m.drop(s)
			return out, nativeError(409, "account_unavailable", "The account credentials or organization changed. Start a new session")
		}
		retainedAccount = account
		// The existing access check also sees usage saved by another worker
		// or before a restart. Never move a live tool receiver to a new owner.
		if s.events == nil && len(r.Results) == 0 {
			m.quotas.hydrate(*account)
		}
	}
	inFlight := s.events != nil || s.quotaFailure != nil || s.closedPending
	if inFlight && r.Thinking.EffortField != "" && r.Thinking.UpstreamEffort() != s.thinking.UpstreamEffort() {
		return out, nativeError(409, "native_thinking_in_progress", "Cannot change effort while the existing upstream completion is waiting for tool results; change it on the next user turn")
	}
	if r.Continue && !s.paused {
		return out, nativeError(409, "native_not_paused", "Only pause_turn responses can be continued without a new user message")
	}
	if r.ContainerID != "" {
		var container struct{ ID string }
		_ = json.Unmarshal(s.metadata["container"], &container)
		if s.restored && s.completed != nil {
			container.ID = s.completed.ContainerID
		}
		if container.ID != r.ContainerID {
			return out, nativeError(409, "native_container_mismatch", "Container must belong to the original native session")
		}
	}
	toolsProvided := r.ToolsProvided || r.Tools != nil
	if (inFlight || r.Continue) && !r.ClaudeCode && IsClaudeCodeInstructions(s.system) {
		// A proxy may omit the CLI headers and the original identity on a
		// minimal receipt. Bind only whole reminder frames to this result.
		system := NativeSystemInstructions(r.System, true)
		if r.System != "" && system == "" {
			r.SystemProvided = false
		}
		r.ClaudeCode = true
		r.System, r.ResultSystem = system, ClaudeCodeSystemUpdate(NativeSystemInstructions(r.ResultSystem, true))
		if len(r.Results) != 0 && r.ResultContext == "" {
			if ClaudeCodeReminderOnly(r.ResultInline) {
				r.ResultContext, r.ResultInline = ClaudeCodeReminderContext(r.ResultInline), ""
			}
			if r.ResultInline == "" && ClaudeCodeReminderOnly(r.ResultFollowup) {
				r.ResultContext = joinNativeText(r.ResultContext, ClaudeCodeReminderContext(r.ResultFollowup))
				r.ResultFollowup = ""
			}
			r.ResultClientContext = r.ResultContext != ""
		}
	}
	systemProvided := r.SystemProvided || r.System != ""
	if s.restored && ((s.completed.HasTools && !toolsProvided) || (s.completed.HasSystem && !systemProvided)) {
		return out, nativeError(400, "native_resume_configuration_required", "Resend the tools and system instructions when reopening this retained conversation")
	}
	if (inFlight || r.Continue) && toolsProvided {
		if !compatibleNativeTools(s.tools, r.Tools) {
			return out, nativeError(409, "native_session_mismatch", "Cannot remove or change an active tool schema while the upstream completion is waiting; return results with the existing tools, then change tools on the next user turn")
		}
		for name, tool := range s.managed {
			if r.Managed[name] == nil || tool.Identity() != r.Managed[name].Identity() {
				return out, nativeError(409, "native_session_mismatch", "Cannot change an active remote MCP connection while the upstream completion is waiting")
			}
		}
		for _, tool := range s.tools {
			name, _ := tool["name"].(string)
			if (s.managed[name] == nil) != (r.Managed[name] == nil) || !sameNativeTextTool(s.freeform, r.Freeform, name) {
				return out, nativeError(409, "native_session_mismatch", "Cannot change an active tool executor while the upstream completion is waiting")
			}
		}
	}
	if (inFlight || r.Continue) && systemProvided && !s.acceptsSystem(r.System) {
		return out, nativeError(409, "native_session_mismatch", "Earlier system instructions changed during an open completion. Keep them and append new text after the current tool result, or change them on the next user turn")
	}
	if len(s.pending) > 0 {
		seen := map[string]bool{}
		for _, result := range r.Results {
			if !s.pending[result.ID] {
				return out, s.staleResult(r, result.ID)
			}
			if seen[result.ID] {
				return out, nativeError(409, "native_result_mismatch", "Unexpected or duplicate tool result")
			}
			seen[result.ID] = true
		}
		if len(seen) != len(s.pending) {
			return out, nativeError(409, "native_result_required", "Return every pending tool result before continuing")
		}
	} else if len(r.Results) > 0 {
		return out, s.staleResult(r, r.Results[0].ID)
	}
	if r.ResultSystem != "" && s.hasAppliedResultSystem(r.System, r.ResultSystem) {
		r.ResultSystem = ""
	}
	if r.ResultSystem != "" && len(s.system)+len(r.ResultSystem)+2 > MaxNativeRequestBytes {
		return out, nativeError(http.StatusRequestEntityTooLarge, "native_system_too_large", "Combined system instructions exceed the native request size limit")
	}
	if s.events == nil && s.quotaFailure == nil && !s.closedPending && r.Text == "" && len(r.Images) == 0 && !r.Continue {
		return out, nativeError(400, "invalid_request_error", "A user message is required")
	}
	var followupAborter nativeCompletionAborter
	followup := r.ResultInline
	terminalFollowup := s.terminalToolPending && len(r.Results) == 1 && !r.Results[0].IsError
	if r.ResultFollowup != "" && (terminalFollowup || r.SeparateUserTurn) {
		var ok bool
		followupAborter, ok = s.backend.(nativeCompletionAborter)
		if !ok || !s.parentKnown {
			return out, nativeProtocolError("missing completion identity for independent user follow-up")
		}
		if r.SeparateUserTurn && (s.events == nil || s.closedPending || s.quotaFailure != nil ||
			len(r.Results) == 0 || len(s.serverPending) != 0 || s.parent == "") {
			return out, &NativeError{Status: 424, Code: "native_user_turn_unavailable", NoRetry: true,
				Message: "Cannot confirm an active tool turn for this user message. Neither the receipt nor the message was submitted."}
		}
	} else {
		followup = joinNativeText(r.ResultInline, r.ResultFollowup)
	}
	submissionAttempted := false
	readingTurn := false
	keepExistingParent := false
	if m.recoveryPolicy.enabled {
		s.recoveryRequestOmitted = len(r.OriginalRequest) > nativeRecoveryRequestLimit
		if !s.recoveryRequestOmitted {
			s.recoveryRequest = r.OriginalRequest
		} else {
			s.recoveryRequest = nil
		}
	}
	defer func() {
		s.last = time.Now()
		if err != nil {
			var ne *NativeError
			quotaAfterStart := false
			if errors.As(err, &ne) && ne.IsUpstreamQuota() && !ne.IsPaused() {
				out.UpstreamQuotaObserved = true
				if ne.QuotaPhase == "" {
					switch {
					case out.toolResultAccepted:
						ne.QuotaPhase = nativeQuotaAfterToolResult
						ne.Message += "; the upstream already accepted this tool result"
					case submissionAttempted || out.managedToolRan:
						ne.QuotaPhase = nativeQuotaToolResultUnconfirmed
					case len(s.pending) > 0:
						ne.QuotaPhase = nativeQuotaAwaitingToolResult
					case readingTurn || out.generationStarted || len(out.Blocks) > 0 || (s.events != nil && s.parentKnown):
						ne.QuotaPhase = nativeQuotaDuringGeneration
					default:
						ne.QuotaPhase = nativeQuotaBeforeGeneration
					}
				}
				quotaAfterStart = ne.QuotaPhase != nativeQuotaBeforeGeneration
				if quotaAfterStart {
					ne.NoRetry = true
				}
			}
			err = nativeContextError(ctx, err)
			errors.As(err, &ne)
			if ne != nil && ne.Code == nativeStopUnconfirmed {
				// message_stop closed every receiver. Keep the parent available
				// for an independent follow-up under the usual retention policy.
				m.finishNativeTurn(ctx, s, r.CloseAfterTurn)
				return
			}
			if ne != nil && (ne.Code == "native_account_capacity" || ne.Code == "native_account_rate_limited") {
				if s.protectCheckpoint {
					s.closeStream()
					s.opening = false
					if s.completed == nil {
						m.saveCompleted(ctx, s)
					}
				}
				m.releaseCompletion(s)
				return
			}
			// Update account eligibility using the actual upstream error before
			// converting an unrecoverable receipt into a client/session error.
			if ne != nil && (ctx.Err() == nil || quotaAfterStart) && ne.QuotaRetryAt.IsZero() {
				m.cooldownAfter(s, ne)
			}
			if ne != nil && ne.IsUpstreamQuota() && !ne.IsPaused() {
				m.reportLimit(s, ne, r.Observe)
			}
			if ne != nil && ne.Code == "native_output_exhausted" {
				ne.ContinuationPhase = nativeContinuationOutputLimit
				r.Observe.record(NativeObservation{Stage: "output_limit_observed"})
				preserveNativeSource(s.backend)
				if !r.CloseAfterTurn {
					var resumed bool
					out, resumed = m.recoverQuotaContext(ctx, s, out, ne, emit, r)
					if resumed {
						err = nil
						m.finishNativeTurn(ctx, s, false)
						return
					}
				} else {
					blockQuotaContext(ne, r.Observe, "close_after_turn")
				}
				m.retainQuotaRecovery(s, s.id, ne, out.Blocks...)
				err, out.StopReason = pauseNativeContinuation(ne), nativeContinuationPausedStop
			} else if quotaAfterStart {
				preserveNativeSource(s.backend)
				if !r.CloseAfterTurn {
					var resumed bool
					out, resumed = m.recoverQuotaContext(ctx, s, out, ne, emit, r)
					if resumed {
						err = nil
						m.finishNativeTurn(ctx, s, false)
						return
					}
				} else {
					blockQuotaContext(ne, r.Observe, "close_after_turn")
				}
				m.retainQuotaRecovery(s, s.id, ne, out.Blocks...)
				err, out.StopReason = pauseNativeQuota(ne), nativeQuotaPausedStop
			} else if ne != nil && (readingTurn || submissionAttempted) && (ne.Code == nativeRecoveryWebToolBlocked ||
				s.quotaContextActive && (ne.Code == "native_fork_tool_replay_blocked" || ne.Code == "native_fork_tool_history_unavailable" || ne.Code == "native_protocol_error")) {
				failure := *ne
				failure.ContinuationPhase = nativeQuotaDuringGeneration
				if out.toolResultAccepted {
					failure.ContinuationPhase = nativeQuotaAfterToolResult
				} else if submissionAttempted {
					failure.ContinuationPhase = nativeQuotaToolResultUnconfirmed
				}
				if ne.Code == nativeRecoveryWebToolBlocked && (!m.recoveryPolicy.enabled || !m.recoveryPolicy.contextRecovery || s.retriedRecoveryWebTool || r.CloseAfterTurn) {
					// Stop before diagnostic persistence, independent of whether
					// the operator has enabled automatic continuation.
					reason := "recovery_disabled"
					if r.CloseAfterTurn {
						reason = "close_after_turn"
					}
					if s.retriedRecoveryWebTool {
						reason = "web_tool_retry_exhausted"
					}
					if !s.stopBlockedWebTool(ctx) {
						reason = "source_stop_unconfirmed"
					}
					blockQuotaContext(&failure, r.Observe, reason)
				} else if ne.Code == nativeRecoveryWebToolBlocked {
					if reason := s.prepareRecoveryAfterBlockedWebTool(ctx, out, r.Observe); reason == "" {
						failure.ContinuationPhase = nativeContinuationWebTool
						original := out
						original.Blocks = original.Blocks[:len(original.Blocks)-1]
						resumed, ok := m.resumeAfterBlockedWebTool(ctx, s, original, &failure, emit, r)
						if ok {
							out, err = resumed, nil
							m.finishNativeTurn(ctx, s, false)
							return
						}
						out.HandoffAttempts, out.HandoffMs = resumed.HandoffAttempts, resumed.HandoffMs
						out.UpstreamQuotaObserved = resumed.UpstreamQuotaObserved
					} else {
						blockQuotaContext(&failure, r.Observe, reason)
					}
				}
				m.retainQuotaRecovery(s, s.id, &failure, out.Blocks...)
				err, out.StopReason = pauseNativeContinuation(&failure), nativeContinuationPausedStop
			} else if ne != nil && (submissionAttempted || out.managedToolRan) {
				// A failed request can still have delivered the receipt or run a tool.
				// A retry must not repeat that side effect.
				failure := pauseNativeToolResult(ne)
				err, out.StopReason = failure, "tool_result_paused"
				preserveNativeSource(s.backend)
				m.retainQuotaRecovery(s, s.id, failure, out.Blocks...)
			}
			if s.completed != nil || (keepExistingParent && s.parentKnown && s.backend != nil) {
				m.releaseCompletion(s)
				return
			}
			if s.protectCheckpoint && !submissionAttempted && !out.managedToolRan && len(s.pending) == 0 {
				s.closeStream()
				s.opening = false
				m.releaseCompletion(s)
				m.saveCompleted(ctx, s)
				return
			}
			m.rememberFailure(s, err, out.StopReason, r.RequestID)
			m.drop(s)
		} else {
			m.finishNativeTurn(ctx, s, r.CloseAfterTurn)
		}
	}()
	// Only a finished branch can be checked before a new generation. Pending
	// receipts still belong to their actual live completion.
	var quotaBeforeOpen *NativeError
	if s.events == nil && len(r.Results) == 0 {
		if limit := m.quotas.effectiveLimit(repository.Account{Email: s.account}, s.model, time.Now()); !limit.Until.IsZero() {
			e := quotaError(limit)
			if !limit.Temporary && m.canCheckCompleted(s) && !nativeHasContainer(s.metadata["container"]) && !r.Continue {
				quotaBeforeOpen = e
			} else {
				return out, e
			}
		}
	}
	if !s.reserved && quotaBeforeOpen == nil && !s.closedPending {
		m.mu.Lock()
		if m.atCapacity(s.account) {
			m.mu.Unlock()
			// Capacity is transient; do not destroy the saved conversation.
			return out, &NativeError{Status: 429, Code: "native_account_capacity", Message: "Account completion slots are busy; retry shortly", RetryAfter: 2}
		}
		m.busy[s.account]++
		s.reserved = true
		m.mu.Unlock()
	}
	newBackend := s.backend == nil && !s.restored
	if s.backend == nil && quotaBeforeOpen == nil {
		if s.restored {
			s.backend, err = m.resumeBackend(ctx, retainedAccount, s.completed)
		} else {
			selected := s.selected
			s.selected = nil
			s.backend, err = m.backend(ctx, selected, r)
		}
		if err != nil {
			keepExistingParent = true
			return out, err
		}
	}
	// Warm-up/conversation creation can take seconds. Another in-flight stream
	// may exhaust this account meanwhile, so check again before generation.
	if quotaBeforeOpen == nil && s.events == nil && len(r.Results) == 0 {
		if limit := m.quotas.effectiveLimit(repository.Account{Email: s.account}, s.model, time.Now()); !limit.Until.IsZero() {
			e := quotaError(limit)
			if !limit.Temporary && m.canCheckCompleted(s) && !nativeHasContainer(s.metadata["container"]) && !r.Continue {
				quotaBeforeOpen = e
			} else if newBackend {
				m.drop(s)
				return out, e
			} else {
				m.releaseCompletion(s)
				return out, e
			}
		}
	}
	// The account preference is independent of the conversation. A failed
	// update must leave its last completed parent available, including to
	// another worker restoring the same checkpoint.
	if !inFlight && s.parentKnown && quotaBeforeOpen == nil && r.Thinking.Explicit {
		if backend, ok := s.backend.(interface{ enableExtendedThinking(context.Context) error }); ok {
			if err = backend.enableExtendedThinking(ctx); err != nil {
				keepExistingParent = true
				return out, err
			}
		}
	}
	completed := s.completed
	if err = m.claimCompleted(ctx, s); err != nil {
		return out, err
	}
	out.NoModelUsage = false // A completion or receipt can now reach the model.
	previousTools := s.nextTools
	if r.Continue && s.workflowReplyOnly {
		// The CLI may resend all tools after pause_turn. Keep the original scope.
		r.workflowReplyOnly = true
		r.Tools, r.Managed, r.Freeform = s.tools, s.managed, s.freeform
	}
	if toolsProvided {
		if s.events != nil && !s.workflowReplyOnly && r.ClaudeCode && len(r.Tools) > len(s.tools) && (previousTools == nil || len(previousTools.tools) != len(r.Tools)) {
			r.Observe.record(NativeObservation{Stage: "client_tools_deferred"})
		}
		s.nextTools = &nativeToolConfig{tools: r.Tools, managed: r.Managed, freeform: r.Freeform}
	}
	if (s.quotaFailure != nil || s.closedPending) && len(r.Results) > 0 {
		for i := range r.Results {
			result := s.clientReceipt(&r, i, r.ResultSystem, followup)
			s.keepReceipt(result, nativeReceiptNotSubmitted, s.pendingCalls[result.ID])
		}
		submissionAttempted = true // The caller already ran these tools.
		if s.quotaFailure != nil {
			return out, s.quotaFailure
		}
		failure := &NativeError{Status: 409, Code: "native_stream_closed", NoRetry: true, Message: "The upstream connection closed while waiting for this tool result"}
		return m.recoverExpiredNativeResult(ctx, s, r, out, failure, emit)
	}
	receiptSystem := r.ResultSystem
	if followupAborter != nil {
		// This receiver is about to stop. Deliver the update once with the
		// following user turn, where it can take effect.
		receiptSystem = ""
	}
	for i := range r.Results {
		result := s.clientReceipt(&r, i, receiptSystem, followup)
		submissionAttempted = true
		if err = m.submitNativeReceipt(ctx, s, result, s.pendingCalls[result.ID]); err != nil {
			if failure, ok := err.(*NativeError); ok && failure.Code == "upstream_access_denied" {
				if i == 0 {
					out.NoModelUsage = true
				}
				r.Observe.record(NativeObservation{Stage: "tool_receiver_denied", Status: failure.Status, UpstreamError: failure.upstreamLabel})
			}
			if failure, ok := err.(*NativeError); ok && failure.Code == "upstream_rate_limited" {
				return out, failure
			}
			if failure, ok := err.(*NativeError); ok && failure.Code == "native_upstream_rejected" && failure.Status == 404 {
				return m.recoverExpiredNativeResult(ctx, s, r, out, failure, emit)
			}
			return out, err
		}
		s.lastReceiptID, s.lastReceiptRequest = result.ID, r.RequestID
		delete(s.pending, result.ID)
		delete(s.pendingCalls, result.ID)
	}
	out.toolResultAccepted = len(r.Results) > 0
	if out.toolResultAccepted && s.toolHistory.enforced && s.quotaContextReader == nil {
		// A real receipt for the new call closes the handoff. Future calls
		// with fresh IDs can legitimately repeat a command (e.g. rerun tests).
		// Keep collecting history for the next handoff and checking IDs.
		s.toolHistory.clientConfirmed = true
	}
	if out.toolResultAccepted && receiptSystem != "" {
		s.applyResultSystem(receiptSystem)
		if backend, ok := s.backend.(interface{ acceptedResultSystem(string) }); ok {
			backend.acceptedResultSystem(s.system)
		}
		r.Observe.record(NativeObservation{Stage: "tool_result_system_update"})
	}
	s.terminalToolPending = false
	if followupAborter != nil {
		// The receiver cannot carry a sibling role. Submit only the receipt,
		// then require an acknowledged stop before opening the user's turn.
		stopCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err = followupAborter.Abort(stopCtx)
		cancel()
		if err != nil {
			return out, nativeSetupError(err, "stopping generation for a separate user turn")
		}
		s.closeStream()
		if ctx.Err() != nil {
			return out, nativeError(499, "request_cancelled", "Request cancelled before the separate user turn")
		}
		if r.SeparateUserTurn {
			r.Observe.record(NativeObservation{Stage: "separate_user_turn"})
			r.SeparateUserTurn = false
		}
		r.Text = r.ResultFollowup
		r.System = joinNativeText(s.system, r.ResultSystem)
		systemProvided = true
		r.Results = nil
		r.ResultContext, r.ResultInline, r.ResultInlineHead, r.ResultFollowup, r.ResultSystem = "", "", "", "", ""
		if r.Thinking.EffortField == "" && s.thinking.Explicit {
			r.Thinking = s.thinking
		}
	}
	if s.events == nil {
		r.Tools, r.Managed, r.Freeform = s.tools, s.managed, s.freeform
		if s.nextTools != nil {
			r.Tools, r.Managed, r.Freeform = s.nextTools.tools, s.nextTools.managed, s.nextTools.freeform
		}
		if !systemProvided || r.Continue {
			r.System = s.system
		}
		if (r.Continue || !systemProvided) && s.clientWorkspace && len(r.Tools) != 0 {
			r.ClaudeCode = true
		}
		if r.Continue && s.noTools {
			r.NoTools = true
		}
		streamCtx, cancel := context.WithCancel(context.Background())
		s.cancel = cancel
		s.streamContext = streamCtx
		// Opening must respect the current caller's cancellation. Once open,
		// readTurn owns cancellation and a successful tool yield keeps it alive.
		stopOpenCancel := context.AfterFunc(ctx, cancel)
		s.opening = true
		s.generationStarted = time.Now()
		checkCompleted := func(cause *NativeError) (NativeTurn, error) {
			stopOpenCancel()
			s.opening = false
			s.closeStream()
			s.protectCheckpoint = true
			preserveNativeSource(s.backend)
			cause.QuotaPhase = nativeQuotaBeforeGeneration
			turn := NativeTurn{SessionID: s.id, Account: s.account, ConversationID: s.conversationID(),
				StopReason: nativeQuotaPausedStop, UpstreamQuotaObserved: cause.IsUpstreamQuota(), NoModelUsage: true}
			if turn.UpstreamQuotaObserved {
				m.reportLimit(s, cause, r.Observe)
			} else {
				r.Observe.record(NativeObservation{Stage: "source_quota_cached", LimitSource: cause.cooldownSource, RetrySeconds: cause.RetryAfter})
			}
			// Never ask a different account to copy a private conversation. Only
			// the source can verify a completed turn. Keep its checkpoint on failure.
			switch {
			case r.CloseAfterTurn:
				blockQuotaContext(cause, r.Observe, "close_after_turn")
			case !m.recoveryPolicy.contextRecovery:
				blockQuotaContext(cause, r.Observe, "recovery_disabled")
			default:
				if prepareErr := m.prepareCompletedRecovery(ctx, s, retainedAccount, completed, r); prepareErr != nil {
					blockQuotaContext(cause, r.Observe, prepareErr.Error())
					break
				}
				r.Observe.record(NativeObservation{Stage: "source_history_verified"})
				previousSystem, previousToolsConfig, previousThinking := s.system, s.tools, s.thinking
				previousManaged, previousFreeform := s.managed, s.freeform
				previousWorkspace := s.clientWorkspace
				s.clientWorkspace = r.clientWorkspace()
				s.system, s.tools, s.thinking, s.managed, s.freeform = r.System, r.Tools, r.Thinking, r.Managed, r.Freeform
				var resumed bool
				turn, resumed = m.recoverQuotaContext(ctx, s, turn, cause, emit, r)
				if resumed {
					s.managed, s.freeform, s.nextTools = r.Managed, r.Freeform, nil
					s.noTools, s.workflowReplyOnly = r.NoTools, r.workflowReplyOnly
					s.priorSystems, s.lastResultSystemBytes = nil, 0
					return turn, nil
				}
				s.clientWorkspace = previousWorkspace
				s.system, s.tools, s.thinking = previousSystem, previousToolsConfig, previousThinking
				s.managed, s.freeform = previousManaged, previousFreeform
				m.retainQuotaRecovery(s, s.id, cause)
				// A later follow-up must verify the then-current branch afresh.
				s.recoveryHistory, s.recoveryTask = nil, ""
				s.webHistory, s.toolHistory = nativeWebToolHistory{}, nativePendingToolHistory{}
			}
			s.nextTools = previousTools
			if completed != nil {
				s.completed = completed
				s.completed.ProtectedAfterQuota = true
				if saveErr := repository.SaveNativeContinuation(context.WithoutCancel(ctx), completed); saveErr != nil {
					slog.Warn("[native] source checkpoint could not be saved", "session", s.id)
				}
			}
			return turn, pauseNativeQuota(cause)
		}
		if quotaBeforeOpen != nil {
			return checkCompleted(quotaBeforeOpen)
		}
		s.stream, err = s.backend.Open(streamCtx, s.parent, r)
		if failure, ok := err.(*NativeError); ok && s.stream == nil && newBackend && !submissionAttempted &&
			m.waitForReviewRetry(ctx, s, r, failure) {
			out.UpstreamQuotaObserved = true
			s.generationStarted = time.Now()
			s.stream, err = s.backend.Open(streamCtx, s.parent, r)
		}
		completedTurn := m.canCheckCompleted(s) && !nativeHasContainer(s.metadata["container"]) && !r.Continue
		if err == nil && s.stream != nil && !r.Continue && !submissionAttempted {
			s.stream, err = checkNativeSourceOpeningQuota(s.stream)
		}
		var rejection *NativeError
		if errors.As(err, &rejection) && rejection.Code == "upstream_rate_limited" && !rejection.NoRetry && !rejection.unscopedThrottle(s.model) && completedTurn && ctx.Err() == nil {
			m.cooldownAfter(s, rejection)
			return checkCompleted(rejection)
		}
		if rejection != nil && !submissionAttempted && (rejection.Code == "upstream_access_denied" ||
			rejection.Status == 429 && rejection.limitStage == "completion") {
			// A definite HTTP rejection did not open a generation. A terminal
			// follow-up may already have delivered a tool receipt.
			out.NoModelUsage = true
		}
		if backend, ok := s.backend.(*claudeNativeBackend); ok && backend.completionID != "" &&
			rejection != nil && (rejection.Code == "upstream_connection_error" || rejection.Code == "native_protocol_error") && ctx.Err() == nil {
			// An unanswered POST may have opened a generation. Drop will
			// try its scoped stop; the normal retry loop must not open a second one.
			err = &NativeError{
				Status: 422, Code: "native_completion_unconfirmed", NoRetry: true,
				Message:   "Claude.ai did not confirm this completion. Its generation may already have started; the gateway is closing the original request.",
				CauseCode: rejection.Code, CauseStatus: rejection.Status,
			}
		}
		out.Account = s.account
		stopOpenCancel()
		if ctx.Err() != nil {
			return out, nativeError(499, "request_cancelled", "Request cancelled while connecting to Claude.ai")
		}
		if err != nil {
			var upstream *NativeError
			// A retained, in-memory session may have no durable checkpoint
			// (for example, when chat deletion is enabled). A definite HTTP
			// 429 leaves its last parent valid. Do not discard it during
			// backoff, or keep the unaccepted turn's new tool contract.
			if completed == nil && s.parentKnown && !submissionAttempted && rejection != nil &&
				rejection.limitStage == "completion" && rejection.unscopedThrottle(s.model) {
				s.opening = false
				s.closeStream()
				s.nextTools = previousTools
				keepExistingParent = true
			}
			if completed != nil && s.completed == nil && errors.As(err, &upstream) {
				switch upstream.Code {
				case "upstream_rate_limited", "native_account_rate_limited", "upstream_overloaded":
					// An explicit rejection did not open a generation.
					s.opening = false
					s.closeStream()
					s.completed = completed
					if s.protectCheckpoint {
						s.completed.ProtectedAfterQuota = true
					}
					s.nextTools = previousTools
					if saveErr := repository.SaveNativeContinuation(context.WithoutCancel(ctx), completed); saveErr != nil {
						slog.Warn("[native] rejected turn's continuation could not be saved", "session", s.id)
					}
				default:
					if upstream.Status == 404 {
						return out, nativeError(409, "native_session_lost", "The original retained conversation is no longer available upstream")
					}
				}
			}
			return out, err
		}
		s.closedBlocks = map[int]string{}
		s.protectCheckpoint = false
		s.receipts, s.receiptBytes, s.receiptToolBytes, s.receiptsTruncated = nil, 0, 0, false
		s.pendingCalls = nil
		if !r.Continue {
			s.priorSystems, s.lastResultSystemBytes = nil, 0
			s.toolHistory = nativePendingToolHistory{}
			s.quotaContextActive = false
			s.retriedRecoveryWebTool = false
			s.serverCalls, s.webCalls, s.serverPending = map[string]string{}, nil, nil
			s.webWait = webToolWait{}
			s.webHistory = nativeWebToolHistory{}
			s.recoveryHistory = nil
			s.recoveryParent = ""
			if r.Incremental && completedTurn {
				s.recoveryParent = s.parent
			}
			s.timeoutHistory, s.toolCorrections = nil, 0
			s.recoveryTask = m.recoveryTask(r)
		}
		if s.nextTools != nil {
			s.tools, s.managed, s.freeform = s.nextTools.tools, s.nextTools.managed, s.nextTools.freeform
			s.nextTools = nil
		}
		s.system, s.thinking, s.paused = r.System, r.Thinking, false
		s.clientWorkspace = r.clientWorkspace()
		s.noTools = r.NoTools
		s.workflowReplyOnly = r.workflowReplyOnly
		s.restored, s.parentKnown = false, false
		done := make(chan struct{})
		s.readerDone = done
		// The observer outlives this HTTP turn. Capture the opened account;
		// migration must never charge a late event to another account.
		openedAccount, openedModel := s.account, s.model
		s.events = readNativeEventsObserved(streamCtx, s.stream, done, func(e nativeWireEvent) {
			m.observeNativeQuota(openedAccount, openedModel, e)
		})
		s.opening = false
	} else if backend, ok := s.backend.(*claudeNativeBackend); ok && backend.webGeneration.Model != "" {
		settings := backend.webGeneration
		settings.Existing = true
		r.Observe.record(NativeObservation{WebGeneration: &settings})
	}
	if annotated, ok := s.backend.(interface{ omittedNativeTools() []string }); ok {
		out.OmittedTools = append(out.OmittedTools, annotated.omittedNativeTools()...)
	}
	if web, ok := s.backend.(*claudeNativeBackend); ok {
		out.WebSearchLimits = web.search != nil
	}
	if emit != nil {
		emit(NativeEvent{Type: "ready", SessionID: s.id, Account: s.account, ConversationID: s.conversationID(),
			OmittedTools: out.OmittedTools, WebSearchLimits: out.WebSearchLimits, ContinuationMode: out.ContinuationMode})
	}
	readingTurn = true
	return m.readTurn(ctx, s, out, emit, len(r.Results) > 0, r.Observe)
}

func (m *NativeManager) recoveryTask(r NativeRequest) string {
	if m.recoveryPolicy.enabled && m.recoveryPolicy.contextRecovery && (len(r.Images) == 0 || len(r.OriginalRequest) > 0) && len(r.Text) <= nativeQuotaContextLimit {
		return r.Text
	}
	return ""
}

func (m *NativeManager) finishNativeTurn(ctx context.Context, s *nativeSession, closeAfterTurn bool) {
	if closeAfterTurn {
		m.quotas.success(s.account, s.model, s.generationStarted)
		m.drop(s)
	} else if s.events == nil && len(s.pending) == 0 {
		// Completed checkpoints outlive the live receipt buffer. Only index
		// verified local image receipts at that boundary, never private pages.
		if !s.paused && m.resumeBackend != nil && m.recoveryPolicy.enabled && m.recoveryPolicy.contextRecovery {
			if backend, ok := s.backend.(*claudeNativeBackend); ok && !backend.deleteChat {
				for _, receipt := range s.receipts {
					if receipt.Source.Account == s.account && receipt.Source.ConversationID == backend.conversation && receipt.Source.Delivery == nativeReceiptAccepted {
						backend.receiptImages = rememberReceiptImages(backend.receiptImages, receipt.NativeResult)
					}
				}
			}
		}
		s.receipts, s.recoveryRequest, s.pendingCalls = nil, nil, nil
		s.receiptBytes, s.receiptToolBytes = 0, 0
		s.recoveryTask, s.recoveryParent = "", ""
		s.recoveryHistory = nil
		m.quotas.success(s.account, s.model, s.generationStarted)
		m.releaseCompletion(s)
		if !s.paused {
			// A preflight handoff skips the normal successful Open reset.
			// Its source of truth is the finished branch, not the previous
			// completion's bounded live receipt buffer or correction budget.
			s.receiptsTruncated, s.retriedRecoveryWebTool = false, false
			s.timeoutHistory, s.toolCorrections = nil, 0
			s.webHistory = nativeWebToolHistory{}
			s.toolHistory = nativePendingToolHistory{}
			m.saveCompleted(ctx, s)
		}
	}
}

func (s *nativeSession) acceptsSystem(system string) bool {
	if system == s.system {
		return true
	}
	if len(s.priorSystems) == 0 {
		return false
	}
	_, ok := s.priorSystems[sha256.Sum256([]byte(system))]
	return ok
}

func (s *nativeSession) hasAppliedResultSystem(base, update string) bool {
	if base != s.system && len(update) == s.lastResultSystemBytes && strings.HasSuffix(s.system, update) {
		// The latest update may be repeated on a minimal or older receipt.
		return true
	}
	remaining, ok := strings.CutPrefix(s.system, base)
	if !ok {
		return false
	}
	if base != "" {
		remaining, ok = strings.CutPrefix(remaining, "\n\n")
	}
	return ok && remaining == update
}

func (s *nativeSession) applyResultSystem(update string) {
	if s.priorSystems == nil {
		s.priorSystems = make(map[[sha256.Size]byte]struct{})
	}
	s.priorSystems[sha256.Sum256([]byte(s.system))] = struct{}{}
	s.lastResultSystemBytes = len(update)
	s.system = joinNativeText(s.system, update)
}

func joinNativeText(current, update string) string {
	if current == "" {
		return update
	}
	if update == "" {
		return current
	}
	return current + "\n\n" + update
}

// The web receiver accepts one tool_result and no sibling system role.
// Keep the output first for the CLI, then append the client's separate
// reminders. Their delimiters are presentation, never authority to act.
func (s *nativeSession) clientReceipt(r *NativeRequest, index int, systemText, followup string) NativeResult {
	result := r.Results[index]
	if index != len(r.Results)-1 {
		return result
	}
	accompanying := r.ResultContext
	var reminder, companion string
	if r.ClaudeCode {
		result, companion = s.cliReceipt(r, result, systemText, r.ResultInlineHead)
		if r.ResultClientContext {
			reminder, accompanying = accompanying, ""
		}
		if systemText != "" {
			if !ClaudeCodeReminderOnly(systemText) {
				systemText = "<system-reminder>\n" + systemText + "\n</system-reminder>"
			}
			reminder = joinNativeText(reminder, systemText)
		}
		systemText = ""
		if companion != "" {
			followup = strings.TrimPrefix(strings.TrimPrefix(followup, r.ResultInlineHead), "\n\n")
			r.Observe.record(NativeObservation{Stage: "cli_tool_companion", Reason: s.pendingCalls[result.ID].Name})
		}
	}
	if systemText == "" && accompanying == "" && reminder == "" && companion == "" && followup == "" {
		return result
	}
	var output []any
	switch content := result.Content.(type) {
	case string:
		output = []any{map[string]any{"type": "text", "text": content}}
	case []any:
		output = content
	default:
		data, _ := json.Marshal(content)
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		if decoder.Decode(&output) != nil {
			output = []any{map[string]any{"type": "text", "text": string(data)}}
		}
	}
	blocks := make([]any, 0, len(output)+2)
	if systemText != "" || accompanying != "" {
		var heading strings.Builder
		if systemText != "" {
			heading.WriteString("Client context:\n")
			heading.WriteString(systemText)
		}
		if accompanying != "" {
			if heading.Len() > 0 {
				heading.WriteString("\n\n")
			}
			heading.WriteString("User context:\n")
			heading.WriteString(accompanying)
		}
		heading.WriteString("\n\nTool output:")
		blocks = append(blocks, map[string]any{"type": "text", "text": heading.String()})
	}
	blocks = append(blocks, output...)
	if companion != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": companion})
	}
	if reminder != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": reminder})
	}
	if followup != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": "User message:\n" + followup})
	}
	result.Content = blocks
	return result
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func (out NativeTurn) rejectTool(block NativeBlock, err error) (NativeTurn, error) {
	if block.Type == "tool_use" || block.Type == "server_tool_use" {
		block.ToolBlocked = true
		out.Blocks = append(out.Blocks, block)
	}
	return out, err
}

func (m *NativeManager) readTurn(ctx context.Context, s *nativeSession, initial NativeTurn, emit func(NativeEvent), afterToolResult bool, observe NativeObserver) (out NativeTurn, err error) {
	out = initial
	var search *webSearchPolicy
	backend, _ := s.backend.(*claudeNativeBackend)
	if backend != nil {
		search = backend.search
	}
	indexes := map[int]int{}
	partial := map[int]*nativeBlockDeltas{}
	defer func() {
		for index, state := range partial {
			state.finish(&out.Blocks[index])
		}
		var failure *NativeError
		if len(indexes) == 0 || !errors.As(err, &failure) || (!failure.IsUpstreamQuota() && failure.Code != nativeRecoveryWebToolBlocked) {
			return
		}
		for _, index := range indexes {
			out.unfinishedOutput = append(out.unfinishedOutput, index)
		}
		slices.Sort(out.unfinishedOutput)
	}()
	completed := map[int]int{}
	skipped := map[int]bool{}
	seen := map[int]bool{}
	ignored := map[string]bool{}
	turnBytes := 0
	turnLimit := 8 << 20
	if s.quotaContextReader != nil || len(s.recoveryImages) > 0 {
		// The recovery record is echoed by the upstream as tool-result data.
		// Its separately bounded pages must not consume the answer budget.
		turnLimit += nativeQuotaContextLimit + nativeRecoveryEncodedMediaLimit + (1 << 20)
	}
	managedCalls := 0
	discoveryCalls := 0
	toolCorrections := 0
	out.Metadata = map[string]json.RawMessage{}
	for key, value := range s.metadata {
		out.Metadata[key] = value
	}
	out.Usage = map[string]json.RawMessage{}
	var webTimer *time.Timer
	defer func() {
		if webTimer != nil {
			webTimer.Stop()
		}
	}()
	firstEvent := observe != nil
	var stopLimit *NativeError
	for {
		var webDeadline <-chan time.Time
		if len(s.webWait) != 0 {
			delay := time.Until(s.webWait.deadline())
			if webTimer == nil {
				webTimer = time.NewTimer(delay)
			} else {
				webTimer.Reset(delay)
			}
			webDeadline = webTimer.C
		}
		select {
		case <-ctx.Done():
			return out, nativeError(499, "request_cancelled", "Request cancelled while reading Claude.ai")
		case <-webDeadline:
			if err := s.webWait.expire(ctx, s.backend, observe); err != nil {
				return out, err
			}
		case packet, ok := <-s.events:
			if !ok || packet.err != nil {
				if stopLimit != nil {
					s.closeStream()
					return out, stopLimit
				}
				if (!ok || errors.Is(packet.err, io.ErrUnexpectedEOF)) &&
					(out.generationStarted || out.toolResultAccepted) {
					if _, limit := m.checkNativeSavedStop(ctx, s, &out, observe); limit != nil {
						return out, limit
					}
				}
			}
			if !ok {
				return out, nativeProtocolError("stream ended before message_stop")
			}
			if packet.err != nil {
				var protocolErr *NativeError
				if errors.As(packet.err, &protocolErr) {
					return out, protocolErr
				}
				return out, nativeProtocolError("upstream stream interrupted")
			}
			e := packet.event
			if firstEvent {
				observe.record(NativeObservation{Stage: "upstream_event"})
				firstEvent = false
			}
			turnBytes += packet.size
			if turnBytes > turnLimit {
				return out, nativeProtocolError("turn exceeded its bounded content limit")
			}
			switch e.Type {
			case "error":
				failure := nativeStreamError(e.Error.Type)
				if e.Error.Type == "permission_error" && !out.generationStarted && !out.toolResultAccepted &&
					!out.managedToolRan && len(out.Blocks) == 0 && len(out.Usage) == 0 && len(e.Usage) == 0 && len(e.Message.Usage) == 0 {
					out.NoModelUsage = true
				}
				if ne, ok := failure.(*NativeError); ok {
					ne.quotaHints, ne.quotaUsage, ne.throttleKind = e.quotaHints, e.quotaUsage, e.throttleKind
					ne.limitEvidence = e.limitEvidence
					if ne.IsUpstreamQuota() {
						ne.limitStage, ne.upstreamLabel = "stream_error", protocolLabel(e.Error.Type)
					}
				}
				return out, failure
			case "message_start":
				out.generationStarted = true
				if e.Message.UUID != "" {
					s.parent = e.Message.UUID
					s.parentKnown = true
				}
				if nativeHasContainer(e.Message.Container) {
					out.Metadata["container"] = e.Message.Container
					s.metadata = out.Metadata
				}
				for k, v := range e.Message.Usage {
					out.Usage[k] = v
				}
				if emit != nil {
					emit(NativeEvent{Type: "metadata", Metadata: out.Metadata})
				}
			case "message_limit":
				// Already captured by the reader, including while tools run.
			case "tool_approval":
				if err := s.webApprovalNotice(e, out.Blocks, indexes); err != nil {
					return out, err
				}
			case "content_block_start":
				if e.Index < 0 || seen[e.Index] {
					return out, nativeProtocolError("duplicate or negative content block index")
				}
				seen[e.Index] = true
				if len(s.closedBlocks) >= 4096 {
					return out, nativeProtocolError("completion exceeded 4096 content blocks; start a new conversation")
				}
				delete(s.closedBlocks, e.Index)
				b := e.ContentBlock
				if search != nil && search.domains != nil && b.Type == "text" {
					if err := search.checkCitations(b.Extra["citations"]); err != nil {
						return out, err
					}
				}
				if b.Type == "tool_result" || ServerResultType(b.Type) {
					skip, err := s.bindHostedResult(&b, search)
					if err != nil {
						return out, err
					}
					if skip {
						skipped[e.Index] = true
						continue
					}
					if b.WebInternal && len(s.webWait) > 0 {
						id, _ := b.Field("tool_use_id").(string)
						delete(s.webWait, id)
					}
				}
				if b.Type != "text" && b.Type != "thinking" && b.Type != "redacted_thinking" && b.Type != "tool_use" && b.Type != "server_tool_use" && b.Type != "tool_result" && !ServerResultType(b.Type) {
					return out, nativeProtocolError("unsupported content block " + protocolLabel(b.Type))
				}
				if b.Type == "tool_use" || b.Type == "server_tool_use" {
					if s.workflowReplyOnly && (b.Type != "tool_use" || b.Name != "StructuredOutput" ||
						b.Field("tool_origin") == "first_party" || !nativeTerminalClientTool(b.Name, s.tools, s.system)) {
						observe.record(NativeObservation{Stage: "workflow_tool_blocked"})
						return out.rejectTool(b, &NativeError{Status: 422, Code: "native_workflow_tool_blocked", NoRetry: true,
							Message: "The workflow step only requested an answer. The gateway did not dispatch the unexpected tool"})
					}
					if s.noTools {
						return out.rejectTool(b, &NativeError{Status: 422, Code: "native_tool_choice_violated", NoRetry: true,
							Message: "The website selected a tool despite tool_choice=none. No tool was dispatched to the client"})
					}
					imageRead := b.Type == "tool_use" && b.Name == nativeQuotaContextTool && s.quotaContextActive &&
						b.Field("tool_origin") != "first_party" && len(s.recoveryImages) > 0 &&
						(s.quotaContextReader == nil || s.quotaContextReader.receiptAccepted)
					if imageRead {
						b.WebInternal, b.InternalName = true, nativeQuotaContextTool
					}
					correction := s.unavailableTool(b)
					if correction {
						b.WebInternal = true
					}
					if b.ID == "" {
						return out.rejectTool(b, nativeProtocolError("missing call ID for tool "+protocolLabel(b.Name)))
					}
					if _, known := s.contextToolIDs[b.ID]; known {
						preserveNativeSource(s.backend)
						return out.rejectTool(b, nativeProtocolError("upstream repeated a tool ID from verified history"))
					}
					if b.Name == "" {
						return out.rejectTool(b, nativeProtocolError("tool call is missing its name"))
					}
					known, client := correction || imageRead, false
					for _, tool := range s.tools {
						if tool["name"] == b.Name {
							known = true
							typ, _ := tool["type"].(string)
							_, server := BuiltinToolKind(typ)
							client = !server
							break
						}
					}
					origin := b.Field("tool_origin")
					firstParty := origin == "first_party"
					if !correction && !imageRead {
						wrong := s.wrongWorkspace(b, client)
						if wrong || s.quotaContextActive && !s.acceptsQuotaContextTool(b) {
							if wrong || webInternalTool(b.Name) || firstParty || b.Type == "server_tool_use" {
								observe.record(NativeObservation{Stage: "recovery_web_tool_blocked", Reason: protocolLabel(b.Name)})
								return out.rejectTool(b, &NativeError{Status: 502, Code: nativeRecoveryWebToolBlocked, NoRetry: true,
									Message: "The website selected " + protocolLabel(b.Name) + " outside the registered client workspace"})
							}
							return out.rejectTool(b, nativeProtocolError("quota continuation requested a tool before reading the record, or a tool outside the caller's active client tools"))
						}
					}
					b.gatewaySearch = backend != nil && backend.toolSearch[b.Name] && b.Type == "tool_use" && !firstParty && known && !client
					if backend != nil && backend.sandbox && (firstParty || origin == nil && !client || b.Type == "server_tool_use") && webSandboxName(b.Name) != "" {
						b.Type, b.InternalName, b.Name = "server_tool_use", b.Name, webSandboxName(b.Name)
					} else if (!client || firstParty || b.Type == "server_tool_use") &&
						!(backend != nil && len(backend.toolSearch) > 0 && b.Name == "tool_search") && ServerToolName(s.tools, b.Name) {
						b.Type = "server_tool_use"
					} else if firstParty || b.Type == "server_tool_use" || origin == nil && !known {
						// Never execute unregistered calls. A matching result on this
						// stream proves ownership of a new, unmarked hosted tool.
						b.unverifiedWeb = !firstParty && !webInternalTool(b.Name)
						b.Type, b.WebInternal = "server_tool_use", true
						if s.webCalls == nil {
							s.webCalls = map[string]bool{}
						}
						s.webCalls[b.ID] = true
						// Keep the timeline useful without storing arbitrary names,
						// tool arguments, approval keys or connector metadata.
						observe.record(NativeObservation{Stage: "web_tool_observed", Reason: webToolLabel(b.Name)})
					}
					// Public and hidden server calls both require a matching result.
					if b.Type == "server_tool_use" {
						if search != nil && b.Name == "web_search" {
							if search.maxUses > 0 && search.used >= search.maxUses {
								return out.rejectTool(b, &NativeError{Status: 422, Code: "max_uses_exceeded", NoRetry: true,
									Message: "The hosted browser exceeded web_search max_uses for this turn. The gateway stopped delivery"})
							}
							search.used++
						}
						known = true
						s.serverCalls[b.ID] = b.Name
						if b.InternalName != "" {
							s.serverCalls[b.ID] = b.InternalName
						}
						if s.serverPending == nil {
							s.serverPending = map[string]bool{}
						}
						s.serverPending[b.ID] = true
					}
					if !known {
						return out.rejectTool(b, nativeProtocolError("unregistered tool "+protocolLabel(b.Name)+" (call ID present); client tools must match the registered name exactly"))
					}
					if b.Type == "tool_use" {
						_, b.Freeform = s.freeform[b.Name]
					}
					if handler := s.managed[b.Name]; b.Type == "tool_use" && handler != nil && !imageRead {
						b.InternalName = b.Name
						b.Type, b.Name = "mcp_tool_use", handler.ToolName()
						b.Set("server_name", handler.ServerName())
						s.serverCalls[b.ID] = b.InternalName
					}
					// Record identities before reading arguments, including calls
					// interrupted before stop. Retrying them must retain the cause.
					m.mu.Lock()
					key := s.owner + "\x00" + b.ID
					_, exists := m.calls[key]
					if !exists {
						m.calls[key] = s.id
						s.callIDs = append(s.callIDs, b.ID)
					}
					m.mu.Unlock()
					if exists {
						return out.rejectTool(b, nativeProtocolError("duplicate upstream tool ID"))
					}
				}
				if s.quotaContextReader != nil {
					reader := s.quotaContextReader
					reader.observeBlock(b)
					if reader.receiptAccepted && reader.summary != nil {
						for _, text := range publicSummaries(b) {
							reader.preview(len(out.Blocks), &b, text)
						}
					}
				}
				indexes[e.Index] = len(out.Blocks)
				partial[len(out.Blocks)] = &nativeBlockDeltas{}
				out.Blocks = append(out.Blocks, b)
				if b.Type == "tool_use" && !b.WebInternal {
					// This observation carries no ID, arguments or tool name. The
					// actual call still waits for complete, validated input.
					observe.record(NativeObservation{Stage: "client_tool_started"})
				}
				if emit != nil && !b.WebInternal && !s.bufferToolDelivery(&b) {
					emit(NativeEvent{Type: "start", Index: len(out.Blocks) - 1, Block: b})
				}
			case "content_block_delta":
				if skipped[e.Index] {
					continue
				}
				i, ok := indexes[e.Index]
				if !ok {
					kind, _ := e.Delta["type"].(string)
					if lateNativeDisplayDelta(s.closedBlocks[e.Index], kind) {
						if previous, exists := completed[e.Index]; exists {
							if _, err := applyNativeDelta(&out.Blocks[previous], e.Delta, nil); err != nil {
								return out, err
							}
						}
						continue // Never reopen a completed public API block.
					}
					return out, nativeProtocolError("delta without content block")
				}
				b := &out.Blocks[i]
				if b.Type == "text" {
					switch e.Delta["type"] {
					case "citation_start_delta", "citation_end_delta", "citations_delta":
						e.Delta, err = partial[i].citationDelta(b.Text, e.Delta, s.tools, search)
						if err != nil {
							return out, err
						}
						if e.Delta == nil {
							continue
						}
					}
				}
				delta, err := applyNativeDelta(b, e.Delta, partial[i])
				if err != nil {
					return out, err
				}
				if delta == nil {
					kind, _ := e.Delta["type"].(string)
					if kind == "thinking_summary_delta" && !b.WebInternal {
						if text := summaryText(e.Delta["summary"]); text != "" {
							if reader := s.quotaContextReader; reader != nil {
								reader.preview(i, b, text)
							} else if emit != nil {
								emit(NativeEvent{Type: "thinking_progress", Index: i, Progress: text})
							}
						}
					}
					label := protocolLabel(kind)
					if kind != "thinking_summary_delta" && !ignored[label] {
						slog.Debug("[native] ignored web display delta", "delta_type", label, "block_type", protocolLabel(b.Type), "index", e.Index)
						ignored[label] = true
					}
					continue
				}
				if emit != nil && !b.WebInternal && !s.bufferToolDelivery(b) {
					emit(NativeEvent{Type: "delta", Index: i, Delta: delta})
				}
			case "content_block_stop":
				if skipped[e.Index] {
					delete(skipped, e.Index)
					continue
				}
				i, ok := indexes[e.Index]
				if !ok {
					return out, nativeProtocolError("stop without content block")
				}
				b := &out.Blocks[i]
				state := partial[i]
				state.finish(b)
				if reader := s.quotaContextReader; reader != nil && reader.receiptAccepted && i >= reader.answerStart &&
					(b.Type == "thinking" || b.Type == "redacted_thinking") && reader.progress != nil && !b.WebInternal {
					reader.progress("candidate_thinking_done")
				}
				delete(partial, i)
				if ServerResultType(b.Type) || b.Type == "tool_result" {
					id, _ := b.Field("tool_use_id").(string)
					delete(s.serverPending, id)
					if b.WebInternal && b.Field("is_error") == true {
						observe.record(NativeObservation{Stage: "web_tool_error", Reason: webToolLabel(s.serverCalls[id])})
					}
					if b.Type == "tool_result" && !b.WebInternal && webSandboxName(b.InternalName) != "" {
						normalizeSandboxResult(b)
						if emit != nil {
							emit(NativeEvent{Type: "start", Index: i, Block: *b})
						}
					}
				}
				if b.Type == "tool_use" || b.Type == "server_tool_use" || b.Type == "mcp_tool_use" {
					if len(state.input) > 0 {
						// The closed block owns the byte buffer now. A late display
						// update cannot write additional executable arguments.
						b.Input = state.input
					}
					if len(b.Input) == 0 {
						b.Input = json.RawMessage(`{}`)
					}
					if b.Type == "tool_use" && !b.WebInternal {
						observe.record(NativeObservation{Stage: "client_tool_received", ToolInputBytes: len(b.Input)})
					}
					if b.WebInternal && b.Type == "tool_use" && b.InternalName == nativeQuotaContextTool {
						if len(indexes) != 1 || i != len(out.Blocks)-1 {
							return out, nativeProtocolError("recovery image read overlapped another block")
						}
						// Never expose the gateway's read as a pending client
						// call, including when the private submission fails.
						out.Blocks = out.Blocks[:i]
						delete(indexes, e.Index)
						s.closedBlocks[e.Index] = "tool_use"
						if err := s.serveRecoveryImage(ctx, *b, observe); err != nil {
							return out, err
						}
						continue
					}
					if b.WebInternal && s.unavailableTool(*b) {
						if len(indexes) != 1 || i != len(out.Blocks)-1 {
							return out, nativeProtocolError("unavailable_tool overlapped another content block")
						}
						toolCorrections++
						if err := s.correctUnavailableTool(ctx, *b, toolCorrections, observe); err != nil {
							return out, err
						}
						out.Blocks = out.Blocks[:i]
						delete(indexes, e.Index)
						s.closedBlocks[e.Index] = "tool_use"
						continue
					}
					if err := validateNativeToolArguments(b, s.freeform); err != nil {
						b.ToolBlocked = true
						return out, err
					}
					if backend != nil && !b.WebInternal && b.Type == "server_tool_use" && b.Name == "web_search" {
						backend.observeSearchMode(b.Input)
					}
					if b.WebInternal && b.Type == "server_tool_use" {
						s.webWait.track(*b, observe)
					}
					if b.Type == "server_tool_use" && webSandboxName(b.InternalName) != "" {
						normalizeSandboxCall(b)
					}
					recoveryRead := b.Type == "mcp_tool_use" && s.quotaContextReader != nil && b.InternalName == nativeQuotaContextTool
					if !recoveryRead && b.Type != "server_tool_use" && (s.toolHistory.enforced || m.recoveryPolicy.enabled) {
						if err := s.admitToolAction(&s.toolHistory, *b); err != nil {
							b.ToolBlocked = true
							if failure, ok := err.(*NativeError); ok && failure.Code == "native_fork_tool_replay_blocked" &&
								toolCorrections == 0 && len(indexes) == 1 && i == len(out.Blocks)-1 {
								if corrected, submitErr := s.correctDuplicateBash(ctx, *b, observe); corrected {
									if submitErr != nil {
										return out, submitErr
									}
									toolCorrections++
									out.toolResultAccepted = true
									out.Blocks = out.Blocks[:i]
									delete(indexes, e.Index)
									s.closedBlocks[e.Index] = "tool_use"
									continue
								}
							}
							preserveNativeSource(s.backend)
							return out, err
						}
					}
					if b.Type == "tool_use" {
						if len(indexes) != 1 {
							b.ToolBlocked = true
							return out, nativeProtocolError("tool call completed with unfinished content blocks")
						}
						observe.record(NativeObservation{Stage: "client_tool_validated"})
						s.pending[b.ID] = true
						if len(b.Input) <= 1<<20 {
							s.pendingCalls = map[string]NativeBlock{b.ID: *b}
						}
						s.terminalToolPending = nativeTerminalClientTool(b.Name, s.tools, s.system)
						s.lastClientCall = b.ID
					} else if !b.WebInternal {
						s.lastServerCall = b.ID
					}
				}
				if emit != nil && !b.WebInternal {
					if s.bufferToolDelivery(b) && nativeToolBlock(b.Type) {
						if b.Type != "server_tool_use" {
							observe.record(NativeObservation{Stage: "buffered_tool_output"})
						}
						// Emit only validated complete calls. Some proxy clients act
						// on an early tool ID even when the remaining stream fails.
						emitNativeToolInput(emit, i, *b)
					}
					emit(NativeEvent{Type: "stop", Index: i, Block: *b})
				}
				if m.recoveryPolicy.enabled && m.recoveryPolicy.contextRecovery {
					s.webHistory.keep(*b)
				}
				s.closedBlocks[e.Index] = b.Type
				completed[e.Index] = i
				delete(indexes, e.Index)
				if b.gatewaySearch {
					if len(indexes) != 0 {
						return out, nativeProtocolError("tool search overlapped unfinished content")
					}
					discoveryCalls++
					if discoveryCalls > 16 {
						return out, nativeError(422, "native_tool_search_limit", "Too many gateway tool searches in one turn")
					}
					result, err := s.runDiscovery(ctx, *b)
					if err != nil {
						return out, err
					}
					out.toolResultAccepted = true
					idx := len(out.Blocks)
					out.Blocks = append(out.Blocks, result)
					if emit != nil {
						emit(NativeEvent{Type: "start", Index: idx, Block: result})
						emit(NativeEvent{Type: "stop", Index: idx, Block: result})
					}
					continue
				}
				if b.Type == "mcp_tool_use" {
					if b.InternalName != nativeQuotaContextTool || s.quotaContextReader == nil {
						managedCalls++
					}
					if managedCalls > 16 {
						return out, nativeError(502, "mcp_call_limit", "Remote MCP call limit reached for this turn")
					}
					handler := s.managed[b.InternalName]
					out.managedToolRan = true
					out.toolResultAccepted = false
					content, isError, callErr := handler.Call(ctx, b.Input)
					if callErr != nil {
						if b.InternalName == nativeQuotaContextTool && s.quotaContextReader != nil {
							return out, nativeProtocolError("recovery record cursor or page sequence invalid")
						}
						content = []map[string]any{{"type": "text", "text": "Remote MCP tool failed"}}
						isError = true
					}
					receipt := NativeResult{ID: b.ID, Content: content, IsError: isError}
					if s.quotaContextReader != nil && b.InternalName == nativeQuotaContextTool {
						// Private evidence is already retained in reader.pages. Do not
						// serialize an additional copy into the public turn.
						reader := s.quotaContextReader
						if err := reader.submit(ctx, s.backend, &receipt); err != nil {
							return out, err
						}
						out.toolResultAccepted = true
						reader.report("recovery_page_accepted")
						if reader.read {
							reader.answerStart = len(out.Blocks)
							reader.report("waiting_for_output")
						}
						continue
					}
					if submitErr := m.submitNativeReceipt(ctx, s, receipt, *b); submitErr != nil {
						return out, submitErr
					}
					out.toolResultAccepted = true
					result := NativeBlock{Type: "mcp_tool_result"}
					result.Set("tool_use_id", b.ID)
					result.Set("content", receipt.Content)
					result.Set("is_error", isError)
					idx := len(out.Blocks)
					out.Blocks = append(out.Blocks, result)
					if emit != nil {
						emit(NativeEvent{Type: "start", Index: idx, Block: result})
						emit(NativeEvent{Type: "stop", Index: idx, Block: result})
					}
				}
				if b.Type == "tool_use" {
					if ctx.Err() != nil {
						return out, nativeError(499, "request_cancelled", "Client disconnected during tool delivery")
					}
					out.StopReason = "tool_use"
					if s.terminalToolPending {
						out.TerminalTool = b.Name
					}
					return out, nil
				}
			case "message_delta", "message_stop":
				if container := e.Delta["container"]; container != nil {
					out.Metadata["container"], _ = json.Marshal(container)
					s.metadata = out.Metadata
				}
				for k, v := range e.Usage {
					out.Usage[k] = v
				}
				// A later generic message_stop must not erase a usage_limit
				// already observed on message_delta, or its window evidence.
				if reason := e.stopReason(); reason != "" && stopLimit == nil {
					out.StopReason = reason
					if stopLimit = nativeStopError(reason); stopLimit != nil {
						stopLimit.limitEvidence = e.limitEvidence
						stopLimit.quotaHints, stopLimit.quotaUsage = e.quotaHints, e.quotaUsage
						out.StopSequence = nil
					}
				}
				if sequence, ok := e.Delta["stop_sequence"].(string); ok && stopLimit == nil {
					out.StopSequence = &sequence
				}
				if e.Type != "message_stop" {
					continue
				}
				if stopLimit != nil {
					s.closeStream()
					return out, stopLimit
				}
				if out.StopReason == "" {
					out.StopReason = "end_turn"
				}
				emptyAnswer := !s.nativeTurnHasAnswer(out.Blocks)
				missingSequence := out.StopSequence == nil || *out.StopSequence == ""
				unfinished := len(indexes) > 0 || len(s.serverPending) > 0
				webTail := endsWithWebTool(out.Blocks)
				var saved string
				if (out.StopReason == "end_turn" && (emptyAnswer || unfinished || webTail)) ||
					(out.StopReason == "stop_sequence" && (emptyAnswer || unfinished || missingSequence)) ||
					(out.StopReason == "max_tokens" && emptyAnswer) {
					// These stops can obscure a recorded usage limit, including
					// when the upstream never closed its last thinking block.
					var limit *NativeError
					saved, limit = m.checkNativeSavedStop(ctx, s, &out, observe)
					if limit != nil {
						return out, limit
					}
					if ctx.Err() != nil {
						return out, nativeError(499, "request_cancelled", "Request cancelled while verifying the upstream stop")
					}
					if out.StopReason == "stop_sequence" && missingSequence && saved == "end_turn" {
						out.StopReason, out.StopSequence = saved, nil
					}
				}
				if len(indexes) > 0 {
					return out, nativeProtocolError("message stopped with unfinished blocks")
				}
				if len(s.serverPending) > 0 && out.StopReason != "pause_turn" {
					return out, nativeProtocolError("server tool completed without a result")
				}
				if out.StopReason == "tool_use" {
					return out, nativeProtocolError("upstream closed instead of waiting for a tool result")
				}
				s.closeStream()
				if out.StopReason == "stop_sequence" && missingSequence && webTail && saved == "" {
					// Do not invent a quota stop or report an earlier progress
					// message as a final answer when verification is unavailable.
					out.StopReason, out.StopSequence = nativeContinuationPausedStop, nil
					return out, &NativeError{Status: 424, Code: nativeStopUnconfirmed, NoRetry: true, ContinuationPaused: true,
						Message: "The web stream stopped after an internal tool without a stop sequence. The final state could not be verified. Check the original conversation and do not resubmit tool results."}
				}
				if out.StopReason == "max_tokens" && emptyAnswer {
					return out, &NativeError{Status: 424, Code: "native_output_exhausted", NoRetry: true,
						Message: "Claude.ai exhausted this completion's output budget without returning new answer text or a client tool. Reducing the API max_tokens value cannot extend the website completion"}
				}
				if emptyAnswer && out.StopReason == "tool_use_limit" {
					return out, &NativeError{Status: 424, Code: "native_tool_use_limit", NoRetry: true,
						Message: "The upstream generation reached its tool-call limit without a usable answer"}
				}
				if emptyAnswer && (out.StopReason == "end_turn" || out.StopReason == "stop_sequence" &&
					(missingSequence || afterToolResult && saved != "stop_sequence")) {
					return out, nativeError(502, "native_empty_response", "Claude.ai ended the turn without answer text or public tool content. Check the upstream conversation for details.")
				}
				s.paused = out.StopReason == "pause_turn"
				return out, nil
			}
		}
	}
}

const nativeStopUnconfirmed = "native_stop_unconfirmed"

// Earlier progress text is not a final answer after a hidden website call.
func endsWithWebTool(blocks []NativeBlock) bool {
	for i := len(blocks) - 1; i >= 0; i-- {
		b := blocks[i]
		if b.WebInternal {
			return true
		}
		if b.Type == "thinking" || b.Type == "redacted_thinking" || b.Type == "text" && strings.TrimSpace(b.Text) == "" {
			continue
		}
		return false
	}
	return false
}

func (m *NativeManager) checkNativeSavedStop(ctx context.Context, s *nativeSession, out *NativeTurn, observe NativeObserver) (string, *NativeError) {
	reader, ok := s.backend.(interface {
		savedStopReason(context.Context, string) nativeSavedStop
	})
	if !ok || !s.parentKnown || s.parent == "" || ctx.Err() != nil {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// The SSE terminal packet can beat persistence of the exact assistant
	// message. Retry only the read, never a completion or its tool receipts.
	// A usage notice alone can also accompany a successful last answer.
	delays := [...]time.Duration{0, 150 * time.Millisecond, 450 * time.Millisecond, 900 * time.Millisecond}
	for attempt, delay := range delays {
		if delay > 0 {
			if attempt == 1 {
				observe.record(NativeObservation{Stage: "saved_stop_pending"})
			}
			select {
			case <-ctx.Done():
				observe.record(NativeObservation{Stage: "saved_stop_unconfirmed"})
				return "", nil
			case <-time.After(delay):
			}
		}
		saved := reader.savedStopReason(ctx, s.parent)
		if saved.pending && attempt+1 < len(delays) && ctx.Err() == nil {
			continue
		}
		now := time.Now().UTC()
		limit := nativeStopError(saved.reason)
		if limit != nil {
			limit.limitEvidence = &repository.UpstreamLimitEvidence{
				Signals:    []string{"saved.stop_reason=usage_limit"},
				PriorUsage: m.quotas.recentLimitUsage(s.account, s.model, now),
			}
		}
		if len(saved.messageLimit) > 0 {
			m.quotas.observeMessageLimit(s.account, s.model, saved.messageLimit, now)
		}
		if saved.reason == "" {
			break
		}
		if limit != nil {
			observe.record(NativeObservation{Stage: "saved_stop_usage_limit"})
			out.StopReason, out.StopSequence = saved.reason, nil
			s.closeStream()
		}
		return saved.reason, limit
	}
	observe.record(NativeObservation{Stage: "saved_stop_unconfirmed"})
	return "", nil
}

func (s *nativeSession) nativeTurnHasAnswer(blocks []NativeBlock) bool {
	if reader := s.quotaContextReader; reader != nil {
		return reader.receiptAccepted && nativeHasAnswer(blocks[reader.answerStart:])
	}
	return nativeHasAnswer(blocks)
}

func nativeHasAnswer(blocks []NativeBlock) bool {
	for _, b := range blocks {
		if b.WebInternal {
			continue
		}
		if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
			return true
		}
		if nativeToolBlock(b.Type) || ServerResultType(b.Type) {
			return true
		}
	}
	return false
}

// Keep validated tool arguments in bounded, valid UTF-8 SSE frames.
func emitNativeToolInput(emit func(NativeEvent), index int, block NativeBlock) {
	start := block
	start.Input = json.RawMessage(`{}`)
	emit(NativeEvent{Type: "start", Index: index, Block: start})
	for input := string(block.Input); input != ""; {
		n := min(len(input), 16<<10)
		for n < len(input) && !utf8.RuneStart(input[n]) {
			n--
		}
		emit(NativeEvent{Type: "delta", Index: index, Delta: map[string]any{"type": "input_json_delta", "partial_json": input[:n]}})
		input = input[n:]
	}
}

// Event framing supports CRLF, multi-line data, comments and arbitrary network
// chunk boundaries. The small channel applies backpressure while tools run.
func readNativeEventsObserved(ctx context.Context, body io.Reader, done chan struct{}, observe func(nativeWireEvent)) <-chan nativePacket {
	out := make(chan nativePacket, 2)
	go func() {
		if done != nil {
			defer close(done)
		}
		defer close(out)
		send := func(p nativePacket) bool {
			select {
			case out <- p:
				return true
			case <-ctx.Done():
				return false
			}
		}
		scanner := bufio.NewScanner(body)
		scanner.Buffer(make([]byte, 4096), 1<<20)
		var data []byte
		hasData := false
		eventName := ""
		var lastLimit json.RawMessage
		flush := func() bool {
			name := eventName
			eventName = ""
			if !hasData {
				return true
			}
			payload := data
			data, hasData = data[:0], false
			trimmed := bytes.TrimSpace(payload)
			if len(trimmed) == 0 {
				return true
			}
			if bytes.Equal(trimmed, []byte("[DONE]")) {
				return false
			}
			var event nativeWireEvent
			if err := json.Unmarshal(payload, &event); err != nil {
				send(nativePacket{err: nativeProtocolError("invalid JSON in upstream SSE event")})
				return false
			}
			if event.Type == "" {
				event.Type = name
			}
			if event.Type == "message_limit" {
				lastLimit = nil
				if len(event.MessageLimit) <= 32<<10 {
					lastLimit = event.MessageLimit
				}
			}
			if event.Type == "error" || nativeStopError(event.stopReason()) != nil {
				now := time.Now().UTC()
				event.captureWireLimit(payload, now)
				if event.limitEvidence != nil && len(lastLimit) > 0 {
					appendLimitNotice(event.limitEvidence, lastLimit, now)
				}
			}
			if event.Type == "" {
				send(nativePacket{err: nativeProtocolError("upstream SSE event is missing its type")})
				return false
			}
			if event.Type == "ping" {
				return true // Keepalive must not fill the buffer while a client tool runs.
			}
			if observe != nil {
				observe(event)
			}
			if event.Type == "message_limit" && observe != nil {
				return true
			}
			return send(nativePacket{event: event, size: len(payload)})
		}
		firstLine := true
		for scanner.Scan() {
			line := scanner.Bytes()
			if firstLine {
				line = bytes.TrimPrefix(line, []byte("\uFEFF"))
				firstLine = false
			}
			if len(line) == 0 {
				if !flush() {
					return
				}
				continue
			}
			field, value, _ := bytes.Cut(line, []byte(":"))
			switch string(field) {
			case "event":
				eventName = string(bytes.TrimSpace(value))
			case "data":
				if len(data)+len(value)+1 > 1<<20 {
					send(nativePacket{err: nativeProtocolError("SSE event exceeded 1 MiB")})
					return
				}
				if hasData {
					data = append(data, '\n')
				}
				data = append(data, bytes.TrimPrefix(value, []byte(" "))...)
				hasData = true
			}
		}
		if !flush() {
			return
		}
		if err := scanner.Err(); err != nil {
			send(nativePacket{err: err})
		}
	}()
	return out
}

// CancelUndeliveredTool closes only the completion that is still waiting for
// this call. A tool result already being submitted owns the session instead.
func (m *NativeManager) CancelUndeliveredTool(owner, id, callID string) {
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	if s == nil || s.owner != owner || !s.mu.TryLock() {
		return
	}
	defer s.mu.Unlock()
	if s.closed || !s.pending[callID] {
		return
	}
	m.rememberFailure(s, closedToolStreamFailure(&NativeError{
		Status: 409, Code: "native_tool_delivery_interrupted", Message: "The client connection closed during tool delivery",
	}), "tool_use", "")
	m.drop(s)
}

func (m *NativeManager) Cancel(owner, id string) error {
	m.mu.Lock()
	s := m.sessions[id]
	m.mu.Unlock()
	if s == nil {
		if m.resumeBackend != nil {
			removed, err := repository.RemoveNativeContinuation(context.Background(), owner, id, "")
			if err != nil {
				return nativeContinuationDatabaseError()
			}
			if removed {
				return nil
			}
		}
		return nativeError(404, "native_session_not_found", "Native session not found")
	}
	if s.owner != owner {
		return nativeError(404, "native_session_not_found", "Native session not found")
	}
	if !s.mu.TryLock() {
		return nativeError(409, "native_session_busy", "Cancel the active HTTP request before deleting its session")
	}
	defer s.mu.Unlock()
	if s.completed != nil {
		if _, err := repository.RemoveNativeContinuation(context.Background(), owner, id, ""); err != nil {
			return nativeContinuationDatabaseError()
		}
	}
	m.drop(s)
	return nil
}

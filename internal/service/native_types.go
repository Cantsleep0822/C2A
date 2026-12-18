package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	"claude2api/internal/repository"
)

const MaxNativeRequestBytes = 20 << 20

// NativeRequest contains actual tool schemas, never a textual tool protocol.
type NativeRequest struct {
	ResponseID, PreviousResponseID string
	NoResponseLink                 bool
	// Immutable ingress JSON is retained by reference for failure evidence.
	// Recovery may read the conversation fields through a scoped tool result.
	OriginalRequest                                 json.RawMessage               `json:"-"`
	RequestID                                       string                        `json:"-"`
	Observe                                         NativeObserver                `json:"-"`
	OutputLimit                                     *repository.NativeOutputLimit `json:"-"`
	InferredResultErrors                            int                           `json:"-"`
	UnavailableChecks                               int                           `json:"-"`
	Thinking                                        ThinkingOptions
	ContainerID                                     string
	Continue, CloseAfterTurn                        bool
	Owner, Model, ResumeID, HistoryID, Text, System string
	Images                                          [][]byte
	Tools                                           []map[string]any
	ToolsProvided, SystemProvided                   bool
	ClaudeCode, NoTools, PermissionCheck            bool `json:"-"`
	workflowReplyOnly                               bool
	Results                                         []NativeResult
	ResultContext, ResultFollowup, ResultSystem     string
	ResultInline                                    string // Trailing text in the same user message as the receipt.
	ResultInlineHead                                string `json:"-"` // First sibling block only, before joining any queued user text.
	ResultClientContext                             bool   `json:"-"`
	CLIUpdateAdapted                                bool   `json:"-"`
	SeparateUserTurn                                bool   `json:"-"` // A distinct Chat user message after the last tool receipt.
	HasToolHistory, Incremental                     bool
	Managed                                         map[string]ManagedNativeTool
	Freeform                                        NativeTextFormats
}

func (r *NativeRequest) HasResultContext() bool {
	return r.ResultContext != "" || r.ResultInline != "" || r.ResultFollowup != "" || r.ResultSystem != ""
}

// A nil pattern marks an unconstrained custom tool with one string argument.
type NativeTextFormats map[string]*regexp.Regexp

// Managed tools use upstream structured calls. The gateway dispatches remote
// tools and serves the read-only record for quota recovery.
type ManagedNativeTool interface {
	Call(context.Context, json.RawMessage) (any, bool, error)
	Identity() string
	ServerName() string
	ToolName() string
}

type NativeResult struct {
	Type    string `json:"type"`
	ID      string `json:"tool_use_id"`
	Content any    `json:"content"`
	IsError bool   `json:"is_error"`
}

type NativeBlock struct {
	Type           string                     `json:"type"`
	Text           string                     `json:"text,omitempty"`
	ID             string                     `json:"id,omitempty"`
	Name           string                     `json:"name,omitempty"`
	Input          json.RawMessage            `json:"input,omitempty"`
	Thinking       string                     `json:"thinking,omitempty"`
	Signature      string                     `json:"signature,omitempty"`
	Extra          map[string]json.RawMessage `json:"-"`
	Freeform       bool                       `json:"-"`
	InternalName   string                     `json:"-"`
	WebInternal    bool                       `json:"-"`
	unverifiedWeb  bool
	gatewaySearch  bool
	ToolBlocked    bool `json:"-"`
	approvalNotice string
	previewCount   int // Local display bookkeeping, never unmarshaled or sent upstream.
}

// Preserve server results, citations, file references, caller metadata and
// future block fields instead of silently discarding them during decoding.
func (b *NativeBlock) UnmarshalJSON(data []byte) error {
	type plain NativeBlock
	var value plain
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*b = NativeBlock(value)
	if err := json.Unmarshal(data, &b.Extra); err != nil {
		return err
	}
	for _, key := range []string{"type", "text", "id", "name", "input", "thinking", "signature"} {
		delete(b.Extra, key)
	}
	if len(b.Extra) == 0 {
		b.Extra = nil
	}
	return nil
}

func (b NativeBlock) MarshalJSON() ([]byte, error) {
	return json.Marshal(b.JSONFields())
}

// JSONFields retains undecoded values for tool inputs and optional metadata.
func (b NativeBlock) JSONFields() map[string]any {
	fields := make(map[string]any, len(b.Extra)+2)
	for key, value := range b.Extra {
		fields[key] = value
	}
	fields["type"] = b.Type
	if b.Text != "" || b.Type == "text" {
		fields["text"] = b.Text
	}
	if b.ID != "" {
		fields["id"] = b.ID
	}
	if b.Name != "" {
		fields["name"] = b.Name
	}
	if len(b.Input) != 0 {
		fields["input"] = b.Input
	}
	if b.Thinking != "" || b.Type == "thinking" {
		fields["thinking"] = b.Thinking
	}
	if b.Signature != "" {
		fields["signature"] = b.Signature
	}
	return fields
}

func (b *NativeBlock) Set(key string, value any) {
	if b.Extra == nil {
		b.Extra = map[string]json.RawMessage{}
	}
	b.Extra[key], _ = json.Marshal(value)
}

func (b NativeBlock) Field(key string) any {
	raw := b.Extra[key]
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var value any
	_ = json.Unmarshal(raw, &value)
	return value
}

// NativeEvent is independent of the public API's streaming syntax.
type NativeEvent struct {
	SessionID           string
	Account             string
	ConversationID      string
	ContinuationMode    string
	OmittedTools        []string
	Type                string
	Index               int
	Block               NativeBlock
	Delta               map[string]any
	Progress            string // Public website summary, separate from signed thinking.
	Metadata            map[string]json.RawMessage
	Handoff             NativeHandoffProgress
	WaitForVerification bool
	Previewed           bool
	WebSearchLimits     bool
}

type NativeHandoffProgress struct {
	Stage   string `json:"stage"`
	Attempt int    `json:"attempt"`
}

// NativeObserver receives diagnostic metadata separately from public events.
type NativeObserver func(NativeObservation)

type NativeObservation struct {
	Stage                string
	Reason               string
	Attempt              int
	Phase                string
	Status               int
	UpstreamError        string
	Validation           []string
	Page, Pages          int
	RecoveryBytes        int
	RecoveryMediaBytes   int
	RecoveryDecodedBytes int
	AcceptedTextBytes    int
	AcceptedImages       int
	RecoveryImages       int
	DeferredImages       int
	LimitSource          string
	CooldownSource       string
	ThrottleKind         string
	Concurrent           *repository.NativeAccountLoad
	LimitEvidence        *repository.UpstreamLimitEvidence
	LimitStage           string
	RetrySeconds         int
	ToolInputBytes       int
	RecoveryCause        string
	RecoveryTaskKind     string
	WebGeneration        *repository.NativeWebGeneration
}

func (observer NativeObserver) record(event NativeObservation) {
	if observer != nil {
		observer(event)
	}
}

type NativeTurn struct {
	ResponseID, PreviousResponseID string
	// This request failed before the model accepted any of its input.
	NoModelUsage              bool `json:"-"`
	ContinuationPhase         string
	SessionID                 string
	ConversationID            string
	Account                   string
	ContinuationMode          string
	QuotaSourceAccount        string
	QuotaSourceConversationID string
	QuotaPhase                string
	UpstreamQuotaObserved     bool
	HandoffAttempts           int
	HandoffMs                 int64
	TerminalTool              string
	Blocks                    []NativeBlock
	StopReason                string
	StopSequence              *string
	Metadata                  map[string]json.RawMessage
	Usage                     map[string]json.RawMessage
	OmittedTools              []string
	WebSearchLimits           bool
	managedToolRan            bool
	toolResultAccepted        bool
	generationStarted         bool
	unfinishedOutput          []int
}

// PlainCompletion has no tool delivery or side effect to protect on retry.
func (turn NativeTurn) PlainCompletion() bool {
	if turn.StopReason != "end_turn" || turn.TerminalTool != "" || turn.managedToolRan || turn.toolResultAccepted {
		return false
	}
	for _, block := range turn.Blocks {
		switch block.Type {
		case "text", "thinking", "redacted_thinking":
		default:
			return false
		}
	}
	return true
}

type NativeError struct {
	OriginalRequestID     string
	RecoveryBlockedReason string
	PreviousFailure       bool
	Status                int
	Code, Message         string
	RetryAfter            int
	NoRetry               bool
	QuotaPaused           bool
	ContinuationPaused    bool
	CauseCode             string
	CauseStatus           int
	QuotaPhase            string
	ContinuationPhase     string
	QuotaRetryAt          time.Time
	Details               map[string]int
	upstreamLabel         string
	limitStage            string
	throttleKind          string
	cooldownSource        string
	limitEvidence         *repository.UpstreamLimitEvidence
	upstreamValidation    []string
	setupDenial           nativeSetupStage
	setupAccountCheck     string
	setupAccountRevision  time.Time
	previousTurn          *NativeTurn
	quotaHints            []repository.AccountRateLimit
	quotaUsage            *repository.AccountUsage
}

func (e *NativeError) Error() string { return e.Message }

// LimitDetails exposes only fixed classifications. A provider delay and the
// gateway's own backoff can have the same duration but different meanings.
func (e *NativeError) LimitDetails() (kind, cooldownSource string) {
	return e.throttleKind, e.cooldownSource
}

// SetupDenial describes only a confirmed upstream refusal of a setup
// operation. A 403 during generation or tool delivery has different meaning.
func (e *NativeError) SetupDenial() (stage, label string) {
	if e.Status != http.StatusForbidden || e.Code != "upstream_access_denied" {
		return "", ""
	}
	switch e.setupDenial {
	case nativeThinkingSetup, nativeConversationSetup:
		return string(e.setupDenial), e.upstreamLabel
	default:
		return "", ""
	}
}

func (e *NativeError) IsPaused() bool { return e.QuotaPaused || e.ContinuationPaused }

func (e *NativeError) IsUpstreamQuota() bool {
	return (e.Status == http.StatusTooManyRequests && e.Code == "upstream_rate_limited") ||
		(e.CauseStatus == http.StatusTooManyRequests && e.CauseCode == "upstream_rate_limited")
}

func nativeError(status int, code, message string) error {
	return &NativeError{Status: status, Code: code, Message: message}
}

// SDKs use the standard error type; code retains the precise gateway diagnosis.
func (e *NativeError) APIType() string {
	switch e.Status {
	case 400, 409, 422, 424:
		return "invalid_request_error"
	case 401:
		return "authentication_error"
	case 403:
		return "permission_error"
	case 404:
		return "not_found_error"
	case 413:
		return "request_too_large"
	case 429:
		return "rate_limit_error"
	case 503, 529:
		return "overloaded_error"
	default:
		return "api_error"
	}
}

// NativeBackend is the cookie-authenticated Claude.ai transport. The stream
// belongs to the session, not the short-lived public HTTP request.
type NativeBackend interface {
	Open(context.Context, string, NativeRequest) (io.ReadCloser, error)
	Submit(context.Context, NativeResult) error
	Close()
}

type nativeWireEvent struct {
	Type         string         `json:"type"`
	Index        int            `json:"index"`
	ContentBlock NativeBlock    `json:"content_block"`
	Delta        map[string]any `json:"delta"`
	StopReason   string         `json:"stop_reason"`
	Message      struct {
		UUID      string                     `json:"uuid"`
		Model     string                     `json:"model"`
		Container json.RawMessage            `json:"container"`
		Usage     map[string]json.RawMessage `json:"usage"`
	} `json:"message"`
	Usage         map[string]json.RawMessage `json:"usage"`
	Error         struct{ Type string }      `json:"error"`
	MessageLimit  json.RawMessage            `json:"message_limit"`
	ToolUseID     string                     `json:"tool_use_id"`
	ApprovalKey   string                     `json:"approval_key"`
	quotaHints    []repository.AccountRateLimit
	quotaUsage    *repository.AccountUsage
	throttleKind  string
	limitEvidence *repository.UpstreamLimitEvidence
}

func nativeProtocolError(message string) error {
	return nativeError(502, "native_protocol_error", fmt.Sprintf("Claude.ai native stream protocol: %s; no prompt fallback was used", message))
}

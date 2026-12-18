package repository

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
)

const (
	maxBackgroundLogWrites    = 4
	maxBackgroundLogBodyBytes = 32 << 20
)

var apiLogWrites struct {
	sync.Mutex
	background, bodyBytes int
	pending               sync.WaitGroup
	closing               bool
}

// Invalidate the admin list only after a database mutation succeeds. Streams
// can finish long before their asynchronous audit writes become visible.
var logRevision atomic.Uint64
var logEpoch = strconv.FormatInt(time.Now().UnixNano(), 36) + "-"

func APILogRevision() string {
	return logEpoch + strconv.FormatUint(logRevision.Load(), 36)
}

// RecordAPICall accepts a finished audit record, with optional model usage.
// At capacity the caller writes its own record. No handler or raw request
// is queued, and detailed records keep their full redacted bodies on disk.
func RecordAPICall(entry APILog, usage *UsageRecord) {
	bodyBytes := len(entry.Request) + len(entry.Response)
	apiLogWrites.Lock()
	if db == nil || apiLogWrites.closing {
		apiLogWrites.Unlock()
		slog.Warn("[调用日志] 数据库未就绪或正在关闭，无法写入", "request_id", entry.RequestID, "endpoint", entry.Endpoint, "status", entry.StatusCode)
		return
	}
	background := apiLogWrites.background < maxBackgroundLogWrites && bodyBytes <= maxBackgroundLogBodyBytes-apiLogWrites.bodyBytes
	if background {
		apiLogWrites.background++
		apiLogWrites.bodyBytes += bodyBytes
	}
	apiLogWrites.pending.Add(1)
	apiLogWrites.Unlock()
	if entry.CreatedAt == "" {
		entry.CreatedAt = nowUTC()
	}
	write := func() {
		defer func() {
			if background {
				apiLogWrites.Lock()
				apiLogWrites.background--
				apiLogWrites.bodyBytes -= bodyBytes
				apiLogWrites.Unlock()
			}
			apiLogWrites.pending.Done()
		}()
		InsertAPILog(entry)
		if usage != nil {
			if err := InsertUsage(*usage); err != nil {
				slog.Error("[用量统计] 数据库写入失败", "request_id", entry.RequestID)
			}
		}
	}
	if background {
		go write()
	} else {
		write()
	}
}

// APILog 是 2api 调用日志。
type APILog struct {
	NativeDiagnostics         *NativeLogDiagnostics `json:"native_diagnostics,omitempty" gorm:"type:text;serializer:json"`
	NativeSessionID           string                `json:"native_session_id,omitempty"`
	ConversationID            string                `json:"conversation_id,omitempty"`
	StopReason                string                `json:"stop_reason,omitempty"`
	ContinuationMode          string                `json:"continuation_mode,omitempty"`
	ContinuationStatus        string                `json:"continuation_status,omitempty"`
	ContinuationPhase         string                `json:"continuation_phase,omitempty"`
	HandoffAttempts           int                   `json:"handoff_attempts,omitempty"`
	HandoffMs                 int64                 `json:"handoff_ms,omitempty"`
	QuotaSourceAccount        string                `json:"quota_source_account,omitempty"`
	QuotaSourceConversationID string                `json:"quota_source_conversation_id,omitempty"`
	QuotaPhase                string                `json:"quota_phase,omitempty"`
	UpstreamQuotaObserved     *bool                 `json:"upstream_quota_observed,omitempty"`
	CauseCode                 string                `json:"cause_code,omitempty"`
	CauseStatus               int                   `json:"cause_status,omitempty"`
	RequestID                 string                `json:"request_id" gorm:"index"`
	OriginalRequestID         string                `json:"original_request_id,omitempty"`
	ID                        int64                 `json:"id" gorm:"primaryKey"`
	CreatedAt                 string                `json:"created_at"`
	Endpoint                  string                `json:"endpoint"`
	Method                    string                `json:"method"`
	Path                      string                `json:"path"`
	Source                    string                `json:"source"`
	Model                     string                `json:"model"`
	Account                   string                `json:"account"`
	Stream                    bool                  `json:"stream"`
	Success                   bool                  `json:"success" gorm:"index"`
	StatusCode                int                   `json:"status_code" gorm:"index"`
	TransportStatusCode       int                   `json:"transport_status_code,omitempty"`
	InputTokens               int                   `json:"input_tokens"`
	OutputTokens              int                   `json:"output_tokens"`
	ThinkingTokens            *int                  `json:"thinking_tokens"`
	DurationMs                int64                 `json:"duration_ms"`
	FirstTokenMs              int64                 `json:"first_token_ms"`
	FirstUpstreamMs           int64                 `json:"first_upstream_ms,omitempty"`
	FirstReasoningMs          int64                 `json:"first_reasoning_ms,omitempty"`
	ThinkingBlockMs           int64                 `json:"thinking_block_ms,omitempty"`
	FirstSummaryMs            int64                 `json:"first_summary_ms,omitempty"`
	LastSummaryMs             int64                 `json:"last_summary_ms,omitempty"`
	SummaryUpdates            int                   `json:"summary_updates,omitempty"`
	FirstTextMs               int64                 `json:"first_text_ms,omitempty"`
	FirstToolMs               int64                 `json:"first_tool_ms,omitempty"`
	TPS                       float64               `json:"tps"`
	Error                     string                `json:"error"`
	Request                   json.RawMessage       `json:"request" gorm:"type:text;serializer:json"`
	Response                  string                `json:"response" gorm:"type:text"`
}

// NativeLogDiagnostics contains bounded metadata and excludes request content.
// A nil value keeps logs written before these measurements distinguishable.
type NativeLogDiagnostics struct {
	Ingress               *RequestIngress      `json:"ingress,omitempty"`
	RequestKind           string               `json:"request_kind,omitempty"`
	ReviewSubject         string               `json:"review_subject,omitempty"`
	ReviewDefaultEffort   bool                 `json:"review_default_effort,omitempty"`
	SetupDeniedStage      string               `json:"setup_denied_stage,omitempty"`
	Effort                string               `json:"effort,omitempty"`
	EffortField           string               `json:"effort_field,omitempty"`
	OutputLimit           *NativeOutputLimit   `json:"output_limit,omitempty"`
	WebGeneration         *NativeWebGeneration `json:"web_generation,omitempty"`
	FirstEventMs          int64                `json:"first_event_ms,omitempty"`
	FirstClientMs         int64                `json:"first_client_ms,omitempty"`
	ToolStartMs           int64                `json:"tool_start_ms,omitempty"`
	ToolReceivedMs        int64                `json:"tool_received_ms,omitempty"`
	ToolInputBytes        int                  `json:"tool_input_bytes,omitempty"`
	ToolValidatedMs       int64                `json:"tool_validated_ms,omitempty"`
	ToolResultCount       int                  `json:"tool_result_count,omitempty"`
	ToolResultErrors      int                  `json:"tool_result_errors,omitempty"`
	InferredResultErrors  int                  `json:"inferred_result_errors,omitempty"`
	UnavailableChecks     int                  `json:"unavailable_checks,omitempty"`
	Delivery              *StreamDelivery      `json:"delivery,omitempty"`
	BufferedOutput        bool                 `json:"buffered_output,omitempty"`
	BufferedToolOutput    bool                 `json:"buffered_tool_output,omitempty"`
	WebToolCalls          int                  `json:"web_tool_calls,omitempty"`
	WebToolErrors         int                  `json:"web_tool_errors,omitempty"`
	WebSearchLimits       bool                 `json:"web_search_limits,omitempty"`
	RecoveryBlockedReason string               `json:"recovery_blocked_reason,omitempty"`
	PreviousFailure       bool                 `json:"previous_failure,omitempty"`
	RecoveryBytes         int                  `json:"recovery_bytes,omitempty"`
	RecoveryMediaBytes    int                  `json:"recovery_media_bytes,omitempty"`
	RecoveryDecodedBytes  int                  `json:"recovery_decoded_bytes,omitempty"`
	RecoveryImages        int                  `json:"recovery_images,omitempty"`
	DeferredImages        int                  `json:"recovery_deferred_images,omitempty"`
	RecoveryAcceptedPages int                  `json:"recovery_accepted_pages,omitempty"`
	AcceptedTextBytes     int                  `json:"recovery_accepted_text_bytes,omitempty"`
	AcceptedImages        int                  `json:"recovery_accepted_images,omitempty"`
	RecoveryCause         string               `json:"recovery_cause,omitempty"`
	RecoveryTaskKind      string               `json:"recovery_task_kind,omitempty"`
	Timeline              []NativeLogMilestone `json:"timeline,omitempty"`
	TerminalTool          string               `json:"terminal_tool,omitempty"`
	TerminalWaitMs        int64                `json:"terminal_wait_ms,omitempty"`
	ReportedUsage         map[string]int64     `json:"reported_usage,omitempty"`
}

// StreamDelivery tracks flushed SSE frames, even when a canceled producer
// cannot supply a final turn. A flush is not a client acknowledgment.
type StreamDelivery struct {
	Frames         int   `json:"frames"`
	Bytes          int64 `json:"bytes"`
	LastFlushMs    int64 `json:"last_flush_ms"`
	ChatTextBytes  int64 `json:"chat_text_bytes,omitempty"`
	ReasoningBytes int64 `json:"reasoning_bytes,omitempty"`
	WriteFailed    bool  `json:"write_failed,omitempty"`
}

// RequestIngress measures the client-facing HTTP request. The native
// generation clock starts after binding and remains the basis for TPS.
type RequestIngress struct {
	RailwayRequestID string    `json:"railway_request_id,omitempty"`
	StartedAt        time.Time `json:"started_at"`
	ElapsedMs        int64     `json:"elapsed_ms"`
	BeforeNativeMs   *int64    `json:"before_native_ms,omitempty"`
	ReadMs           int64     `json:"read_ms"`
	DeclaredBytes    int64     `json:"declared_bytes"` // -1 when there is no Content-Length
	ReceivedBytes    int       `json:"received_bytes"`
	Failure          string    `json:"failure,omitempty"`
}

type NativeOutputLimit struct {
	Field string `json:"field"`
	Value int    `json:"value"`
}

type NativeWebGeneration struct {
	Workspace        string `json:"workspace,omitempty"`
	PromptBytes      int    `json:"prompt_bytes,omitempty"`
	PrefixBytes      int    `json:"prefix_bytes,omitempty"`
	ToolCount        int    `json:"tool_count,omitempty"`
	SearchPreference string `json:"search_preference,omitempty"`
	SearchDefault    bool   `json:"search_default,omitempty"`
	Model            string `json:"model"`
	Effort           string `json:"effort,omitempty"`
	Existing         bool   `json:"existing,omitempty"`
}

// Snapshot at a rejection. Only aggregate counts are retained.
type NativeAccountLoad struct {
	Other    int `json:"other"`
	Pending  int `json:"pending"`
	Stopping int `json:"stopping"`
}

// UpstreamLimitEvidence is restricted to fixed labels, bounded counters and
// normalized UTC deadlines. Never serialize the upstream headers or body.
type UpstreamLimitEvidence struct {
	PriorUsage         []LimitBucket `json:"prior_usage,omitempty"`
	BodyFormat         string        `json:"body_format,omitempty"`
	Signals            []string      `json:"signals,omitempty"`
	MessageHint        string        `json:"message_hint,omitempty"`
	RetryAfterSec      int           `json:"retry_after_sec,omitempty"`
	RetryAfterPresent  bool          `json:"retry_after_present,omitempty"`
	ShouldRetry        *bool         `json:"should_retry,omitempty"`
	Buckets            []LimitBucket `json:"buckets,omitempty"`
	RequestFingerprint string        `json:"request_fingerprint,omitempty"`
}

type LimitBucket struct {
	ObservedAt string   `json:"observed_at,omitempty"`
	Name       string   `json:"name"`
	Limit      *int64   `json:"limit,omitempty"`
	Remaining  *int64   `json:"remaining,omitempty"`
	Reset      string   `json:"reset,omitempty"`
	Status     string   `json:"status,omitempty"`
	Percent    *float64 `json:"percent,omitempty"`
}

type NativeLogMilestone struct {
	LimitEvidence  *UpstreamLimitEvidence `json:"limit_evidence,omitempty"`
	CooldownSource string                 `json:"cooldown_source,omitempty"`
	ThrottleKind   string                 `json:"throttle_kind,omitempty"`
	Concurrent     *NativeAccountLoad     `json:"concurrent,omitempty"`
	LimitStage     string                 `json:"limit_stage,omitempty"`
	LimitSource    string                 `json:"limit_source,omitempty"`
	RetrySeconds   int                    `json:"retry_seconds,omitempty"`
	Stage          string                 `json:"stage"`
	AtMs           int64                  `json:"at_ms"`
	Attempt        int                    `json:"attempt,omitempty"`
	Phase          string                 `json:"phase,omitempty"`
	Reason         string                 `json:"reason,omitempty"`
	Status         int                    `json:"status,omitempty"`
	UpstreamError  string                 `json:"upstream_error,omitempty"`
	Validation     []string               `json:"validation,omitempty"`
	Page           int                    `json:"page,omitempty"`
	Pages          int                    `json:"pages,omitempty"`
}

func GetAPILog(parent context.Context, id int64) (APILog, bool, error) {
	return findAPILog(parent, "id = ?", id)
}

// RequestID already has an index. Resolve a copy from a CLI error directly,
// without paging over or decoding unrelated request and response bodies.
func GetAPILogByRequestID(parent context.Context, requestID string) (APILog, bool, error) {
	return findAPILog(parent, "request_id = ?", requestID)
}

func findAPILog(parent context.Context, condition string, value any) (APILog, bool, error) {
	if db == nil {
		return APILog{}, false, errors.New("log database unavailable")
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	var out APILog
	err := readWithRetry(ctx, func() error {
		out = APILog{}
		return db.WithContext(ctx).Where(condition, value).First(&out).Error
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return APILog{}, false, nil
	}
	if err != nil {
		return APILog{}, false, err
	}
	return out, true, nil
}

type APILogFilter struct {
	Account, Model string
	StatusCode     int
	ErrorsOnly     bool
}

func LoadAPILogs(parent context.Context, limit, offset int, filter APILogFilter) ([]APILog, int64, error) {
	if db == nil {
		return nil, 0, errors.New("log database unavailable")
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	if limit <= 0 {
		limit = 50
	}
	limit = min(limit, 200)
	logs := []APILog{}
	var total int64
	query := db.WithContext(ctx).Model(&APILog{})
	if filter.ErrorsOnly {
		// A stream can fail after the HTTP headers have already been sent.
		query = query.Where("success = ?", false)
	}
	if filter.StatusCode != 0 {
		query = query.Where("status_code = ?", filter.StatusCode)
	}
	// instr treats user-supplied % and _ as literal characters.
	if filter.Account != "" {
		query = query.Where("instr(lower(account), lower(?)) > 0", filter.Account)
	}
	if filter.Model != "" {
		query = query.Where("instr(lower(model), lower(?)) > 0", filter.Model)
	}
	query = query.Session(&gorm.Session{})
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	err := query.Omit("Request", "Response").Order("id DESC").Limit(limit).Offset(max(0, offset)).Find(&logs).Error
	return logs, total, err
}

// InsertAPILog 写入调用日志。
func InsertAPILog(l APILog) {
	if db == nil {
		return
	}
	if l.CreatedAt == "" {
		l.CreatedAt = nowUTC()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.WithContext(ctx).Create(&l).Error; err != nil {
		// Do not log a database URL/token or the raw request body.
		slog.Error("[调用日志] 数据库写入失败", "request_id", l.RequestID, "endpoint", l.Endpoint, "status", l.StatusCode)
		return
	}
	logRevision.Add(1)
}

// ListAPILogs 返回调用日志。
func ListAPILogs(limit, offset int) []APILog {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db := db.WithContext(ctx)
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	var out []APILog
	if err := db.Omit("Request", "Response").Order("id DESC").Limit(limit).Offset(offset).Find(&out).Error; err != nil {
		return []APILog{}
	}
	return out
}

// CountAPILogs 返回日志数。
func CountAPILogs() int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db := db.WithContext(ctx)
	var n int64
	if err := db.Model(&APILog{}).Count(&n).Error; err != nil {
		return 0
	}
	return int(n)
}

func countLogDeletion(result *gorm.DB) int64 {
	if result.Error == nil && result.RowsAffected > 0 {
		logRevision.Add(1)
	}
	return result.RowsAffected
}

func DeleteAPILogs(ids []int64) int64 {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db := db.WithContext(ctx)
	return countLogDeletion(db.Delete(&APILog{}, ids))
}

func TrimAPILogs(keep int) int64 {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	db := db.WithContext(ctx)
	if keep == 0 {
		return countLogDeletion(db.Where("id > 0").Delete(&APILog{}))
	}
	var cutoff APILog
	if db.Select("id").Order("id DESC").Offset(keep).Take(&cutoff).Error != nil {
		return 0
	}
	return countLogDeletion(db.Where("id <= ?", cutoff.ID).Delete(&APILog{}))
}

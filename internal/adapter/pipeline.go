package adapter

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/internal/service"
	"claude2api/internal/utils"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	MaxAPIBodyBytes = service.MaxNativeRequestBytes
	defaultModel    = "claude-sonnet-4-6"
)

type Message struct {
	Role       string
	Content    string
	ToolCalls  []ToolCall
	ToolCallID string
	images     []string
}

type Runner interface {
	Complete(string, service.Prompt, func(string)) (service.CompletionResult, error)
}

// 调用链：协议 Handler -> 归一化 Message -> 构造 Prompt -> Runner -> 协议响应。
var runner Runner = service.Dispatcher{}

func bindRequest(c *gin.Context, out any) (json.RawMessage, error) {
	start := time.Now()
	ingress := &repository.RequestIngress{StartedAt: c.GetTime("api_started"), DeclaredBytes: c.Request.ContentLength}
	ingress.RailwayRequestID = railwayRequestID(c.Request.Header)
	if ingress.StartedAt.IsZero() {
		ingress.StartedAt = start
	}
	c.Set("api_ingress", ingress)
	raw, err := readAPIRequestBody(c)
	ingress.ReadMs, ingress.ReceivedBytes = time.Since(start).Milliseconds(), len(raw)
	if err == nil && ingress.DeclaredBytes > int64(len(raw)) {
		err = io.ErrUnexpectedEOF
	}
	if err == nil {
		err = c.Request.Context().Err()
	}
	if err != nil {
		ingress.Failure = bodyFailureCode(err)
		// Never parse, log or submit a partial request, even if a prefix
		// happened to be valid JSON.
		return nil, err
	}
	if err = json.Unmarshal(raw, out); err != nil {
		ingress.Failure = "invalid_request_json"
		return nil, err
	}
	c.Set("api_request", raw)
	return raw, nil
}

func readAPIRequestBody(c *gin.Context) ([]byte, error) {
	r := c.Request
	size := r.ContentLength
	if r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}
	if size > MaxAPIBodyBytes {
		return nil, &http.MaxBytesError{Limit: MaxAPIBodyBytes}
	}
	var reader io.Reader = r.Body
	ctrl := http.NewResponseController(c.Writer)
	now := time.Now()
	if ctrl.SetReadDeadline(now.Add(bodyIdleTimeout+bodyRenewInterval)) == nil {
		reader = &idleBodyReader{body: r.Body, ctrl: ctrl, renewed: now}
		defer ctrl.SetReadDeadline(time.Time{})
	}
	if size <= 0 {
		return io.ReadAll(reader)
	}
	// A declared length alone should not reserve a multi-megabyte buffer.
	// Collect a quarter in bounded segments, allocating only as bytes arrive.
	// The segments are copied just once, including on a short read.
	var segments [][]byte
	remaining := size / 4
	for size >= 256<<10 && remaining > 0 {
		chunk := min(remaining, 256<<10)
		part := bytes.NewBuffer(make([]byte, 0, int(chunk)+bytes.MinRead))
		n, err := part.ReadFrom(io.LimitReader(reader, chunk))
		segments = append(segments, part.Bytes())
		if err != nil || n < chunk {
			return bytes.Join(segments, nil), err
		}
		remaining -= n
	}
	// Keep the extra read to detect chunking errors. MaxBytesReader still
	// enforces the actual size even when Content-Length is unknown.
	b := bytes.NewBuffer(make([]byte, 0, int(size)+bytes.MinRead))
	for _, part := range segments {
		b.Write(part)
	}
	_, err := b.ReadFrom(reader)
	return b.Bytes(), err
}

func apiBindError(c *gin.Context, err error) {
	if handleBodyReadError(c) {
		return
	}
	apiError(c, http.StatusBadRequest, "无效请求体: "+err.Error())
}

func modelOrDefault(model string) string {
	model = service.CanonicalModel(model)
	if model == "" {
		return defaultModel
	}
	return model
}

func buildPrompt(messages []Message, images []string, tools []map[string]any, parallel bool, toolChoice json.RawMessage) (service.Prompt, error) {
	// The legacy renderer receives a freshly normalized slice. Strip transport
	// metadata once, retaining all caller instructions, including tool policy.
	for i := range messages {
		if nativeInstructionRole(messages[i].Role) {
			text := messages[i].Content
			messages[i].Content = service.NativeSystemInstructions(text, service.IsClaudeCodeInstructions(text))
		}
	}
	var prompt service.Prompt
	if len(tools) > 0 {
		prompt = buildToolPrompt(messages, tools, parallel)
		prompt.Text += toolChoiceInstruction(toolChoice)
	} else {
		var text strings.Builder
		for _, message := range messages {
			if message.Content == "" {
				continue
			}
			if text.Len() != 0 {
				text.WriteString("\n\n")
			}
			text.WriteString(message.Content)
		}
		prompt.Text = text.String()
	}
	var err error
	prompt.Images, err = prepareImages(images)
	return prompt, err
}

func runAndCollect(endpoint, model string, stream bool, prompt service.Prompt, emit func(string)) (string, repository.TextUsage, error) {
	start := time.Now()
	firstTokenMs := int64(0)
	firstSeen := false
	var output strings.Builder
	filter := outputFilter{stop: prompt.Stop, maxBytes: prompt.MaxTokens * 4}
	write := func(text string) {
		if text == "" {
			return
		}
		if !firstSeen {
			firstSeen = true
			firstTokenMs = time.Since(start).Milliseconds()
		}
		output.WriteString(text)
		if emit != nil {
			emit(text)
		}
	}
	res, err := runner.Complete(model, prompt, func(text string) {
		write(filter.push(text, false))
	})
	write(filter.push("", true))
	text := output.String()
	usage := logCompletion(endpoint, model, stream, prompt, text, res, err, start, firstTokenMs)
	return text, usage, err
}

func runNonStream(c *gin.Context, endpoint, model string, prompt service.Prompt) (string, repository.TextUsage, bool) {
	text, usage, err := runAndCollect(endpoint, model, false, prompt, nil)
	c.Set("api_logged", true)
	if err != nil {
		var native *service.NativeError
		if errors.As(err, &native) {
			nativeAPIError(c, native)
			return text, usage, false
		}
		code := http.StatusBadGateway
		var upstream *service.CompletionError
		if errors.As(err, &upstream) && upstream.StatusCode >= 400 {
			code = upstream.StatusCode
		}
		apiError(c, code, err.Error())
	}
	return text, usage, err == nil
}

func logCompletion(endpoint, model string, stream bool, prompt service.Prompt, output string, res service.CompletionResult, err error, start time.Time, firstTokenMs int64) repository.TextUsage {
	durationMs := time.Since(start).Milliseconds()
	record := repository.UsageRecord{Account: res.Account, Model: model}
	if res.Usage != nil {
		record = *res.Usage
	}
	record.CreatedAt, record.Endpoint = start.UTC(), endpoint
	record.Success = err == nil && res.Usage != nil && res.Usage.Success
	record.DurationMs, record.FirstTokenMs = durationMs, firstTokenMs
	if saveErr := repository.InsertUsage(record); saveErr != nil {
		slog.Error("[用量统计] 保存调用用量失败", "account", res.Account, "err", saveErr)
	}
	outputTokens := record.OutputTokens + record.ThinkingTokens
	log := repository.APILog{
		Endpoint: endpoint, Model: model, Account: res.Account, Stream: stream,
		Method: "POST", Path: "/v1/" + endpoint, Source: "api",
		Success: record.Success, StatusCode: res.StatusCode,
		InputTokens: record.InputTokens, OutputTokens: record.OutputTokens, ThinkingTokens: &record.ThinkingTokens,
		DurationMs: durationMs, FirstTokenMs: firstTokenMs,
	}
	if prompt.Thinking.Effort != "" {
		log.NativeDiagnostics = &repository.NativeLogDiagnostics{Effort: prompt.Thinking.Effort, EffortField: prompt.Thinking.EffortField}
	}
	if generationMs := durationMs - firstTokenMs; generationMs > 0 {
		log.TPS = float64(outputTokens) * 1000 / float64(generationMs)
	}
	if config.Get().DetailedAPILog {
		request, logErr := utils.RequestLog(prompt.RawRequest)
		if logErr != nil {
			slog.Error("[调用日志] 请求脱敏失败", "err", logErr)
		}
		log.Request, log.Response = request, utils.RedactMedia(output).(string)
	}
	if err != nil {
		log.Error = utils.RedactMedia(err.Error()).(string)
	}
	repository.InsertAPILog(log)
	return record.TextUsage
}

type outputFilter struct {
	stop              []string
	maxBytes, written int
	pending           string
	done              bool
}

func (f *outputFilter) push(text string, final bool) string {
	if f.done {
		return ""
	}
	f.pending += text
	cut := len(f.pending)
	stopAt, keep := -1, 0
	for _, stop := range f.stop {
		if stop == "" {
			continue
		}
		if i := strings.Index(f.pending, stop); i >= 0 {
			if stopAt < 0 || i < stopAt {
				stopAt = i
			}
		} else {
			keep = max(keep, len(stop)-1)
		}
	}
	if stopAt >= 0 {
		cut, f.done = stopAt, true
	} else if !final {
		cut = max(0, len(f.pending)-keep)
	}
	if f.maxBytes > 0 && cut > f.maxBytes-f.written {
		cut, f.done = max(0, f.maxBytes-f.written), true
	}
	for cut > 0 && !utf8.ValidString(f.pending[:cut]) {
		cut--
	}
	out := f.pending[:cut]
	f.pending, f.written = f.pending[cut:], f.written+cut
	if f.done {
		f.pending = ""
	}
	return out
}

type sseWriter struct {
	w            gin.ResponseWriter
	controller   *http.ResponseController
	writeTimeout time.Duration
	buf          bytes.Buffer
	frames       int
	bytesSent    int64
	lastFlush    time.Time
	textBytes    int64
	reasonBytes  int64
	err          error
}

func newSSE(c *gin.Context) *sseWriter {
	h := c.Writer.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-store, no-transform")
	h.Set("X-Accel-Buffering", "no")
	c.Writer.WriteHeader(http.StatusOK)
	var writer http.ResponseWriter = c.Writer
	// Gin's Flush discards the connection error. Write through Gin for
	// accounting, then flush the underlying HTTP connection.
	for {
		wrapper, ok := writer.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		writer = wrapper.Unwrap()
	}
	return &sseWriter{w: c.Writer, controller: http.NewResponseController(writer)}
}

func (s *sseWriter) write(prefix string, payload any) {
	if s.err != nil {
		return
	}
	// Encode appends a newline. Reuse one private frame per connection,
	// preserving the single Write + Flush boundary for every delta.
	s.buf.Reset()
	s.buf.WriteString(prefix)
	if err := json.NewEncoder(&s.buf).Encode(payload); err != nil {
		s.err = err
		return
	}
	s.buf.WriteByte('\n')
	s.frame(s.buf.Bytes())
	if s.buf.Cap() > 64<<10 {
		s.buf = bytes.Buffer{}
	}
}

func (s *sseWriter) frame(frame []byte) {
	if s.err != nil {
		return
	}
	if s.writeTimeout != 0 && s.controller.SetWriteDeadline(time.Now().Add(s.writeTimeout)) == nil {
		defer s.controller.SetWriteDeadline(time.Time{})
	}
	n, err := s.w.Write(frame)
	s.err = err
	if s.err == nil && n != len(frame) {
		s.err = io.ErrShortWrite
	}
	if s.err == nil {
		s.err = s.controller.Flush()
		if errors.Is(s.err, http.ErrNotSupported) {
			s.err = nil
		}
		if s.err == nil {
			s.frames++
			s.bytesSent += int64(n)
			s.lastFlush = time.Now()
		}
	}
}

func (s *sseWriter) delivery(start time.Time) *repository.StreamDelivery {
	if s == nil || s.frames == 0 && s.err == nil {
		return nil
	}
	d := &repository.StreamDelivery{
		Frames: s.frames, Bytes: s.bytesSent, WriteFailed: s.err != nil,
		ChatTextBytes: s.textBytes, ReasoningBytes: s.reasonBytes,
	}
	if !s.lastFlush.IsZero() {
		d.LastFlushMs = max(1, s.lastFlush.Sub(start).Milliseconds())
	}
	return d
}

func (s *sseWriter) data(payload any) { s.write("data: ", payload) }

func (s *sseWriter) event(name string, payload any) {
	s.write("event: "+name+"\ndata: ", payload)
}

func (s *sseWriter) done() {
	s.frame([]byte("data: [DONE]\n\n"))
}

func apiError(c *gin.Context, code int, msg string) {
	kind := "api_error"
	if code == 400 {
		kind = "invalid_request_error"
	}
	if code == 413 {
		kind = "request_too_large"
	}
	c.JSON(code, gin.H{"type": "error", "error": gin.H{"message": msg, "type": kind}, "request_id": c.GetString("request_id")})
}

func shortID() string { return strings.ReplaceAll(uuid.NewString(), "-", "")[:24] }

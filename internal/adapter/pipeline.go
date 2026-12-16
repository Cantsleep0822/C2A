package adapter

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/service"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	MaxAPIBodyBytes = service.MaxNativeRequestBytes
	defaultModel    = "claude-sonnet-4-6"
)

// Decode portable options alongside the endpoint-specific message list.
// A second, complete JSON map is needed only for idempotency fingerprints
// that must also cover unknown fields. Never copy conversation history here.
type nativeOptions struct {
	Tools               json.RawMessage `json:"tools"`
	MCPServers          json.RawMessage `json:"mcp_servers"`
	ToolChoice          json.RawMessage `json:"tool_choice"`
	PreviousResponseID  json.RawMessage `json:"previous_response_id"`
	Container           json.RawMessage `json:"container"`
	Thinking            json.RawMessage `json:"thinking"`
	Reasoning           json.RawMessage `json:"reasoning"`
	Effort              json.RawMessage `json:"effort"`
	ReasoningEffort     json.RawMessage `json:"reasoning_effort"`
	OutputConfig        json.RawMessage `json:"output_config"`
	OutputFormat        json.RawMessage `json:"output_format"`
	ResponseFormat      json.RawMessage `json:"response_format"`
	Text                json.RawMessage `json:"text"`
	MaxTokens           json.RawMessage `json:"max_tokens"`
	MaxOutputTokens     json.RawMessage `json:"max_output_tokens"`
	MaxCompletionTokens json.RawMessage `json:"max_completion_tokens"`
	Store               json.RawMessage `json:"store"`
	Conversation        json.RawMessage `json:"conversation"`
}

func (o *nativeOptions) fields(model string) map[string]json.RawMessage {
	fields := make(map[string]json.RawMessage)
	put := func(k string, v json.RawMessage) {
		if len(v) != 0 {
			fields[k] = v
		}
	}
	put("tools", o.Tools)
	put("mcp_servers", o.MCPServers)
	put("tool_choice", o.ToolChoice)
	put("previous_response_id", o.PreviousResponseID)
	put("container", o.Container)
	put("thinking", o.Thinking)
	put("reasoning", o.Reasoning)
	put("effort", o.Effort)
	put("reasoning_effort", o.ReasoningEffort)
	put("output_config", o.OutputConfig)
	put("output_format", o.OutputFormat)
	put("response_format", o.ResponseFormat)
	put("text", o.Text)
	put("max_tokens", o.MaxTokens)
	put("max_output_tokens", o.MaxOutputTokens)
	put("max_completion_tokens", o.MaxCompletionTokens)
	put("store", o.Store)
	put("conversation", o.Conversation)
	if strings.HasSuffix(strings.TrimSpace(model), "-thinking") {
		fields["model"], _ = json.Marshal(model)
	}
	return fields
}

type Message struct {
	Role       string
	Content    string
	HasCall    bool
	LastCallID string
	images     []string
}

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

func shortID() string { id := uuid.New(); return hex.EncodeToString(id[:12]) }

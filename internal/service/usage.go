package service

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/utils"

	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"
)

type usageReader struct {
	io.ReadCloser
	writer *io.PipeWriter
	done   chan struct{}
}

// CaptureAccountUsage 逐事件记录用量，原始响应字节保持不变。
func CaptureAccountUsage(body io.ReadCloser, record *repository.UsageRecord, inputTokens int, onFailure ...func(int, string, *repository.NativeLogDiagnostics)) io.ReadCloser {
	reader, writer := io.Pipe()
	stream := &usageReader{ReadCloser: body, writer: writer, done: make(chan struct{})}
	go func() {
		defer close(stream.done)
		defer reader.Close()
		decoder := ssestream.NewDecoder(&http.Response{Body: reader})
		var output, thinking strings.Builder
		flush := func() {
			record.OutputTokens += utils.EstimateTokens(output.String())
			record.ThinkingTokens += utils.EstimateTokens(thinking.String())
			output.Reset()
			thinking.Reset()
		}
		completed, failed := false, false
		failureStatus, failureCode := 502, "upstream_incomplete_stream"
		var diagnostic *repository.NativeLogDiagnostics
		for decoder.Next() {
			if len(decoder.Event().Data) == 0 {
				continue
			}
			var event struct {
				Type         string          `json:"type"`
				StopReason   string          `json:"stop_reason"`
				MessageLimit json.RawMessage `json:"message_limit"`
				Message      struct {
					Model string `json:"model"`
				} `json:"message"`
				Error struct {
					Type string `json:"type"`
				} `json:"error"`
				Delta struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					Thinking    string `json:"thinking"`
					PartialJSON string `json:"partial_json"`
					StopReason  string `json:"stop_reason"`
				} `json:"delta"`
			}
			if err := json.Unmarshal(decoder.Event().Data, &event); err != nil {
				slog.Warn("[账号用量] 解析失败", "email", record.Account)
				if !failed {
					failureCode = "upstream_invalid_stream"
				}
				failed = true
				continue
			}
			switch event.Type {
			case "message_start":
				record.Model = event.Message.Model
				record.InputTokens = inputTokens
			case "content_block_delta":
				switch event.Delta.Type {
				case "text_delta":
					output.WriteString(event.Delta.Text)
				case "thinking_delta":
					thinking.WriteString(event.Delta.Thinking)
				case "input_json_delta":
					output.WriteString(event.Delta.PartialJSON)
				}
				if record.FirstTokenMs == 0 && output.Len()+thinking.Len() > 0 {
					record.FirstTokenMs = time.Since(record.CreatedAt).Milliseconds()
				}
			case "content_block_stop":
				flush()
			case "message_delta", "message_stop":
				if event.Type == "message_stop" {
					completed = true
				}
				reason := event.Delta.StopReason
				if reason == "" {
					reason = event.StopReason
				}
				if mapped := nativeStopError(reason); mapped != nil {
					failed = true
					failureStatus, failureCode = mapped.Status, mapped.Code
					if diagnostic == nil {
						diagnostic = RecordMirrorLimit(record.Account, record.Model, "usage_limit", nil, decoder.Event().Data)
					}
				}
			case "error":
				failed = true
				if mapped, ok := nativeStreamError(event.Error.Type).(*NativeError); ok {
					failureStatus, failureCode = mapped.Status, mapped.Code
					if mapped.Code == "upstream_rate_limited" {
						diagnostic = RecordMirrorLimit(record.Account, record.Model, "stream_error", nil, decoder.Event().Data)
					}
				}
			}
			if len(event.MessageLimit) != 0 && record.Account != "" && (event.Type == "message_limit" || event.Type == "message_delta" || event.Type == "message_stop") {
				accountQuotas.observeMessageLimit(record.Account, record.Model, event.MessageLimit, time.Now().UTC())
			}
		}
		if err := decoder.Err(); err != nil {
			failed = true
			slog.Warn("[账号用量] 读取失败", "email", record.Account, "err", err)
		}
		flush()
		record.Success = completed && !failed
		if record.Success {
			accountQuotas.success(record.Account, record.Model, record.CreatedAt)
		}
		record.DurationMs = time.Since(record.CreatedAt).Milliseconds()
		if !record.Success && len(onFailure) > 0 && onFailure[0] != nil {
			if diagnostic != nil {
				diagnostic.Timeline[0].AtMs = record.DurationMs
			}
			onFailure[0](failureStatus, failureCode, diagnostic)
		}
		if record.Endpoint == "mirror" {
			if err := repository.InsertUsage(*record); err != nil {
				slog.Error("[用量统计] 保存镜像用量失败", "account", record.Account, "err", err)
			}
		}
	}()
	return stream
}

func (stream *usageReader) Read(p []byte) (int, error) {
	n, err := stream.ReadCloser.Read(p)
	if n > 0 {
		// 采集停止时仍继续透传，不能让用量记录中断对话。
		_, _ = stream.writer.Write(p[:n])
	}
	if err != nil {
		stream.writer.CloseWithError(err)
	}
	return n, err
}

func (stream *usageReader) Close() error {
	err := stream.ReadCloser.Close()
	stream.writer.Close()
	<-stream.done
	return err
}

package service

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/utils"
)

func TestCapturedCompletionUsage(t *testing.T) {
	body, err := os.ReadFile("testdata/completion.sse")
	if err != nil {
		t.Fatal(err)
	}
	for _, complete := range []bool{true, false} {
		input := body
		if !complete {
			input = body[:bytes.Index(body, []byte("event: message_stop"))]
		}
		record := &repository.UsageRecord{CreatedAt: time.Now().UTC()}
		stream := CaptureAccountUsage(io.NopCloser(iotest.OneByteReader(bytes.NewReader(input))), record, 7)
		output, err := io.ReadAll(stream)
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.Close(); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(input, output) {
			t.Fatal("采集改变了对话流")
		}
		if record.InputTokens != 7 || record.OutputTokens != utils.EstimateTokens("17 × 23 = **391**") || record.ThinkingTokens != 0 || record.Model != "claude-sonnet-4-6" || record.Success != complete {
			t.Fatalf("采集结果不符合真实样本，complete=%v record=%+v", complete, record)
		}
	}
}

func TestCapturedUsageLimitKeepsMirrorStreamIntact(t *testing.T) {
	input := "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"usage_limit\"}}\n\n" +
		"data: {\"type\":\"message_stop\"}\n\n"
	record := &repository.UsageRecord{CreatedAt: time.Now().UTC()}
	var status int
	var code string
	stream := CaptureAccountUsage(io.NopCloser(strings.NewReader(input)), record, 0, func(s int, c string) {
		status, code = s, c
	})
	body, err := io.ReadAll(stream)
	closeErr := stream.Close()
	if err != nil || closeErr != nil || string(body) != input || record.Success || status != 429 || code != "upstream_rate_limited" {
		t.Fatalf("quota outcome was lost or stream mutated: %q %v %v %+v %d %s", body, err, closeErr, record, status, code)
	}
}

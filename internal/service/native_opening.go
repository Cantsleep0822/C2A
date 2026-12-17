package service

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"time"
)

// A successful HTTP response can still carry an explicit quota rejection
// before the first generation event. Keep every byte for the normal reader.
func peekNativePrelude(body io.ReadCloser) (replayed io.ReadCloser, first nativeWireEvent, problem string) {
	reader := bufio.NewReaderSize(body, 4096)
	var replay bytes.Buffer
	var lineBuffer bytes.Buffer
	var rest io.Reader = reader
	defer func() {
		replayed = &nativeSourceReplayBody{Reader: io.MultiReader(bytes.NewReader(replay.Bytes()), rest), closer: body}
	}()
	var data []string
	var limitNotice json.RawMessage
	var quotaDelta *nativeWireEvent
	eventName := ""
	firstLine := true
	for replay.Len() <= 1<<20 {
		part, err := reader.ReadSlice('\n')
		replay.Write(part)
		lineBuffer.Write(part)
		if err != nil && err != bufio.ErrBufferFull {
			rest = nativeSourceReadFailure{cause: err}
			return nil, first, "SSE closed before identifying the new generation"
		}
		if replay.Len() > 1<<20 {
			break
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		line := lineBuffer.String()
		lineBuffer.Reset()
		text := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if firstLine {
			text = strings.TrimPrefix(text, "\uFEFF")
			firstLine = false
		}
		if text != "" {
			if value, ok := strings.CutPrefix(text, "event:"); ok {
				eventName = strings.TrimSpace(value)
			} else if value, ok := strings.CutPrefix(text, "data:"); ok {
				data = append(data, strings.TrimPrefix(value, " "))
			} else if text == "data" {
				data = append(data, "")
			}
			continue
		}
		name := eventName
		eventName = ""
		payload := strings.Join(data, "\n")
		data = nil
		if strings.TrimSpace(payload) == "" {
			continue
		}
		var event nativeWireEvent
		if json.Unmarshal([]byte(payload), &event) != nil {
			return nil, first, "SSE prelude is invalid"
		}
		if event.Type == "" {
			event.Type = name
		}
		switch event.Type {
		case "ping":
			continue
		case "message_limit":
			limitNotice = event.MessageLimit
			continue
		}
		if quotaDelta != nil && event.Type != "error" {
			// A stop reason in a delta is provisional until the next business
			// event ends the turn. Leave inconsistent sequences to the reader.
			reason := event.stopReason()
			if event.Type != "message_stop" || (reason != "" && nativeStopError(reason) == nil) || !nativeOpeningStopOnly(event) {
				return nil, *quotaDelta, ""
			}
			event.StopReason = quotaDelta.stopReason()
		}
		if event.Type == "error" || nativeStopError(event.stopReason()) != nil {
			now := time.Now().UTC()
			event.captureWireLimit([]byte(payload), now)
			if event.quotaUsage == nil {
				event.quotaUsage = parseMessageLimit(limitNotice, now)
			}
			if event.limitEvidence != nil && len(limitNotice) > 0 {
				appendLimitNotice(event.limitEvidence, limitNotice, now)
			}
		}
		if event.Type == "message_delta" && nativeStopError(event.stopReason()) != nil && nativeOpeningStopOnly(event) {
			quotaDelta = &event
			continue
		}
		if quotaDelta != nil {
			if event.Type != "error" && quotaDelta.limitEvidence != nil {
				event.limitEvidence = quotaDelta.limitEvidence
			}
			if len(event.quotaHints) == 0 {
				event.quotaHints = quotaDelta.quotaHints
			}
			if event.quotaUsage == nil {
				event.quotaUsage = quotaDelta.quotaUsage
			}
		}
		return nil, event, ""
	}
	return nil, first, "SSE prelude exceeded its bound"
}

func nativeOpeningStopOnly(event nativeWireEvent) bool {
	if event.Message.UUID != "" || nativeHasContainer(event.Message.Container) || event.ContentBlock.Type != "" {
		return false
	}
	if tokens := event.Usage["output_tokens"]; len(tokens) > 0 && string(tokens) != "0" {
		return false
	}
	if tokens := event.Message.Usage["output_tokens"]; len(tokens) > 0 && string(tokens) != "0" {
		return false
	}
	for key, value := range event.Delta {
		if key == "stop_reason" || (value == nil && (key == "stop_sequence" || key == "container")) {
			continue
		}
		return false
	}
	return true
}

func nativeOpeningQuota(event nativeWireEvent) *NativeError {
	var failure *NativeError
	switch event.Type {
	case "error":
		failure, _ = nativeStreamError(event.Error.Type).(*NativeError)
	case "message_stop":
		if nativeOpeningStopOnly(event) {
			failure = nativeStopError(event.stopReason())
		}
	}
	if failure == nil || !failure.IsUpstreamQuota() {
		return nil
	}
	failure.quotaHints, failure.quotaUsage, failure.throttleKind = event.quotaHints, event.quotaUsage, event.throttleKind
	failure.limitEvidence = event.limitEvidence
	if event.Type == "error" {
		failure.limitStage, failure.upstreamLabel = "stream_prelude", protocolLabel(event.Error.Type)
	} else {
		failure.limitStage = "usage_limit"
	}
	return failure
}

func checkNativeSourceOpeningQuota(body io.ReadCloser) (io.ReadCloser, error) {
	replayed, first, problem := peekNativePrelude(body)
	if problem == "" {
		if failure := nativeOpeningQuota(first); failure != nil {
			replayed.Close()
			return nil, failure
		}
	}
	return replayed, nil
}

func verifyNativeCandidateStart(body io.ReadCloser, model string) (io.ReadCloser, error) {
	replayed, event, problem := peekNativePrelude(body)
	if problem != "" {
		return nil, recoveryError("generation_unconfirmed", "Candidate "+problem)
	}
	if failure := nativeOpeningQuota(event); failure != nil {
		return nil, failure
	}
	switch event.Type {
	case "error":
		return nil, nativeStreamError(event.Error.Type)
	case "message_start":
		if event.Message.UUID == "" || event.Message.Model != "" && CanonicalModel(event.Message.Model) != CanonicalModel(model) {
			return nil, recoveryError("generation_unconfirmed", "Candidate model or assistant identity did not match")
		}
		return replayed, nil
	default:
		return nil, recoveryError("generation_unconfirmed", "Candidate emitted output before identifying the new generation")
	}
}

type nativeSourceReplayBody struct {
	io.Reader
	closer io.Closer
}

func (b *nativeSourceReplayBody) Close() error { return b.closer.Close() }

type nativeSourceReadFailure struct{ cause error }

func (r nativeSourceReadFailure) Read([]byte) (int, error) { return 0, r.cause }

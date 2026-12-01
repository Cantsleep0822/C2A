package service

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// A successful HTTP response is not yet an accepted generation. Inspect only
// prelude events, then replay their exact bytes into the usual SSE reader.
func verifyNativeForkStart(body io.ReadCloser, model string) (io.ReadCloser, error) {
	reader := bufio.NewReaderSize(body, 4096)
	var replay bytes.Buffer
	var lineBuffer bytes.Buffer
	var data []string
	eventName := ""
	for replay.Len() <= 1<<20 {
		part, err := reader.ReadSlice('\n')
		replay.Write(part)
		lineBuffer.Write(part)
		if replay.Len() > 1<<20 {
			return nil, forkError("generation_unconfirmed", "Candidate SSE prelude exceeded its bound")
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return nil, forkError("generation_unconfirmed", "Candidate SSE closed before accepting the new generation")
		}
		line := lineBuffer.String()
		lineBuffer.Reset()
		text := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if value, ok := strings.CutPrefix(text, "event:"); ok {
			eventName = strings.TrimSpace(value)
		}
		if value, ok := strings.CutPrefix(text, "data:"); ok {
			data = append(data, strings.TrimPrefix(value, " "))
		}
		if text != "" || len(data) == 0 {
			continue
		}
		var event struct {
			Type  string `json:"type"`
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
			Message struct {
				UUID  string `json:"uuid"`
				Model string `json:"model"`
			} `json:"message"`
		}
		if json.Unmarshal([]byte(strings.Join(data, "\n")), &event) != nil {
			return nil, forkError("generation_unconfirmed", "Candidate SSE prelude is invalid")
		}
		if event.Type == "" {
			event.Type = eventName
		}
		eventName = ""
		data = nil
		switch event.Type {
		case "ping", "message_limit":
			continue
		case "error":
			return nil, nativeStreamError(event.Error.Type)
		case "message_start":
			if event.Message.UUID == "" || event.Message.Model != "" && CanonicalModel(event.Message.Model) != CanonicalModel(model) {
				return nil, forkError("generation_unconfirmed", "Candidate model or assistant identity did not match")
			}
			return &nativeForkReplayBody{Reader: io.MultiReader(bytes.NewReader(replay.Bytes()), reader), closer: body}, nil
		default:
			return nil, forkError("generation_unconfirmed", "Candidate emitted output before identifying the new generation")
		}
	}
	return nil, forkError("generation_unconfirmed", "Candidate SSE prelude exceeded its bound")
}

type nativeForkReplayBody struct {
	io.Reader
	closer io.Closer
}

func (b *nativeForkReplayBody) Close() error { return b.closer.Close() }

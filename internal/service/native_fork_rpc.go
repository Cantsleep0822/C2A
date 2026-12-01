package service

// The web ConversationService is private, versioned and capability dependent.
// Keep it separate from the working legacy completion transport. These calls
// never change the source account's permissions or inject conversation text.
import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"strconv"
	"strings"

	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/google/uuid"
)

const nativeRPCPath = "/claudeai-rpc/anthropic.bard.api.v1alpha.ConversationService/"

type nativeMutation struct {
	SessionID string `json:"sessionId"`
	Version   string `json:"version"`
}

type nativeMutationAck struct {
	HighWaterMark nativeMutation  `json:"highWaterMark"`
	Applied       *bool           `json:"applied"`
	Error         json.RawMessage `json:"error"`
}

func forkError(code, message string) *NativeError {
	return &NativeError{Status: 409, Code: "native_fork_" + code, Message: message}
}

func (b *claudeNativeBackend) rpc(ctx context.Context, method string, payload []byte, stream bool) (io.ReadCloser, error) {
	base := b.baseURL
	if base == "" {
		base = claudeAIBaseURL
	}
	if stream {
		frame := make([]byte, 5, 5+len(payload))
		binary.BigEndian.PutUint32(frame[1:], uint32(len(payload)))
		payload = append(frame, payload...)
	}
	req, err := b.client.request(fhttp.MethodPost, base+nativeRPCPath+method, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req = req.WithContext(ctx)
	req.Header.Set("content-type", "application/json")
	if stream {
		req.Header.Set("content-type", "application/connect+json")
	}
	req.Header.Set("accept", req.Header.Get("content-type"))
	req.Header.Set("connect-protocol-version", "1")
	// Always use the actual target account's organization. Never substitute
	// the source org, actor_snapshot or forwarded identity headers.
	req.Header.Set("x-organization-uuid", b.client.orgUUID)
	req.Header.Set("anthropic-client-platform", "web_claude_ai")
	req.Header.Set("origin", claudeAIBaseURL)
	req.Header.Set("referer", claudeAIBaseURL+"/chat/"+b.conversation)
	resp, err := doUpstream(b.client.client, req)
	if err != nil {
		return nil, forkError("connection", "Native fork transport failed; source conversation retained")
	}
	if resp.StatusCode != 200 {
		defer resp.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
		if resp.StatusCode == 429 {
			return nil, upstreamResponseRejection(429, "native fork", resp.Header.Get("Retry-After"), data)
		}
		switch resp.StatusCode {
		case 401, 403:
			return nil, forkError("permission", "The target account cannot access this native conversation operation")
		case 404, 405, 501:
			return nil, forkError("unsupported", "Native conversation RPC is unavailable for this account or route")
		case 400, 409, 422:
			return nil, forkError("rejected", "Upstream rejected the native fork or its conversation version")
		default:
			return nil, forkError("upstream", fmt.Sprintf("Native fork RPC returned HTTP %d", resp.StatusCode))
		}
	}
	want := "application/json"
	if stream {
		want = "application/connect+json"
	}
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || media != want {
		resp.Body.Close()
		return nil, forkError("protocol", "Native RPC returned an unexpected content type")
	}
	return resp.Body, nil
}

func (b *claudeNativeBackend) performNativeAction(ctx context.Context, action map[string]any) (nativeMutation, bool, error) {
	id := nativeMutation{SessionID: "sess_c2a" + strings.ReplaceAll(uuid.NewString(), "-", ""), Version: "1"}
	action["header"] = map[string]any{"conversationId": b.conversation, "mutationId": id}
	data, err := json.Marshal(action)
	if err != nil {
		return id, false, err
	}
	body, err := b.rpc(ctx, "PerformAction", data, false)
	if err != nil {
		return id, false, err
	}
	defer body.Close()
	data, err = io.ReadAll(io.LimitReader(body, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return id, false, forkError("protocol", "Invalid native action response")
	}
	var response struct {
		Ack nativeMutationAck `json:"ack"`
	}
	if json.Unmarshal(data, &response) != nil {
		return id, false, forkError("protocol", "Invalid native action JSON")
	}
	done, err := matchingNativeAck(response.Ack, id)
	return id, done, err
}

func matchingNativeAck(ack nativeMutationAck, id nativeMutation) (bool, error) {
	if ack.HighWaterMark.SessionID != id.SessionID {
		return false, nil
	}
	version, err := strconv.ParseUint(ack.HighWaterMark.Version, 10, 64)
	want, _ := strconv.ParseUint(id.Version, 10, 64)
	if err != nil || version != want {
		return false, nil
	}
	if len(ack.Error) > 0 && string(ack.Error) != "null" {
		var details struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(ack.Error, &details) == nil {
			if failure := nativeRPCQuotaError(details.Error); failure != nil {
				return false, failure
			}
		}
		return false, forkError("mutation_rejected", "The native operation was accepted by HTTP but rejected by its mutation acknowledgement")
	}
	if ack.Applied != nil {
		if !*ack.Applied {
			return false, forkError("mutation_rejected", "The native operation was not applied")
		}
		return true, nil
	}
	return false, nil
}

func nativeRPCQuotaError(data json.RawMessage) *NativeError {
	var info struct {
		Type      string `json:"type"`
		RateLimit *struct {
			RetryAfter json.RawMessage `json:"retryAfterSeconds"`
		} `json:"rateLimit"`
	}
	if json.Unmarshal(data, &info) != nil || info.Type != "rate_limit_error" && info.RateLimit == nil {
		return nil
	}
	failure, _ := nativeStreamError("rate_limit_error").(*NativeError)
	if info.RateLimit != nil {
		value := strings.Trim(string(info.RateLimit.RetryAfter), "\"")
		if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 && seconds <= 31*24*3600 {
			failure.RetryAfter = seconds
		}
	}
	return failure
}

// A closed Timeline is normally a transport rotation, not an operation failure.
// Reconnect with the same mutation identity; never repeat PerformAction.
func (b *claudeNativeBackend) awaitNativeAck(ctx context.Context, id nativeMutation) error {
	data, _ := json.Marshal(map[string]any{"conversationId": b.conversation, "existingOnly": true, "outcomeAcks": true})
	for ctx.Err() == nil {
		body, err := b.rpc(ctx, "StreamTimeline", data, true)
		if err != nil {
			return err
		}
		done, err := readNativeAckFrames(body, id)
		body.Close()
		if err != nil || done {
			return err
		}
		if err = nativeForkPause(ctx, 100); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func readNativeAckFrames(body io.Reader, id nativeMutation) (bool, error) {
	return readNativeTimelineFrames(body, func(payload []byte) (bool, error) {
		var frame struct {
			Event struct {
				Ack    nativeMutationAck `json:"mutationAck"`
				Error  json.RawMessage   `json:"error"`
				Update struct {
					Acks []nativeMutationAck `json:"mutationAcks"`
				} `json:"update"`
			} `json:"event"`
		}
		if json.Unmarshal(payload, &frame) != nil {
			return false, forkError("protocol", "Invalid native Timeline JSON")
		}
		if len(frame.Event.Error) > 0 && string(frame.Event.Error) != "null" {
			if failure := nativeRPCQuotaError(frame.Event.Error); failure != nil {
				return false, failure
			}
			return false, forkError("stream_rejected", "Native Timeline reported an upstream error")
		}
		for _, ack := range append(frame.Event.Update.Acks, frame.Event.Ack) {
			if done, err := matchingNativeAck(ack, id); done || err != nil {
				return done, err
			}
		}
		return false, nil
	})
}

func readNativeTimelineFrames(body io.Reader, visit func([]byte) (bool, error)) (bool, error) {
	for {
		var header [5]byte
		if _, err := io.ReadFull(body, header[:]); err != nil {
			if err == io.EOF {
				return false, nil
			}
			return false, forkError("protocol", "Interrupted native Timeline frame")
		}
		n := binary.BigEndian.Uint32(header[1:])
		if n > 16<<20 || header[0]&^byte(3) != 0 {
			return false, forkError("protocol", "Invalid native Timeline frame")
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(body, payload); err != nil {
			return false, forkError("protocol", "Truncated native Timeline frame")
		}
		if header[0]&1 != 0 {
			zr, err := gzip.NewReader(bytes.NewReader(payload))
			if err != nil {
				return false, forkError("protocol", "Invalid compressed native Timeline frame")
			}
			payload, err = io.ReadAll(io.LimitReader(zr, (16<<20)+1))
			zr.Close()
			if err != nil || len(payload) > 16<<20 {
				return false, forkError("protocol", "Native Timeline frame exceeds limit")
			}
		}
		if header[0]&2 != 0 {
			var trailer struct {
				Error json.RawMessage `json:"error"`
			}
			if json.Unmarshal(payload, &trailer) != nil {
				return false, forkError("protocol", "Invalid native Timeline trailer")
			}
			if len(trailer.Error) > 0 && string(trailer.Error) != "null" {
				return false, forkError("stream_rejected", "Native Timeline ended with an upstream error")
			}
			return false, nil
		}
		if done, err := visit(payload); done || err != nil {
			return done, err
		}
	}
}

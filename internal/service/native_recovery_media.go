package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"strings"

	"claude2api/internal/utils"
)

const (
	nativeRecoveryRequestLimit      = 8 << 20 // Raw request retention between HTTP turns.
	nativeRecoveryMediaLimit        = 8 << 20 // Unique decoded image bytes.
	nativeRecoveryEncodedMediaLimit = (nativeRecoveryMediaLimit + 2) / 3 * 4
	nativeRecoveryReceiptLimit      = nativeQuotaContextLimit + nativeRecoveryEncodedMediaLimit
	nativeRecoveryMediaCount        = 32
)

// Images are supplied as actual image blocks in the recovery tool result, not
// base64 text inside JSON. Identical images in the transcript and receipts share
// one labeled block. Nothing is silently dropped when a bound is reached.
type nativeRecoveryMedia struct {
	blocks       []map[string]any
	deferred     nativeRecoveryImages
	seen         map[string]bool
	decodedBytes int
	encodedBytes int
}

type nativeRecoveryConversation struct {
	Messages any `json:"messages,omitempty"`
	Input    any `json:"input,omitempty"`
}

// Decode the caller transcript once. Round-tripping it and all accepted
// receipts through an intermediate JSON buffer used to copy both sets of
// base64 payloads several times. The decoded transcript is already detached.
func (media *nativeRecoveryMedia) conversation(raw []byte) (nativeRecoveryConversation, error) {
	var c nativeRecoveryConversation
	if len(raw) == 0 {
		return c, nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&c) != nil || len(bytes.TrimSpace(raw[d.InputOffset():])) != 0 {
		return c, errors.New("recovery_request_invalid")
	}
	var err error
	if c.Messages, err = media.visit(c.Messages, 1); err != nil {
		return c, err
	}
	c.Input, err = media.visit(c.Input, 1)
	return c, err
}

// The live receipt is immutable. Copy only its outer list when replacing
// top-level images. Other result types use the normal detached traversal.
func (media *nativeRecoveryMedia) receiptContent(content any) (any, error) {
	parts, ok := content.([]any)
	if !ok {
		return content, nil
	}
	var detached []any
	for i, part := range parts {
		block, _ := part.(map[string]any)
		if _, image := utils.APIImageSource(block); !image {
			continue
		}
		ref, err := media.visit(block, 4)
		if err != nil {
			return nil, err
		}
		if detached == nil {
			detached = append([]any(nil), parts...)
		}
		detached[i] = ref
	}
	if detached != nil {
		return detached, nil
	}
	return content, nil
}

func nativeRecoveryImageID(mime, data string) string {
	// Same historical digest, without making a full-size concatenated copy.
	h := sha256.New()
	h.Write([]byte(mime))
	h.Write([]byte{0})
	var chunk [8192]byte
	for len(data) > 0 {
		n := copy(chunk[:], data)
		h.Write(chunk[:n])
		data = data[n:]
	}
	return "image_" + hex.EncodeToString(h.Sum(nil))
}

func (media *nativeRecoveryMedia) extract(value any) (any, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, errors.New("recovery_record_invalid")
	}
	var decoded any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&decoded) != nil {
		return nil, errors.New("recovery_record_invalid")
	}
	return media.visit(decoded, 0)
}

func (media *nativeRecoveryMedia) visit(value any, depth int) (any, error) {
	if depth > 64 {
		return nil, errors.New("recovery_record_too_deep")
	}
	switch v := value.(type) {
	case map[string]any:
		if source, ok := utils.APIImageSource(v); ok {
			data, _ := source["data"].(string)
			mime, _ := source["media_type"].(string)
			if source["type"] != "base64" || data == "" || (mime != "image/png" && mime != "image/jpeg" && mime != "image/gif" && mime != "image/webp") {
				return nil, errors.New("recovery_media_unavailable")
			}
			id := nativeRecoveryImageID(mime, data)
			if !media.seen[id] {
				if len(media.seen) >= nativeRecoveryMediaCount {
					return nil, errors.New("recovery_media_limit")
				}
				remaining := nativeRecoveryMediaLimit - media.decodedBytes
				decoded := base64.NewDecoder(base64.StdEncoding, strings.NewReader(data))
				size, err := io.Copy(io.Discard, io.LimitReader(decoded, int64(remaining)+1))
				if err != nil {
					return nil, errors.New("recovery_media_unavailable")
				}
				if size > int64(remaining) {
					return nil, errors.New("recovery_media_limit")
				}
				if media.seen == nil {
					media.seen = map[string]bool{}
				}
				media.seen[id] = true
				media.decodedBytes += int(size)
				media.encodedBytes += len(data)
				media.blocks = append(media.blocks,
					map[string]any{"type": "text", "text": recoveryImageLabel + id},
					map[string]any{"type": "image", "source": maps.Clone(source)})
			}
			return map[string]any{"type": "recovery_image_reference", "image_id": id, "media_type": mime}, nil
		}
		if v["type"] == "image" || v["type"] == "image_url" || v["type"] == "input_image" || v["type"] == "document" || v["type"] == "input_file" {
			return nil, errors.New("recovery_media_unavailable")
		}
		for key, child := range v {
			if utils.ToolArgumentField(v, key) {
				continue
			}
			clean, err := media.visit(child, depth+1)
			if err != nil {
				return nil, err
			}
			v[key] = clean
		}
	case []any:
		for i, child := range v {
			clean, err := media.visit(child, depth+1)
			if err != nil {
				return nil, err
			}
			v[i] = clean
		}
	}
	return value, nil
}

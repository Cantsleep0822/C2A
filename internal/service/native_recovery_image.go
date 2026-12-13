package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"claude2api/internal/utils"
	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/google/uuid"
)

type nativeRecoveryImageReader interface {
	recoveryImage(context.Context, string) (map[string]any, error)
}

// Read only a file identity obtained from the authenticated source snapshot.
// Never follow a model-provided preview URL or fetch media from another origin.
func (b *claudeNativeBackend) recoveryImage(ctx context.Context, id string) (map[string]any, error) {
	if _, err := uuid.Parse(id); err != nil {
		return nil, errors.New("source_media_not_portable")
	}
	base := b.baseURL
	if base == "" {
		base = claudeAIBaseURL
	}
	target := fmt.Sprintf("%s/api/%s/files/%s/preview", base, b.client.orgUUID, id)
	req, err := b.client.request(fhttp.MethodGet, target, nil)
	if err != nil {
		return nil, errors.New("source_media_unavailable")
	}
	resp, err := doUpstream(b.client.client, req.WithContext(ctx))
	if err != nil {
		return nil, errors.New("source_media_unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("source_media_unavailable")
	}
	const rawLimit = nativeRecoveryMediaLimit
	data, err := io.ReadAll(io.LimitReader(resp.Body, rawLimit+1))
	if err != nil || len(data) == 0 {
		return nil, errors.New("source_media_unavailable")
	}
	if len(data) > rawLimit {
		return nil, errors.New("recovery_media_limit")
	}
	mime := http.DetectContentType(data)
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		return nil, errors.New("source_media_not_portable")
	}
	return map[string]any{"type": "image", "source": map[string]any{
		"type": "base64", "media_type": mime, "data": base64.StdEncoding.EncodeToString(data),
	}}, nil
}

type nativeSourceMedia struct {
	reader        nativeRecoveryImageReader
	images        map[string]map[string]any
	bytes         int
	ingress       json.RawMessage
	requestImages map[string]map[string]any
	receiptImages map[string]string
}

// Bind the image hash to its exact position in an accepted tool receipt.
// Only image receipts pay for hashing. Do not store the payload, a preview
// URL, or a filename as an identity. The parent checkpoint scopes this map.
func receiptImageKey(call string, index int) string {
	return systemDigest(call + "\x00" + strconv.Itoa(index))
}

func rememberReceiptImages(known map[string]string, result NativeResult) map[string]string {
	if result.ID == "" || len(known) >= nativeRecoveryMediaCount {
		return known
	}
	remember := func(index int, part map[string]any) {
		if part["type"] != "image" || len(known) >= nativeRecoveryMediaCount {
			return
		}
		source, ok := utils.APIImageSource(part)
		if !ok || source["type"] != "base64" {
			return
		}
		mime, _ := source["media_type"].(string)
		data, _ := source["data"].(string)
		if mime == "" || data == "" || len(data) > nativeRecoveryEncodedMediaLimit {
			return
		}
		if known == nil {
			known = make(map[string]string)
		}
		known[receiptImageKey(result.ID, index)] = nativeRecoveryImageID(mime, data)
	}
	switch blocks := result.Content.(type) {
	case []any:
		for i, block := range blocks {
			part, _ := block.(map[string]any)
			remember(i, part)
		}
	case []map[string]any:
		for i, part := range blocks {
			remember(i, part)
		}
	}
	return known
}

func (m *nativeSourceMedia) indexRequestImages() {
	if len(m.ingress) != 0 {
		// Prefer the authenticated request's exact image over a preview read.
		// The previous record's content hash must match the caller's bytes.
		var request struct{ Messages, Input any }
		var media nativeRecoveryMedia
		dec := json.NewDecoder(bytes.NewReader(m.ingress))
		dec.UseNumber()
		if dec.Decode(&request) == nil {
			if _, err := media.visit([]any{request.Messages, request.Input}, 0); err == nil {
				m.requestImages = make(map[string]map[string]any, len(media.seen))
				for i := 0; i < len(media.blocks); i += 2 {
					text, _ := media.blocks[i]["text"].(string)
					m.requestImages[text] = media.blocks[i+1]
				}
			}
		}
		m.ingress = nil
	}
}

func (m *nativeSourceMedia) recordedImage(ctx context.Context, part map[string]any, label string) (map[string]any, error) {
	const prefix = "Recovery image reference: "
	id, ok := strings.CutPrefix(label, prefix+"image_")
	if !ok || len(id) != 64 {
		return nil, errors.New("source_recovery_record_invalid")
	}
	image := part
	if source, inline := utils.APIImageSource(part); !inline || source["type"] != "base64" {
		fileID, _ := part["file_uuid"].(string)
		if _, err := uuid.Parse(fileID); err != nil {
			return nil, errors.New("source_media_not_portable")
		}
		m.indexRequestImages()
		if original := m.requestImages[label]; original != nil {
			return original, nil
		}
		var err error
		image, err = m.image(ctx, part)
		if err != nil {
			return nil, err
		}
	}
	source, _ := utils.APIImageSource(image)
	mime, _ := source["media_type"].(string)
	data, _ := source["data"].(string)
	if data == "" || label != prefix+nativeRecoveryImageID(mime, data) {
		return nil, errors.New("source_image_digest_mismatch")
	}
	return image, nil
}

func (m *nativeSourceMedia) image(ctx context.Context, block map[string]any) (map[string]any, error) {
	id, _ := block["file_uuid"].(string)
	if id == "" || m.reader == nil {
		return nil, errors.New("source_media_not_portable")
	}
	if image := m.images[id]; image != nil {
		return image, nil
	}
	if len(m.images) >= nativeRecoveryMediaCount {
		return nil, errors.New("recovery_media_limit")
	}
	image, err := m.reader.recoveryImage(ctx, id)
	if err != nil {
		return nil, err
	}
	source, _ := image["source"].(map[string]any)
	data, _ := source["data"].(string)
	if data == "" {
		return nil, errors.New("source_media_unavailable")
	}
	m.bytes += base64.StdEncoding.DecodedLen(len(data)) - (len(data) - len(strings.TrimRight(data, "=")))
	if m.bytes > nativeRecoveryMediaLimit {
		return nil, errors.New("recovery_media_limit")
	}
	if m.images == nil {
		m.images = map[string]map[string]any{}
	}
	m.images[id] = image
	return image, nil
}

func (m *nativeSourceMedia) result(ctx context.Context, block *NativeBlock) error {
	if nativeWebTextResult(*block) {
		return nil
	}
	parts, ok := block.Field("content").([]any)
	if !ok || len(parts) == 0 {
		return errors.New("source_media_not_portable")
	}
	for i, value := range parts {
		part, ok := value.(map[string]any)
		if !ok {
			return errors.New("source_media_not_portable")
		}
		switch part["type"] {
		case "text":
			if _, ok := part["text"].(string); !ok {
				return errors.New("source_history_incomplete")
			}
		case "image":
			// The provider may transcode an image when generating a preview.
			// Use the caller's byte-identical original when the checkpoint
			// confirms both the receipt and the position. Never guess by order.
			id, _ := block.Field("tool_use_id").(string)
			if id != "" && len(m.receiptImages) != 0 {
				if digest := m.receiptImages[receiptImageKey(id, i)]; digest != "" {
					image, err := m.recordedImage(ctx, part, "Recovery image reference: "+digest)
					if err != nil {
						return err
					}
					parts[i] = image
					continue
				}
			}
			// Some saved results retain the actual inline block.
			if src, ok := utils.APIImageSource(part); ok && src["type"] == "base64" {
				if data, _ := src["data"].(string); data != "" {
					continue
				}
			}
			image, err := m.image(ctx, part)
			if err != nil {
				return err
			}
			parts[i] = image
		default:
			return errors.New("source_media_not_portable")
		}
	}
	block.Set("content", parts)
	return nil
}

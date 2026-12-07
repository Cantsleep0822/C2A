package service

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"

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
	const rawLimit = nativeRecoveryMediaLimit * 3 / 4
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
	reader nativeRecoveryImageReader
	images map[string]map[string]any
	bytes  int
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
	m.bytes += len(data)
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

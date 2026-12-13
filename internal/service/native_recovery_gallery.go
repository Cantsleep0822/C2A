package service

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

// Only the active completion owns the indexed originals. Cursors never
// resolve to a filename, URL, arbitrary cache entry or another session.
type nativeRecoveryImages map[string][]map[string]any

const recoveryImageLabel = "Recovery image reference: "

func (m *nativeRecoveryMedia) indexHistoricalReads(value any) {
	record, _ := value.(map[string]any)
	receipts, _ := record["receipts"].([]any)
	// Count references after transcript deduplication. An image also present
	// in a user message, other result, or verified source must remain inline.
	refs := make(map[string]int)
	var visit func(any)
	visit = func(v any) {
		switch item := v.(type) {
		case map[string]any:
			if item["type"] == "recovery_image_reference" {
				id, _ := item["image_id"].(string)
				refs[id]++
			}
			for _, child := range item {
				visit(child)
			}
		case []any:
			for _, child := range item {
				visit(child)
			}
		}
	}
	visit(record)
	// Preserve the two most recent visual observations at full resolution.
	// Restrict lazy access to older, successful, single-image Read receipts.
	// The original labels, call arguments, ordering and results stay in JSON.
	var ids []string
	for _, entry := range receipts {
		r, _ := entry.(map[string]any)
		call, _ := r["tool_call"].(map[string]any)
		parts, _ := r["content"].([]any)
		if r["delivery"] != nativeReceiptAccepted || r["is_error"] != false ||
			call["type"] != "tool_use" || call["name"] != "Read" || len(parts) != 1 {
			continue
		}
		ref, _ := parts[0].(map[string]any)
		id, _ := ref["image_id"].(string)
		if ref["type"] == "recovery_image_reference" && m.seen[id] {
			ids = append(ids, id)
		}
	}
	if len(ids) <= 4 {
		return
	}
	cursors := map[string]string{}
	byID := map[string]string{}
	for _, id := range ids[:len(ids)-2] {
		if refs[id] == 1 {
			cursor := "img" + strconv.Itoa(len(cursors)+1)
			cursors[cursor], byID[id] = id, cursor
		}
	}
	if len(cursors) == 0 {
		return
	}
	m.deferred = make(nativeRecoveryImages, len(cursors))
	var eager []map[string]any
	for i := 0; i < len(m.blocks); i += 2 {
		label, _ := m.blocks[i]["text"].(string)
		if key := byID[strings.TrimPrefix(label, recoveryImageLabel)]; key != "" {
			m.deferred[key] = []map[string]any{m.blocks[i], m.blocks[i+1]}
		} else {
			eager = append(eager, m.blocks[i], m.blocks[i+1])
		}
	}
	record["image_cursors"] = cursors
	m.blocks = eager
}

func recoveryImageCursor(input json.RawMessage) string {
	var args map[string]string
	if len(input) > 128 || json.Unmarshal(input, &args) != nil || len(args) != 1 {
		return ""
	}
	return args["cursor"]
}

func (s *nativeSession) serveRecoveryImage(ctx context.Context, call NativeBlock, observe NativeObserver) error {
	cursor := recoveryImageCursor(call.Input)
	pair := s.recoveryImages[cursor]
	if len(pair) != 2 || ctx.Err() != nil {
		return nativeProtocolError("unknown or already consumed recovery image cursor")
	}
	delete(s.recoveryImages, cursor)
	if err := s.backend.Submit(ctx, NativeResult{ID: call.ID, Content: pair}); err != nil {
		return err
	}
	label, _ := pair[0]["text"].(string)
	observe.record(NativeObservation{Stage: "recovery_image_accepted", AcceptedImages: 1, AcceptedTextBytes: len(label)})
	return nil
}

// On a later checkpoint restore, bind optional reads to the original
// manifest. For unread images require the caller's digest-matched original.
// Never accept a preview just because its order or filename looks right.
func (h *nativeRecoveryPageHistory) loadImageIndex() error {
	if h.cursors != nil {
		return nil
	}
	var saved struct {
		Images map[string]string `json:"image_cursors"`
	}
	if json.Unmarshal([]byte(h.record.String()), &saved) != nil ||
		len(h.images)+len(saved.Images) > nativeRecoveryMediaCount {
		return errors.New("source_recovery_record_invalid")
	}
	h.cursors = make(map[string]string, len(saved.Images))
	seen := make(map[string]bool)
	for i := 1; i <= len(saved.Images); i++ {
		key := "img" + strconv.Itoa(i)
		id := saved.Images[key]
		if !strings.HasPrefix(id, "image_") || len(id) != 70 || seen[id] {
			return errors.New("source_recovery_record_invalid")
		}
		if _, err := hex.DecodeString(id[6:]); err != nil {
			return errors.New("source_recovery_record_invalid")
		}
		seen[id], h.cursors[key] = true, id
	}
	return nil
}

func (h *nativeRecoveryPageHistory) keepImage(ctx context.Context, call, result NativeBlock, media *nativeSourceMedia) error {
	if err := h.loadImageIndex(); err != nil {
		return err
	}
	cursor := recoveryImageCursor(call.Input)
	id := h.cursors[cursor]
	var pair []map[string]any
	if id == "" || result.Name != call.Name || result.Field("is_error") != false ||
		result.Field("tool_origin") == "first_party" ||
		json.Unmarshal(result.Extra["content"], &pair) != nil || len(pair) != 2 ||
		pair[0]["type"] != "text" || pair[0]["text"] != recoveryImageLabel+id || pair[1]["type"] != "image" {
		return errors.New("source_recovery_record_invalid")
	}
	image, err := media.recordedImage(ctx, pair[1], recoveryImageLabel+id)
	if err != nil {
		return err
	}
	h.images = append(h.images, image)
	delete(h.cursors, cursor)
	return nil
}

func (h *nativeRecoveryPageHistory) restoreUnreadImages(media *nativeSourceMedia) error {
	if !strings.Contains(h.record.String(), `"image_cursors"`) {
		return nil
	}
	if err := h.loadImageIndex(); err != nil {
		return err
	}
	if len(h.cursors) != 0 {
		media.indexRequestImages()
	}
	for i := 1; i <= nativeRecoveryMediaCount; i++ {
		id := h.cursors["img"+strconv.Itoa(i)]
		if id == "" {
			continue
		}
		image := media.requestImages[recoveryImageLabel+id]
		if image == nil {
			return errors.New("source_media_unavailable")
		}
		h.images = append(h.images, image)
	}
	return nil
}

// A cursor is local to one generation. Once all images are restored as
// digest-labelled blocks, don't advertise old cursor numbers in nested
// history, where they could name different images on a later handoff.
func (h *nativeRecoveryPageHistory) archivedRecord() (json.RawMessage, error) {
	raw := json.RawMessage(h.record.String())
	if h.cursors == nil {
		return raw, nil
	}
	var record map[string]json.RawMessage
	if json.Unmarshal(raw, &record) != nil {
		return nil, errors.New("source_recovery_record_invalid")
	}
	delete(record, "image_cursors")
	return json.Marshal(record)
}

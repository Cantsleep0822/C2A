package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

const nativeRecoveryPageBytes = 64 << 10

// Keep each tool receipt small: at most one original image and one bounded
// UTF-8 text fragment. Every byte remains present, in order, and the model
// cannot use client tools before acknowledging all pages.
func nativeRecoveryPages(evidence []byte, media []map[string]any) [][]map[string]any {
	var pages [][]map[string]any
	for len(evidence) > 0 || len(media) > 0 {
		var page []map[string]any
		if len(evidence) > 0 {
			end := min(len(evidence), nativeRecoveryPageBytes)
			for end < len(evidence) && !utf8.RuneStart(evidence[end]) {
				end--
			}
			page = append(page, map[string]any{"type": "text", "text": string(evidence[:end])})
			evidence = evidence[end:]
		}
		if len(media) > 0 {
			end := min(2, len(media)) // A reference label followed by its image.
			page = append(page, media[:end]...)
			media = media[end:]
		}
		pages = append(pages, page)
	}
	if len(pages) == 0 {
		pages = append(pages, nil)
	}
	for i := range pages {
		header := nativeRecoveryPageHeader(i+1, len(pages))
		pages[i] = append([]map[string]any{{"type": "text", "text": header}}, pages[i]...)
	}
	return pages
}

func nativeRecoveryPageHeader(page, total int) string {
	next := "All pages are now supplied. Continue the original task using these historical records."
	if page < total {
		next = "Read the next page with read_recovery_record and cursor " + strconv.Quote(strconv.Itoa(page+1)) + " before any task action."
	}
	return fmt.Sprintf("Recovery record page %d of %d. Concatenate text fragments in page order to obtain the complete JSON record. Image references retain their original labels. %s", page, total, next)
}

func nativeRecoveryPageInput(input json.RawMessage, page int) bool {
	var args map[string]json.RawMessage
	if json.Unmarshal(input, &args) != nil || args == nil {
		return false
	}
	if page == 1 {
		return len(args) == 0
	}
	var cursor string
	return len(args) == 1 && json.Unmarshal(args["cursor"], &cursor) == nil && cursor == strconv.Itoa(page)
}

// Only the gateway's real recovery opener can introduce private page reads.
// Its generated evidence is data, and its old cursor calls cannot run again.
func nativeRecoveryOpener(block NativeBlock) bool {
	if block.Type != "text" {
		return false
	}
	start, end := nativeInstructionsStart, nativeInstructionsEnd
	if strings.HasPrefix(block.Text, "API request instructions:\n") {
		// Conversations retained by older releases included these two labels.
		start, end = "API request instructions:\n"+start, end+"API conversation:\n"
	}
	instructions, ok := strings.CutPrefix(block.Text, start)
	if !ok {
		return false
	}
	instructions, ok = strings.CutSuffix(instructions, end+nativeQuotaContextPrompt)
	return ok && (instructions == nativeQuotaContextInstruction ||
		strings.HasSuffix(instructions, "\n\n"+nativeQuotaContextInstruction) ||
		strings.Contains("\n\n"+instructions, "\n\n"+nativeQuotaContextInstruction+"\n\n"))
}

type nativeRecoveryPageHistory struct {
	pages, received int
	record          strings.Builder
	images          []map[string]any
}

func (h *nativeRecoveryPageHistory) complete() bool {
	return h.pages > 0 && h.received == h.pages
}

func (h *nativeRecoveryPageHistory) keep(ctx context.Context, call, result NativeBlock, media *nativeSourceMedia) error {
	page := h.received + 1
	var parts []map[string]any
	if h.complete() || result.Name != call.Name || result.Field("is_error") != false ||
		result.Field("tool_origin") == "first_party" || !nativeRecoveryPageInput(call.Input, page) ||
		json.Unmarshal(result.Extra["content"], &parts) != nil || len(parts) < 2 || len(parts) > 4 {
		return errors.New("source_recovery_record_invalid")
	}
	var number, total int
	header, _ := parts[0]["text"].(string)
	if n, _ := fmt.Sscanf(header, "Recovery record page %d of %d.", &number, &total); n != 2 ||
		parts[0]["type"] != "text" || number != page || total < page || total > nativeQuotaContextLimit/nativeRecoveryPageBytes+1 ||
		(h.pages > 0 && total != h.pages) || header != nativeRecoveryPageHeader(page, total) {
		return errors.New("source_recovery_record_invalid")
	}
	if last := len(parts) - 1; parts[last]["type"] == "image" {
		if last < 2 || parts[last-1]["type"] != "text" {
			return errors.New("source_recovery_record_invalid")
		}
		label, _ := parts[last-1]["text"].(string)
		image, err := media.recordedImage(ctx, parts[last], label)
		if err != nil {
			return err
		}
		h.images = append(h.images, image)
		parts = parts[:last-1]
	}
	if len(parts) > 2 {
		return errors.New("source_recovery_record_invalid")
	}
	if len(parts) == 2 {
		fragment, _ := parts[1]["text"].(string)
		if parts[1]["type"] != "text" || fragment == "" || len(fragment) > nativeRecoveryPageBytes || h.record.Len()+len(fragment) > nativeQuotaContextLimit {
			return errors.New("source_recovery_record_invalid")
		}
		h.record.WriteString(fragment)
	}
	h.pages, h.received = total, page
	return nil
}

func (s *nativeSession) reserveRecoveredActions(raw json.RawMessage, ids map[string]struct{}, actions *nativePendingToolHistory, depth int) error {
	var record struct {
		Task       string `json:"task"`
		Replayable *bool  `json:"automatically_replayable"`
		Receipts   []struct {
			ID       string       `json:"tool_use_id"`
			Delivery string       `json:"delivery"`
			Call     *NativeBlock `json:"tool_call"`
		} `json:"receipts"`
		History []struct {
			Content []NativeBlock   `json:"content"`
			Record  json.RawMessage `json:"previous_recovery_record"`
		} `json:"verified_source_messages"`
		ExpiredCalls []NativeBlock `json:"expired_receiver_tail_never_delivered_to_client"`
	}
	if depth >= 64 || json.Unmarshal(raw, &record) != nil || record.Task == "" || record.Replayable == nil || *record.Replayable {
		return errors.New("source_recovery_record_invalid")
	}
	reserve := func(call NativeBlock) {
		ids[call.ID] = struct{}{}
		_ = s.admitToolAction(actions, call, false)
	}
	for _, receipt := range record.Receipts {
		if receipt.Call == nil || receipt.ID == "" || receipt.Call.ID != receipt.ID ||
			(receipt.Delivery != nativeReceiptAccepted && receipt.Delivery != nativeReceiptExpired) ||
			(receipt.Call.Type != "tool_use" && receipt.Call.Type != "mcp_tool_use") || receipt.Call.Name == nativeQuotaContextTool {
			return errors.New("source_recovery_record_invalid")
		}
		reserve(*receipt.Call)
	}
	for _, message := range record.History {
		if len(message.Record) != 0 {
			if err := s.reserveRecoveredActions(message.Record, ids, actions, depth+1); err != nil {
				return err
			}
		}
		for _, block := range message.Content {
			if block.Type == "tool_use" && block.Field("tool_origin") != "first_party" {
				reserve(block)
			}
		}
	}
	for _, block := range record.ExpiredCalls {
		if block.Type == "tool_use" && block.ID != "" {
			ids[block.ID] = struct{}{}
		}
	}
	return nil
}

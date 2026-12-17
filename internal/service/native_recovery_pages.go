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

const (
	nativeRecoveryPageBytes   = 64 << 10 // Maximum size of each text fragment.
	nativeRecoveryBatchBytes  = 2 << 20
	nativeRecoveryBatchTexts  = 4
	nativeRecoveryBatchImages = 4 // Older saved sessions can contain up to four images per page.
)

// Multiple images in one tool_result can be rejected even below the byte
// limit. Keep one original image per receipt and pack text independently.
func nativeRecoveryPages(evidence []byte, media []map[string]any, singleFragment bool) [][]map[string]any {
	if len(media)%2 != 0 {
		return nil
	}
	textLimit := nativeRecoveryBatchTexts
	if singleFragment {
		textLimit = 1
	}
	var pages [][]map[string]any
	for len(evidence) > 0 || len(media) > 0 {
		page := make([]map[string]any, 1, 1+textLimit+2)
		remaining := nativeRecoveryBatchBytes - 1024 // Header, receipt fields and array framing.
		for n := 0; n < textLimit && len(evidence) > 0; n++ {
			end := min(len(evidence), nativeRecoveryPageBytes)
			for end < len(evidence) && !utf8.RuneStart(evidence[end]) {
				end--
			}
			fragment := string(evidence[:end])
			size := 0
			if !singleFragment {
				wire, _ := json.Marshal(fragment)
				size = len(wire) + 32
			}
			if !singleFragment && size > remaining && n > 0 {
				break
			}
			page = append(page, map[string]any{"type": "text", "text": fragment})
			evidence = evidence[end:]
			remaining -= size
		}
		if len(media) >= 2 {
			label, _ := media[0]["text"].(string)
			source, _ := media[1]["source"].(map[string]any)
			data, _ := source["data"].(string)
			size := len(label) + len(data) + 256 // Image envelope including filename.
			if singleFragment || size <= remaining || len(page) == 1 {
				page = append(page, media[0], media[1])
				media = media[2:]
			}
		}
		pages = append(pages, page)
	}
	for i, page := range pages {
		header := nativeRecoveryPageHeader(i+1, len(pages))
		if !singleFragment {
			header = nativeRecoveryBatchHeader(i+1, len(pages))
		}
		page[0] = map[string]any{"type": "text", "text": header}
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

func nativeRecoveryBatchHeader(page, total int) string {
	return nativeRecoveryPageHeader(page, total) + " This page may contain multiple text fragments and labelled images."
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
	if current, found := strings.CutSuffix(instructions, end+nativeQuotaContextPrompt); found {
		instructions = current
	} else {
		instructions, ok = strings.CutSuffix(instructions, end+previousNativeQuotaPrompt)
	}
	if !ok {
		return false
	}
	for paragraph := range strings.SplitSeq(instructions, "\n\n") {
		tail, match := strings.CutPrefix(paragraph, nativeQuotaContextInstruction)
		if !match {
			continue
		}
		if refs, present := strings.CutPrefix(tail, nativeRecoveryReferenceNote); present {
			tail = strings.TrimPrefix(refs, nativeRecoveryOverrideNote)
		}
		if tail == "" || tail == nativeRecoveryNotificationNote {
			return true
		}
	}
	return false
}

type nativeRecoveryPageHistory struct {
	pages, received int
	batched         bool
	record          strings.Builder
	images          []map[string]any
	cursors         map[string]string
}

func (h *nativeRecoveryPageHistory) complete() bool {
	return h.pages > 0 && h.received == h.pages
}

func (h *nativeRecoveryPageHistory) keep(ctx context.Context, call, result NativeBlock, media *nativeSourceMedia) error {
	if h.complete() {
		return h.keepImage(ctx, call, result, media)
	}
	page := h.received + 1
	var parts []map[string]any
	if result.Name != call.Name || result.Field("is_error") != false ||
		result.Field("tool_origin") == "first_party" || !nativeRecoveryPageInput(call.Input, page) ||
		json.Unmarshal(result.Extra["content"], &parts) != nil || len(parts) < 2 {
		return errors.New("source_recovery_record_invalid")
	}
	var number, total int
	header, _ := parts[0]["text"].(string)
	if n, _ := fmt.Sscanf(header, "Recovery record page %d of %d.", &number, &total); n != 2 ||
		parts[0]["type"] != "text" || number != page || total < page {
		return errors.New("source_recovery_record_invalid")
	}
	batched := header == nativeRecoveryBatchHeader(page, total)
	textLimit, imageLimit := 1, 1
	maxPages := nativeQuotaContextLimit/nativeRecoveryPageBytes + 1
	if batched {
		textLimit, imageLimit = nativeRecoveryBatchTexts, nativeRecoveryBatchImages
		maxPages += nativeRecoveryMediaCount
	} else if header != nativeRecoveryPageHeader(page, total) {
		return errors.New("source_recovery_record_invalid")
	}
	if total > maxPages || len(parts) > 1+textLimit+2*imageLimit ||
		h.pages > 0 && (h.pages != total || h.batched != batched) {
		return errors.New("source_recovery_record_invalid")
	}
	texts, images := 0, 0
	for i := 1; i < len(parts); i++ {
		text, _ := parts[i]["text"].(string)
		if parts[i]["type"] != "text" || text == "" {
			return errors.New("source_recovery_record_invalid")
		}
		if i+1 < len(parts) && parts[i+1]["type"] == "image" {
			images++
			if images > imageLimit || len(h.images) >= nativeRecoveryMediaCount {
				return errors.New("source_recovery_record_invalid")
			}
			image, err := media.recordedImage(ctx, parts[i+1], text)
			if err != nil {
				return err
			}
			h.images = append(h.images, image)
			i++
			continue
		}
		texts++
		if images != 0 || texts > textLimit || len(text) > nativeRecoveryPageBytes || h.record.Len()+len(text) > nativeQuotaContextLimit {
			return errors.New("source_recovery_record_invalid")
		}
		h.record.WriteString(text)
	}
	h.pages, h.received, h.batched = total, page, batched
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
		WebTools []struct {
			Call struct {
				ID string `json:"id"`
			} `json:"call"`
			Result struct {
				ID string `json:"tool_use_id"`
			} `json:"result"`
		} `json:"source_web_tools"`
		ExpiredCalls []NativeBlock `json:"expired_receiver_tail_never_delivered_to_client"`
	}
	if depth >= 64 || json.Unmarshal(raw, &record) != nil || record.Task == "" || record.Replayable == nil || *record.Replayable {
		return errors.New("source_recovery_record_invalid")
	}
	reserve := func(call NativeBlock) {
		ids[call.ID] = struct{}{}
		_ = s.admitToolAction(actions, call)
	}
	for _, receipt := range record.Receipts {
		if receipt.Call == nil || receipt.ID == "" || receipt.Call.ID != receipt.ID ||
			(receipt.Delivery != nativeReceiptAccepted && receipt.Delivery != nativeReceiptExpired) ||
			(receipt.Call.Type != "tool_use" && receipt.Call.Type != "mcp_tool_use") || receipt.Call.Name == nativeQuotaContextTool {
			return errors.New("source_recovery_record_invalid")
		}
		reserve(*receipt.Call)
	}
	// Archived web observations are not client actions. Their IDs still
	// belong to the source and cannot become a new executable call.
	for _, web := range record.WebTools {
		if _, duplicate := ids[web.Call.ID]; web.Call.ID == "" || web.Call.ID != web.Result.ID || duplicate {
			return errors.New("source_recovery_record_invalid")
		}
		ids[web.Call.ID] = struct{}{}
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

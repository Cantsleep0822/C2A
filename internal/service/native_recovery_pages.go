package service

import (
	"fmt"
	"strconv"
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
		next := "All pages are now supplied. Continue the original task using these historical records."
		if i+1 < len(pages) {
			next = "Read the next page with read_recovery_record and cursor " + strconv.Quote(strconv.Itoa(i+2)) + " before any task action."
		}
		header := fmt.Sprintf("Recovery record page %d of %d. Concatenate text fragments in page order to obtain the complete JSON record. Image references retain their original labels. %s", i+1, len(pages), next)
		pages[i] = append([]map[string]any{{"type": "text", "text": header}}, pages[i]...)
	}
	return pages
}

package utils

import (
	"crypto/sha256"
	"sync/atomic"
	"unicode/utf8"

	"github.com/tiktoken-go/tokenizer/codec"
)

var textTokenizer = codec.NewCl100kBase()

// Counts are local estimates. Repeated histories and tool schemas need not
// be tokenized on every receipt. The fixed-size cache stores no source text.
type tokenEstimate struct {
	digest [sha256.Size]byte
	count  int
}

var tokenEstimates [256]atomic.Pointer[tokenEstimate]

func EstimateTokens(text string) int {
	if text == "" {
		return 0
	}
	if len(text) < 4096 {
		return estimateText(text)
	}
	digest := sha256.Sum256([]byte(text))
	slot := &tokenEstimates[digest[0]]
	if hit := slot.Load(); hit != nil && hit.digest == digest {
		return hit.count
	}
	n := estimateText(text)
	slot.Store(&tokenEstimate{digest, n})
	return n
}

// The BPE merge loop repeatedly scans its entire piece. Bound long runs
// (including CJK, whitespace and repeated punctuation) while leaving ordinary
// text intact. Only the estimate is segmented, never the submitted prompt.
func estimateText(text string) int {
	const maxRun = 512
	const maxChunk = 16 << 10
	count := 0
	add := func(s string) {
		n, err := textTokenizer.Count(s)
		if err != nil {
			n = (utf8.RuneCountInString(s) + 2) / 3
		}
		count += n
	}
	if len(text) <= maxRun {
		add(text)
		return count
	}
	start, run := 0, 0
	var space bool
	for i := 0; i < len(text); i++ {
		c := text[i]
		if !utf8.RuneStart(c) {
			continue
		}
		ws := c == ' ' || c == '\t' || c == '\r' || c == '\n'
		if ws != space {
			run = i
			space = ws
		}
		if i-run >= maxRun || i-start >= maxChunk && ws {
			add(text[start:i])
			start, run = i, i
		}
	}
	if start < len(text) {
		add(text[start:])
	}
	return count
}

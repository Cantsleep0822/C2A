package adapter

import (
	"crypto/sha256"
	"encoding/json"
	"sync"

	"claude2api/internal/repository"
	"claude2api/internal/service"
	"claude2api/internal/utils"
)

type configTokenEstimate struct {
	digest [sha256.Size]byte
	count  int
}

// CLI tool receipts commonly repeat the exact same system and tool schema.
// Only their local tokenizer counts and digests are retained. On a bucket
// collision, a different full digest always computes its own estimate.
var nativeConfigCounts struct {
	sync.RWMutex
	entries [256]configTokenEstimate
}

func estimateNativeConfigTokens(text string) int {
	if len(text) < 4096 {
		return utils.EstimateTokens(text)
	}
	digest := sha256.Sum256([]byte(text))
	bucket := digest[0]
	nativeConfigCounts.RLock()
	entry := nativeConfigCounts.entries[bucket]
	nativeConfigCounts.RUnlock()
	if entry.count != 0 && entry.digest == digest {
		return entry.count
	}
	count := utils.EstimateTokens(text)
	nativeConfigCounts.Lock()
	nativeConfigCounts.entries[bucket] = configTokenEstimate{digest: digest, count: count}
	nativeConfigCounts.Unlock()
	return count
}

func nativeUsage(r service.NativeRequest, out service.NativeTurn) repository.TextUsage {
	u := repository.TextUsage{InputTokens: utils.EstimateTokens(r.Text) + estimateNativeConfigTokens(r.System) + utils.EstimateTokens(r.ResultContext)}
	if len(r.Tools) != 0 {
		tools, _ := json.Marshal(r.Tools)
		u.InputTokens += estimateNativeConfigTokens(string(tools))
	}
	u.InputTokens += utils.EstimateTokens(r.ResultInline) + utils.EstimateTokens(r.ResultFollowup) + utils.EstimateTokens(r.ResultSystem)
	for _, result := range r.Results {
		u.InputTokens += utils.EstimateContentTokens(result.Content)
	}
	for _, image := range r.Images {
		u.InputTokens += utils.EstimateImageBytes(image)
	}
	for _, b := range out.Blocks {
		u.OutputTokens += utils.EstimateTokens(b.Text) + utils.EstimateTokens(string(b.Input))
		u.ThinkingTokens += utils.EstimateTokens(b.ReasoningText())
	}
	return u
}

package adapter

import (
	"encoding/json"

	"claude2api/internal/repository"
	"claude2api/internal/service"
	"claude2api/internal/utils"
)

// Compute large input estimates while the upstream call is in progress.
// Results, tools and media are already normalized and read-only. Bound both
// CPU concurrency and retained request data if a call fails before dispatch.
var estimateSlots = make(chan struct{}, 2)

func startInputEstimate(r service.NativeRequest) <-chan int {
	if len(r.OriginalRequest) < 32<<10 {
		return nil
	}
	select {
	case estimateSlots <- struct{}{}:
		result := make(chan int, 1)
		r.OriginalRequest, r.Observe, r.Managed = nil, nil, nil
		go func() {
			defer func() { <-estimateSlots }()
			result <- nativeInputTokens(r)
		}()
		return result
	default:
		return nil
	}
}

func nativeInputTokens(r service.NativeRequest) int {
	tokens := utils.EstimateTokens(r.Text) + utils.EstimateTokens(r.System) + utils.EstimateTokens(r.ResultContext)
	if len(r.Tools) != 0 {
		tools, _ := json.Marshal(r.Tools)
		tokens += utils.EstimateTokens(string(tools))
	}
	tokens += utils.EstimateTokens(r.ResultInline) + utils.EstimateTokens(r.ResultFollowup) + utils.EstimateTokens(r.ResultSystem)
	for _, result := range r.Results {
		tokens += utils.EstimateContentTokens(result.Content)
	}
	for _, image := range r.Images {
		tokens += utils.EstimateImageBytes(image)
	}
	return tokens
}

func nativeUsage(r service.NativeRequest, out service.NativeTurn, pending <-chan int) repository.TextUsage {
	var u repository.TextUsage
	if pending != nil {
		u.InputTokens = <-pending
	} else {
		u.InputTokens = nativeInputTokens(r)
	}
	for _, b := range out.Blocks {
		u.OutputTokens += utils.EstimateTokens(b.Text) + utils.EstimateTokens(string(b.Input))
		u.ThinkingTokens += utils.EstimateTokens(b.ReasoningText())
	}
	return u
}

package adapter

import (
	"encoding/json"

	"claude2api/internal/repository"
	"claude2api/internal/service"
	"claude2api/internal/utils"
	"github.com/gin-gonic/gin"
)

// Web completions sometimes omit server counters. Count public calls once
// per response and keep any provider-reported counters authoritative.
func nativeMessageUsage(out service.NativeTurn, u repository.TextUsage) gin.H {
	usage := gin.H{"input_tokens": u.InputTokens, "output_tokens": u.OutputTokens + u.ThinkingTokens}
	for key, value := range out.Usage {
		if key != "input_tokens" && key != "output_tokens" {
			usage[key] = value
		}
	}
	if raw := out.Usage["server_tool_use"]; len(raw) != 0 && string(raw) != "null" {
		return usage
	}
	var counts map[string]int
	for _, b := range out.Blocks {
		if b.WebInternal || b.ToolBlocked || b.Type != "server_tool_use" || (b.Name != "web_search" && b.Name != "web_fetch") {
			continue
		}
		if counts == nil {
			counts = make(map[string]int, 2)
		}
		counts[b.Name+"_requests"]++
	}
	if counts != nil {
		usage["server_tool_use"] = counts
	}
	return usage
}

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

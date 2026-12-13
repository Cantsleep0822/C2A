package adapter

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/internal/service"
	"github.com/gin-gonic/gin"
)

// Entries live only for the duration of their HTTP handlers. The admin page
// polls these snapshots independently of the public completion stream.
var liveNativeStreams sync.Map // request ID -> *nativeStreamProgress

type nativeStreamProgress struct {
	requestID, endpoint, model string
	started                    time.Time
	trace                      *nativeCallTrace

	mu                      sync.Mutex
	finished, thinkingSince time.Time
	thinkingElapsed         time.Duration
	thinkingBlocks          map[int]struct{}
	firstSummaryMs          int64
	lastSummaryMs           int64
	summaryUpdates          int
	latestSummary           string
	handoff                 service.NativeHandoffProgress
	handoffSince            time.Time
	handoffStageSince       time.Time
}

type nativeProgressSnapshot struct {
	RequestID       string                          `json:"request_id"`
	Endpoint        string                          `json:"endpoint"`
	Model           string                          `json:"model"`
	Effort          string                          `json:"effort,omitempty"`
	WebGeneration   *repository.NativeWebGeneration `json:"web_generation,omitempty"`
	ElapsedMs       int64                           `json:"elapsed_ms"`
	ToolStartMs     int64                           `json:"tool_start_ms,omitempty"`
	ToolValidatedMs int64                           `json:"tool_validated_ms,omitempty"`
	ThinkingMs      int64                           `json:"thinking_block_ms"`
	Thinking        bool                            `json:"thinking"`
	FirstSummaryMs  int64                           `json:"first_summary_ms,omitempty"`
	LastSummaryMs   int64                           `json:"last_summary_ms,omitempty"`
	SummaryUpdates  int                             `json:"summary_updates"`
	LatestSummary   string                          `json:"latest_summary,omitempty"`
	Handoff         *service.NativeHandoffProgress  `json:"handoff,omitempty"`
	HandoffMs       int64                           `json:"handoff_ms,omitempty"`
	HandoffStageMs  int64                           `json:"handoff_stage_ms,omitempty"`
}

func trackNativeStream(requestID, endpoint, model string, started time.Time, trace *nativeCallTrace) *nativeStreamProgress {
	p := &nativeStreamProgress{requestID: requestID, endpoint: endpoint, model: model, started: started, trace: trace}
	if requestID != "" {
		liveNativeStreams.Store(requestID, p)
	}
	return p
}

func (p *nativeStreamProgress) observe(e service.NativeEvent) {
	if e.Type != "handoff_progress" && e.Type != "handoff_summary" && e.Type != "verified_summary" && e.Type != "thinking_progress" && ((e.Type != "start" && e.Type != "stop") || e.Block.Type != "thinking" || e.Block.WebInternal) {
		return
	}
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	switch e.Type {
	case "handoff_progress":
		if p.handoffSince.IsZero() {
			p.handoffSince = now
		}
		if p.handoff != e.Handoff {
			p.handoffStageSince = now
		}
		if e.Handoff.Attempt != p.handoff.Attempt || e.Handoff.Stage == "opening" {
			// An interrupted source block no longer consumes thinking time while
			// the candidate connects or reads historical tool results.
			if !p.thinkingSince.IsZero() {
				p.thinkingElapsed += now.Sub(p.thinkingSince)
				p.thinkingSince = time.Time{}
				clear(p.thinkingBlocks)
			}
			p.latestSummary = ""
		}
		p.handoff = e.Handoff
		// Use a separate index for the candidate. A source block may still
		// be open when the source stream is interrupted.
		if e.Handoff.Stage == "candidate_thinking" {
			p.startThinking(-1, now)
		} else {
			p.stopThinking(-1, now)
		}
	case "handoff_summary":
		if e.Handoff.Attempt == p.handoff.Attempt && p.handoff.Stage == "candidate_thinking" {
			p.updateSummary(e.Progress, now)
		}
	case "verified_summary":
		if !e.Previewed {
			p.updateSummary(e.Progress, now)
		}
	case "start":
		p.startThinking(e.Index, now)
		if e.Block.Thinking == "" {
			p.updateSummary(e.Block.ReasoningText(), now)
		}
	case "stop":
		p.stopThinking(e.Index, now)
	case "thinking_progress":
		if _, active := p.thinkingBlocks[e.Index]; active {
			p.updateSummary(e.Progress, now)
		}
	}
}

func (p *nativeStreamProgress) startThinking(index int, now time.Time) {
	if p.thinkingBlocks == nil {
		p.thinkingBlocks = make(map[int]struct{})
	}
	if len(p.thinkingBlocks) == 0 {
		p.thinkingSince = now
	}
	p.thinkingBlocks[index] = struct{}{}
}

func (p *nativeStreamProgress) stopThinking(index int, now time.Time) {
	delete(p.thinkingBlocks, index)
	if len(p.thinkingBlocks) == 0 && !p.thinkingSince.IsZero() {
		p.thinkingElapsed += now.Sub(p.thinkingSince)
		p.thinkingSince = time.Time{}
	}
}

// Called under p.mu. Only website summary events supply this display text.
func (p *nativeStreamProgress) updateSummary(summary string, now time.Time) {
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return
	}
	p.lastSummaryMs = max(1, now.Sub(p.started).Milliseconds())
	if p.summaryUpdates == 0 {
		p.firstSummaryMs = p.lastSummaryMs
	}
	p.summaryUpdates++
	if !config.Get().DetailedAPILog {
		p.latestSummary = ""
		return
	}
	const maxSummaryBytes = 1024
	if len(summary) > maxSummaryBytes {
		end := maxSummaryBytes
		for !utf8.RuneStart(summary[end]) {
			end--
		}
		summary = summary[:end] + "…"
	}
	p.latestSummary = strings.Clone(summary)
}

func (p *nativeStreamProgress) finish() {
	p.mu.Lock()
	p.finished = time.Now()
	p.mu.Unlock()
}

func (p *nativeStreamProgress) snapshot(includeSummary bool) nativeProgressSnapshot {
	out := nativeProgressSnapshot{RequestID: p.requestID, Endpoint: p.endpoint, Model: p.model}
	if p.trace != nil {
		p.trace.mu.Lock()
		d := &p.trace.details
		out.ToolStartMs, out.ToolValidatedMs = d.ToolStartMs, d.ToolValidatedMs
		out.Effort = d.Effort
		if d.WebGeneration != nil {
			web := *d.WebGeneration
			out.WebGeneration = &web
		}
		p.trace.mu.Unlock()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if !p.finished.IsZero() {
		now = p.finished
	}
	elapsed := p.thinkingElapsed
	if !p.thinkingSince.IsZero() {
		elapsed += now.Sub(p.thinkingSince)
	}
	out.ElapsedMs = now.Sub(p.started).Milliseconds()
	out.ThinkingMs, out.Thinking = elapsed.Milliseconds(), p.finished.IsZero() && !p.thinkingSince.IsZero()
	out.FirstSummaryMs, out.LastSummaryMs, out.SummaryUpdates = p.firstSummaryMs, p.lastSummaryMs, p.summaryUpdates
	if !p.handoffSince.IsZero() {
		handoff := p.handoff
		out.Handoff, out.HandoffMs = &handoff, now.Sub(p.handoffSince).Milliseconds()
		if !p.handoffStageSince.IsZero() {
			out.HandoffStageMs = now.Sub(p.handoffStageSince).Milliseconds()
		}
	}
	if includeSummary {
		out.LatestSummary = p.latestSummary
	}
	return out
}

func AdminLiveNativeStreams(c *gin.Context) {
	detailed := config.Get().DetailedAPILog
	streams := []nativeProgressSnapshot{}
	liveNativeStreams.Range(func(_, value any) bool {
		p := value.(*nativeStreamProgress)
		streams = append(streams, p.snapshot(detailed))
		return true
	})
	slices.SortFunc(streams, func(a, b nativeProgressSnapshot) int {
		if a.ElapsedMs == b.ElapsedMs {
			return strings.Compare(a.RequestID, b.RequestID)
		}
		if a.ElapsedMs < b.ElapsedMs {
			return -1
		}
		return 1
	})
	c.JSON(http.StatusOK, gin.H{"streams": streams[:min(20, len(streams))], "total": len(streams), "detailed": detailed, "revision": repository.APILogRevision()})
}

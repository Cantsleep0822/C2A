package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"github.com/google/uuid"
)

type nativeTimelineSnapshot struct {
	Replace      bool `json:"replaceAllState"`
	Conversation struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Model  struct {
			Identifier string `json:"identifier"`
		} `json:"model"`
	} `json:"conversation"`
	Messages []struct {
		ID       string `json:"id"`
		Role     string `json:"role"`
		Complete bool   `json:"isComplete"`
		Stop     string `json:"stopReason"`
	} `json:"messages"`
	Groups []struct {
		ID        string `json:"id"`
		MessageID string `json:"messageId"`
		Index     int    `json:"index"`
	} `json:"displayGroups"`
	Blocks          []nativeTimelineBlock `json:"contentBlocks"`
	Elicitations    []nativeElicitation   `json:"elicitations"`
	DeletedBlocks   []string              `json:"deletedContentBlockIds"`
	DeletedMessages []string              `json:"deletedMessageIds"`
}

type nativeTimelineBlock struct {
	ID              string            `json:"id"`
	Group           string            `json:"displayGroupId"`
	Index           int               `json:"index"`
	Complete        bool              `json:"isComplete"`
	Text            string            `json:"text"`
	Signature       string            `json:"signature"`
	Thinking        json.RawMessage   `json:"thinkingDisplay"`
	Display         json.RawMessage   `json:"displayContent"`
	Truncated       bool              `json:"isTruncated"`
	Extras          []json.RawMessage `json:"extras"`
	InputIncomplete bool              `json:"inputIncomplete"`
	unsupported     bool
	raw             json.RawMessage
}

func (b *nativeTimelineBlock) UnmarshalJSON(data []byte) error {
	type plain nativeTimelineBlock
	var value plain
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*b = nativeTimelineBlock(value)
	b.raw = append(json.RawMessage(nil), data...)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for _, key := range []string{"id", "displayGroupId", "index", "isComplete", "text", "signature", "thinkingDisplay", "displayContent", "isTruncated", "extras", "inputIncomplete", "title", "icon", "state", "textFormat", "summaries", "toolDisplayName", "inputSummary", "titleSource", "narrationFold", "runAnchorGroupId", "rowKind", "inputSummaryKind", "titleVerb", "inputVisibility", "titleObject", "statusText", "analyticsToolName"} {
		delete(fields, key)
	}
	for _, raw := range fields {
		switch string(raw) {
		case "null", "[]", "{}", "\"\"", "false", "0":
		default:
			b.unsupported = true
		}
	}
	return nil
}

type nativeElicitation struct {
	ID      string `json:"id"`
	Request struct {
		Status string `json:"status"`
		ToolID string `json:"toolUseId"`
		Nonce  string `json:"askNonce"`
		Action struct {
			Name  string `json:"toolName"`
			Input string `json:"toolInput"`
		} `json:"reportedAction"`
	} `json:"request"`
}

func (b *claudeNativeBackend) timelineSnapshot(ctx context.Context) (*nativeTimelineSnapshot, error) {
	data, _ := json.Marshal(map[string]any{"conversationId": b.conversation, "existingOnly": true})
	for rotations := 0; rotations < 3 && ctx.Err() == nil; rotations++ {
		body, err := b.rpc(ctx, "StreamTimeline", data, true)
		if err != nil {
			return nil, err
		}
		var snapshot *nativeTimelineSnapshot
		_, err = readNativeTimelineFrames(body, func(payload []byte) (bool, error) {
			var frame struct {
				Event struct {
					Update *nativeTimelineSnapshot `json:"update"`
					Error  json.RawMessage         `json:"error"`
				} `json:"event"`
			}
			if json.Unmarshal(payload, &frame) != nil {
				return false, forkError("protocol", "Invalid native Timeline snapshot")
			}
			if len(frame.Event.Error) > 0 && string(frame.Event.Error) != "null" {
				return false, forkError("stream_rejected", "Native pending state is unavailable")
			}
			if frame.Event.Update != nil && frame.Event.Update.Replace {
				snapshot = frame.Event.Update
				return true, nil
			}
			return false, nil
		})
		body.Close()
		if err != nil {
			return nil, err
		}
		if snapshot != nil && snapshot.Conversation.ID == b.conversation {
			return snapshot, nil
		}
		if err = nativeForkPause(ctx, 100); err != nil {
			return nil, err
		}
	}
	return nil, forkError("pending_unavailable", "Upstream did not provide a complete pending-tool snapshot")
}

func verifyNativePending(snapshot *nativeTimelineSnapshot, model string, calls map[string]NativeBlock) (map[string]nativeElicitation, error) {
	if snapshot.Conversation.Status != "STATUS_WAITING_FOR_INPUT" || snapshot.Conversation.Model.Identifier != CanonicalModel(model) {
		return nil, forkError("pending_unavailable", "Server has no live tool continuation for the original model")
	}
	pending := map[string]nativeElicitation{}
	for _, e := range snapshot.Elicitations {
		if e.Request.Status != "STATUS_PENDING" {
			continue
		}
		call, ok := calls[e.Request.ToolID]
		if !ok || e.ID == "" || e.Request.Action.Name != call.Name || !sameNativeRawJSON(call.Input, json.RawMessage(e.Request.Action.Input)) {
			return nil, forkError("pending_mismatch", "Pending tool identity or original arguments do not match")
		}
		if _, exists := pending[e.Request.ToolID]; exists {
			return nil, forkError("pending_mismatch", "Duplicate pending tool identity")
		}
		pending[e.Request.ToolID] = e
	}
	if len(pending) != len(calls) || len(pending) == 0 {
		return nil, forkError("pending_unavailable", "Original tool results were already consumed, or no compatible pending tool was copied")
	}
	// A still-pending display with a stored result contradicts an unconsumed
	// receipt. Refuse to resubmit when either server projection says consumed.
	for _, block := range snapshot.Blocks {
		var display struct {
			Client *struct {
				ID     string `json:"toolUseId"`
				Result string `json:"resultJson"`
			} `json:"clientTool"`
		}
		if json.Unmarshal(block.Display, &display) == nil && display.Client != nil && pending[display.Client.ID].ID != "" && display.Client.Result != "" {
			return nil, forkError("receipt_consumed", "Upstream already records this tool result")
		}
	}
	return pending, nil
}

type nativePendingCandidate interface {
	NativeBackend
	nativeCompletionAborter
	ConversationID() string
	Listen(context.Context) io.ReadCloser
}

type nativePendingForkFactory func(context.Context, NativeBackend, repository.Account, string, string, map[string]NativeBlock) (nativePendingCandidate, string, error)

func newNativePendingFork(ctx context.Context, original NativeBackend, target repository.Account, parent, model string, calls map[string]NativeBlock) (nativePendingCandidate, string, error) {
	source, ok := original.(*claudeNativeBackend)
	if wrapped, yes := original.(*nativePendingBackend); yes {
		source, ok = wrapped.claudeNativeBackend, true
	}
	if !ok || target.OrgUUID == "" {
		return nil, "", forkError("source", "Native tool source or target organization is unavailable")
	}
	snapshot, err := source.timelineSnapshot(ctx)
	if err != nil {
		return nil, "", forkError("source_pending", "Source pending-tool state could not be read")
	}
	if _, err = verifyNativePending(snapshot, model, calls); err != nil {
		return nil, "", err
	}
	client := newClaudeAI(SessionKey(&target), config.Get().Proxy, target.Email, 0, target.OrgUUID)
	candidate := &claudeNativeBackend{client: client, account: target.Email, conversation: uuid.NewString(), deleteChat: config.Get().ChatDelete}
	success := false
	defer func() {
		if !success {
			client.client.CloseIdleConnections()
			slog.Info("[native] pending candidate not committed", "candidate_account", target.Email, "candidate_conversation", candidate.conversation)
		}
	}()
	leaf, err := candidate.copyNativeBranchMode(ctx, source, parent, false)
	if err != nil {
		return nil, "", err
	}
	copied, err := candidate.timelineSnapshot(ctx)
	if err != nil {
		return nil, "", err
	}
	pending, err := verifyNativePending(copied, model, calls)
	if err != nil {
		return nil, "", err
	}
	if err = verifyNativePendingContent(snapshot, parent, copied, leaf); err != nil {
		return nil, "", err
	}
	// Copying takes time. Reject a source which advanced while it was copied;
	// an explicit successful Submit is excluded even earlier by the manager.
	latest, err := source.timelineSnapshot(ctx)
	if err != nil {
		return nil, "", forkError("source_pending", "Source pending state could not be revalidated")
	}
	if _, err = verifyNativePending(latest, model, calls); err != nil {
		return nil, "", err
	}
	if err = verifyNativePendingContent(snapshot, parent, latest, parent); err != nil {
		return nil, "", err
	}
	// All non-public state must be copied by the server itself. This adapter
	// only attaches to a verified waiting turn; it never sends sendMessage.
	backend := &nativePendingBackend{claudeNativeBackend: candidate, pending: pending, baseline: map[string]nativeTimelineBlock{}, assistant: leaf, model: model, activeNative: true, seenTools: map[string]bool{}}
	for _, b := range copied.Blocks {
		backend.baseline[b.ID] = b
	}
	for id := range calls {
		backend.seenTools[id] = true
	}
	success = true
	return backend, leaf, nil
}

// The tree can be behind the live turn. Independently compare the full
// exported pending content, including signatures and opaque future fields.
func verifyNativePendingContent(source *nativeTimelineSnapshot, sourceParent string, target *nativeTimelineSnapshot, targetParent string) error {
	collect := func(snapshot *nativeTimelineSnapshot, parent string) ([]nativeTimelineBlock, error) {
		groups := map[string]int{}
		for _, g := range snapshot.Groups {
			if g.MessageID == parent {
				groups[g.ID] = g.Index
			}
		}
		var blocks []nativeTimelineBlock
		for _, b := range snapshot.Blocks {
			if _, ok := groups[b.Group]; ok {
				blocks = append(blocks, b)
			}
		}
		if len(blocks) == 0 {
			return nil, forkError("pending_incomplete", "Pending native content is absent from Timeline")
		}
		sort.Slice(blocks, func(i, j int) bool {
			if groups[blocks[i].Group] != groups[blocks[j].Group] {
				return groups[blocks[i].Group] < groups[blocks[j].Group]
			}
			return blocks[i].Index < blocks[j].Index
		})
		return blocks, nil
	}
	a, err := collect(source, sourceParent)
	if err != nil {
		return err
	}
	b, err := collect(target, targetParent)
	if err != nil {
		return err
	}
	if len(a) != len(b) {
		return forkError("pending_incomplete", "Native fork did not copy every pending content block")
	}
	for i := range a {
		var left, right map[string]json.RawMessage
		if json.Unmarshal(a[i].raw, &left) != nil || json.Unmarshal(b[i].raw, &right) != nil {
			return forkError("pending_incomplete", "Pending native block bytes are unavailable")
		}
		for _, k := range []string{"id", "displayGroupId", "runAnchorGroupId"} {
			delete(left, k)
			delete(right, k)
		}
		if len(left) != len(right) {
			return forkError("pending_mismatch", "Native pending block fields changed during copy")
		}
		for k, v := range left {
			if !sameNativeRawJSON(v, right[k]) {
				return forkError("pending_mismatch", "Native pending thinking, signature, tool content or metadata changed")
			}
		}
	}
	return nil
}

type nativePendingBackend struct {
	*claudeNativeBackend
	mu               sync.Mutex
	pending          map[string]nativeElicitation
	baseline         map[string]nativeTimelineBlock
	assistant        string
	model            string
	activeNative     bool
	seenTools        map[string]bool
	legacyGeneration bool
}

func (b *nativePendingBackend) Open(ctx context.Context, parent string, r NativeRequest) (io.ReadCloser, error) {
	body, err := b.claudeNativeBackend.Open(ctx, parent, r)
	if err == nil {
		b.mu.Lock()
		b.legacyGeneration = true
		b.mu.Unlock()
	}
	return body, err
}

func (b *nativePendingBackend) Submit(ctx context.Context, result NativeResult) error {
	b.mu.Lock()
	legacy := b.legacyGeneration
	elicitation, ok := b.pending[result.ID]
	b.mu.Unlock()
	if legacy {
		return b.claudeNativeBackend.Submit(ctx, result)
	}
	if !ok {
		return forkError("pending_mismatch", "Cannot submit a result without a matching live native tool request")
	}
	if elicitation.Request.Nonce != "" {
		id, applied, err := b.performNativeAction(ctx, map[string]any{"respondToElicitation": map[string]any{"elicitationId": elicitation.ID, "askNonce": elicitation.Request.Nonce, "response": map[string]any{"askNonce": elicitation.Request.Nonce, "verdict": "VERDICT_APPROVED"}}})
		if err != nil {
			return err
		}
		if !applied {
			if err = b.awaitNativeAck(ctx, id); err != nil {
				return err
			}
		}
	}
	data, err := json.Marshal(result.Content)
	if err != nil {
		return err
	}
	id, applied, err := b.performNativeAction(ctx, map[string]any{"submitClientToolResult": map[string]any{"toolUseId": result.ID, "resultJson": string(data), "isError": result.IsError}})
	if err != nil {
		return err
	}
	if !applied {
		if err = b.awaitNativeAck(ctx, id); err != nil {
			return err
		}
	}
	b.mu.Lock()
	delete(b.pending, result.ID)
	b.mu.Unlock()
	return nil
}

func (b *nativePendingBackend) Listen(ctx context.Context) io.ReadCloser {
	reader, writer := io.Pipe()
	finish := TrackAccountGeneration(b.account)
	go func() {
		defer finish()
		stop := context.AfterFunc(ctx, func() { writer.CloseWithError(ctx.Err()) })
		defer stop()
		err := b.followPending(ctx, writer)
		writer.CloseWithError(err)
	}()
	return &trackedGeneration{ReadCloser: reader, finish: finish}
}

func (b *nativePendingBackend) Abort(ctx context.Context) error {
	b.mu.Lock()
	active, assistant := b.activeNative, b.assistant
	b.mu.Unlock()
	if !active {
		return b.claudeNativeBackend.Abort(ctx)
	}
	id, applied, err := b.performNativeAction(ctx, map[string]any{"stopGeneration": map[string]any{"stoppingMessageId": assistant, "intent": "STOP_GENERATION_INTENT_STOP"}})
	if err == nil && !applied {
		err = b.awaitNativeAck(ctx, id)
	}
	if err == nil {
		b.mu.Lock()
		b.activeNative = false
		b.mu.Unlock()
	}
	return err
}

// Merge live Timeline updates and reconnect snapshots by ID. Text streams as
// deltas; thinking is buffered until its actual signature arrives. Reopening
// a cadence-closed read connection never resubmits a mutation or tool result.
func (b *nativePendingBackend) followPending(ctx context.Context, writer io.Writer) error {
	index := 0
	blocks := map[string]nativeTimelineBlock{}
	groups := map[string]int{}
	announced := map[string]bool{}
	stateBytes := 0
	type emittedBlock struct {
		index    int
		text     string
		complete bool
		typ      string
	}
	emitted := map[string]emittedBlock{}
	emit := func(value any) error {
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(writer, "data: %s\n\n", data)
		return err
	}
	emitBlock := func(block NativeBlock) error {
		if err := emit(map[string]any{"type": "content_block_start", "index": index, "content_block": block}); err != nil {
			return err
		}
		if err := emit(map[string]any{"type": "content_block_stop", "index": index}); err != nil {
			return err
		}
		index++
		return nil
	}
	flush := func() error {
		ordered := make([]nativeTimelineBlock, 0, len(blocks))
		for _, block := range blocks {
			if _, ok := groups[block.Group]; ok {
				ordered = append(ordered, block)
			}
		}
		sort.Slice(ordered, func(i, j int) bool {
			if groups[ordered[i].Group] != groups[ordered[j].Group] {
				return groups[ordered[i].Group] < groups[ordered[j].Group]
			}
			return ordered[i].Index < ordered[j].Index
		})
		for _, block := range ordered {
			var display struct {
				Client *struct {
					ID string `json:"toolUseId"`
				} `json:"clientTool"`
			}
			_ = json.Unmarshal(block.Display, &display)
			if old, ok := b.baseline[block.ID]; ok {
				if old.Text != block.Text || old.Signature != block.Signature || block.Truncated || block.unsupported {
					return forkError("state_mismatch", "Previously delivered native content changed")
				}
				continue
			}
			if display.Client != nil {
				b.mu.Lock()
				known := b.seenTools[display.Client.ID]
				b.mu.Unlock()
				if !known && !announced[display.Client.ID] {
					return forkError("output_unsupported", "Native client tool has no verifiable pending request")
				}
				continue
			} // Actual calls come from complete elicitations.
			if block.unsupported || block.Truncated || len(block.Extras) > 0 || len(block.Display) > 0 && string(block.Display) != "{}" && string(block.Display) != "null" {
				return forkError("output_unsupported", "Recovered Timeline contains unverified structured output")
			}
			prior, exists := emitted[block.ID]
			if len(block.Thinking) > 0 && string(block.Thinking) != "null" || block.Signature != "" {
				if exists {
					if prior.typ != "thinking" || prior.text != block.Text {
						return forkError("state_mismatch", "Completed thinking changed")
					}
					continue
				}
				if !block.Complete {
					break
				}
				if block.Signature == "" {
					return forkError("thinking_unsigned", "Recovered thinking has no native signature")
				}
				if err := emitBlock(NativeBlock{Type: "thinking", Thinking: block.Text, Signature: block.Signature}); err != nil {
					return err
				}
				emitted[block.ID] = emittedBlock{index: index - 1, text: block.Text, complete: true, typ: "thinking"}
				b.baseline[block.ID] = block
				continue
			}
			if !exists {
				prior = emittedBlock{index: index, typ: "text"}
				index++
				if err := emit(map[string]any{"type": "content_block_start", "index": prior.index, "content_block": NativeBlock{Type: "text"}}); err != nil {
					return err
				}
			}
			if !strings.HasPrefix(block.Text, prior.text) || prior.complete && block.Text != prior.text {
				return forkError("state_mismatch", "Native output revised already delivered text")
			}
			if delta := strings.TrimPrefix(block.Text, prior.text); delta != "" {
				if err := emit(map[string]any{"type": "content_block_delta", "index": prior.index, "delta": map[string]string{"type": "text_delta", "text": delta}}); err != nil {
					return err
				}
				prior.text = block.Text
			}
			if block.Complete && !prior.complete {
				if err := emit(map[string]any{"type": "content_block_stop", "index": prior.index}); err != nil {
					return err
				}
				prior.complete = true
			}
			emitted[block.ID] = prior
			if !block.Complete {
				break
			}
		}
		return nil
	}
	data, _ := json.Marshal(map[string]any{"conversationId": b.conversation, "existingOnly": true})
	for ctx.Err() == nil {
		body, err := b.rpc(ctx, "StreamTimeline", data, true)
		if err != nil {
			return err
		}
		done, err := readNativeTimelineFrames(body, func(payload []byte) (bool, error) {
			var frame struct {
				Event struct {
					Update *nativeTimelineSnapshot `json:"update"`
					Append *struct {
						ID      string          `json:"contentBlockId"`
						Text    *string         `json:"textDelta"`
						Summary json.RawMessage `json:"thinkingSummary"`
					} `json:"append"`
					Error        json.RawMessage `json:"error"`
					MessageLimit json.RawMessage `json:"messageLimit"`
				} `json:"event"`
			}
			if json.Unmarshal(payload, &frame) != nil {
				return false, forkError("protocol", "Invalid native Timeline update")
			}
			if len(frame.Event.Error) > 0 && string(frame.Event.Error) != "null" {
				var upstream struct {
					Type      string          `json:"type"`
					RateLimit json.RawMessage `json:"rateLimit"`
				}
				_ = json.Unmarshal(frame.Event.Error, &upstream)
				if upstream.Type == "rate_limit_error" || len(upstream.RateLimit) > 0 {
					return false, nativeStreamError("rate_limit_error")
				}
				return false, forkError("turn_terminated", "Native Timeline reported generation failure")
			}
			if len(frame.Event.MessageLimit) > 0 {
				var limit struct {
					Status string `json:"status"`
				}
				_ = json.Unmarshal(frame.Event.MessageLimit, &limit)
				if limit.Status == "MESSAGE_LIMIT_STATUS_EXCEEDED" {
					if err := emit(map[string]any{"type": "message_limit", "message_limit": map[string]string{"status": "exceeded_limit"}}); err != nil {
						return false, err
					}
				}
			}
			if a := frame.Event.Append; a != nil && a.Text != nil {
				block, ok := blocks[a.ID]
				if !ok {
					return false, forkError("protocol", "Native append has no content block")
				}
				block.Text += *a.Text
				stateBytes += len(*a.Text)
				if len(block.Text) > 8<<20 {
					return false, forkError("protocol", "Native block exceeded size bound")
				}
				blocks[a.ID] = block
			}
			snapshot := frame.Event.Update
			if snapshot != nil {
				if snapshot.Conversation.ID != "" && snapshot.Conversation.ID != b.conversation {
					return false, forkError("state_mismatch", "Timeline conversation changed")
				}
				if snapshot.Conversation.Model.Identifier != "" && snapshot.Conversation.Model.Identifier != b.model {
					return false, forkError("state_mismatch", "Native continuation model changed")
				}
				if snapshot.Replace {
					present := map[string]bool{}
					for _, block := range snapshot.Blocks {
						present[block.ID] = true
					}
					for id, prior := range emitted {
						if !present[id] && !prior.complete {
							return false, forkError("state_mismatch", "Reconnect snapshot omitted unfinished native output")
						}
					}
					blocks = map[string]nativeTimelineBlock{}
					stateBytes = 0
				}
				for _, e := range snapshot.Elicitations {
					if e.Request.Status == "STATUS_PENDING" {
						announced[e.Request.ToolID] = true
					}
				}
				for _, id := range snapshot.DeletedMessages {
					if id == b.assistant {
						return false, forkError("state_mismatch", "Native assistant turn was removed")
					}
				}
				for _, id := range snapshot.DeletedBlocks {
					if _, ok := emitted[id]; ok {
						return false, forkError("state_mismatch", "Delivered native content was removed")
					}
					delete(blocks, id)
				}
				for _, g := range snapshot.Groups {
					if g.MessageID == b.assistant {
						groups[g.ID] = g.Index
					}
				}
				for _, block := range snapshot.Blocks {
					old := blocks[block.ID]
					stateBytes += len(block.raw) + len(block.Text) + len(block.Display) + len(block.Signature) - len(old.raw) - len(old.Text) - len(old.Display) - len(old.Signature)
					blocks[block.ID] = block
				}
				if len(blocks) > 4096 || len(groups) > 4096 {
					return false, forkError("protocol", "Native Timeline exceeded state bound")
				}
			}
			if stateBytes > 16<<20 || len(announced) > 4096 {
				return false, forkError("protocol", "Native Timeline state exceeded size bound")
			}
			if err := flush(); err != nil {
				return false, err
			}
			if snapshot == nil {
				return false, nil
			}
			for _, e := range snapshot.Elicitations {
				if e.Request.Status != "STATUS_PENDING" {
					continue
				}
				b.mu.Lock()
				seen := b.seenTools[e.Request.ToolID]
				b.mu.Unlock()
				if seen {
					continue
				}
				for _, p := range emitted {
					if !p.complete {
						return false, forkError("protocol", "Pending tool arrived before native content completed")
					}
				}
				var input map[string]json.RawMessage
				if e.Request.ToolID == "" || e.Request.Action.Name == "" || json.Unmarshal([]byte(e.Request.Action.Input), &input) != nil || input == nil {
					return false, forkError("pending_mismatch", "Invalid resumed tool arguments")
				}
				b.mu.Lock()
				b.pending[e.Request.ToolID] = e
				b.seenTools[e.Request.ToolID] = true
				b.mu.Unlock()
				if err := emitBlock(NativeBlock{Type: "tool_use", ID: e.Request.ToolID, Name: e.Request.Action.Name, Input: json.RawMessage(e.Request.Action.Input)}); err != nil {
					return false, err
				}
			}
			for _, message := range snapshot.Messages {
				if message.ID == b.assistant && message.Complete {
					for id, block := range blocks {
						if _, known := b.baseline[id]; !known && !block.Complete {
							if _, relevant := groups[block.Group]; relevant {
								return false, forkError("protocol", "Native turn ended with an unfinished block")
							}
						}
					}
					for _, p := range emitted {
						if !p.complete {
							return false, forkError("protocol", "Native turn ended with incomplete content")
						}
					}
					reason := strings.ToLower(strings.TrimPrefix(message.Stop, "STOP_REASON_"))
					if reason != "end_turn" && reason != "stop_sequence" && reason != "max_tokens" {
						return false, forkError("turn_terminated", "Recovered native turn did not end normally")
					}
					if err := emit(map[string]any{"type": "message_delta", "delta": map[string]string{"stop_reason": reason}}); err != nil {
						return false, err
					}
					if err := emit(map[string]string{"type": "message_stop"}); err != nil {
						return false, err
					}
					b.mu.Lock()
					b.activeNative = false
					b.mu.Unlock()
					return true, nil
				}
			}
			if snapshot.Conversation.Status == "STATUS_ERROR" {
				return false, forkError("turn_terminated", "Recovered native turn failed upstream")
			}
			return false, nil
		})
		body.Close()
		if err != nil || done {
			return err
		}
		if err = nativeForkPause(ctx, 100); err != nil {
			return err
		}
	}
	return ctx.Err()
}

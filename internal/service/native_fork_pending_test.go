package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"claude2api/internal/repository"
)

func pendingFixture(t *testing.T) *nativeTimelineSnapshot {
	t.Helper()
	var s nativeTimelineSnapshot
	err := json.Unmarshal([]byte(`{"replaceAllState":true,"conversation":{"id":"target","status":"STATUS_WAITING_FOR_INPUT","model":{"identifier":"claude-sonnet-test"}},"elicitations":[{"id":"elicit-real","request":{"status":"STATUS_PENDING","toolUseId":"call-real","reportedAction":{"toolName":"echo","toolInput":"{\"n\":9007199254740993}"}}}],"contentBlocks":[{"id":"old-call-block","displayGroupId":"group","text":"","displayContent":{"clientTool":{"toolUseId":"call-real","resultJson":""}}}]}`), &s)
	if err != nil {
		t.Fatal(err)
	}
	return &s
}

func TestNativePendingRequiresExactUnconsumedToolAndModel(t *testing.T) {
	calls := map[string]NativeBlock{"call-real": {Type: "tool_use", ID: "call-real", Name: "echo", Input: json.RawMessage(`{"n":9007199254740993}`)}}
	for _, tc := range []struct {
		name   string
		mutate func(*nativeTimelineSnapshot)
		code   string
	}{
		{"valid", func(*nativeTimelineSnapshot) {}, ""},
		{"wrong_account_model", func(s *nativeTimelineSnapshot) { s.Conversation.Model.Identifier = "other-model" }, "native_fork_pending_unavailable"},
		{"ended_generation", func(s *nativeTimelineSnapshot) { s.Conversation.Status = "STATUS_ERROR" }, "native_fork_pending_unavailable"},
		{"different_id", func(s *nativeTimelineSnapshot) { s.Elicitations[0].Request.ToolID = "unrelated" }, "native_fork_pending_mismatch"},
		{"precision_lost", func(s *nativeTimelineSnapshot) { s.Elicitations[0].Request.Action.Input = `{"n":9007199254740992}` }, "native_fork_pending_mismatch"},
		{"already_consumed", func(s *nativeTimelineSnapshot) {
			s.Blocks[0].Display = json.RawMessage(`{"clientTool":{"toolUseId":"call-real","resultJson":"\"actual result\""}}`)
		}, "native_fork_receipt_consumed"},
		{"extra_question", func(s *nativeTimelineSnapshot) {
			s.Elicitations = append(s.Elicitations, nativeElicitation{ID: "unrelated-question"})
			s.Elicitations[1].Request.Status = "STATUS_PENDING"
		}, "native_fork_pending_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := pendingFixture(t)
			tc.mutate(s)
			_, err := verifyNativePending(s, nativeReq().Model, calls)
			if tc.code != "" {
				requireNativeError(t, err, tc.code)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNativePendingLiveThinkingCannotDisappearDuringCopy(t *testing.T) {
	decode := func(id, parent, signature string) *nativeTimelineSnapshot {
		var s nativeTimelineSnapshot
		data := `{"displayGroups":[{"id":"` + id + `-group","messageId":"` + parent + `"}],"contentBlocks":[{"id":"` + id + `-block","displayGroupId":"` + id + `-group","text":"","signature":"` + signature + `","thinkingDisplay":{},"futureOpaque":"unchanged"}]}`
		if err := json.Unmarshal([]byte(data), &s); err != nil {
			t.Fatal(err)
		}
		return &s
	}
	source := decode("old", "old-parent", "real-signature")
	target := decode("new", "new-parent", "real-signature")
	if err := verifyNativePendingContent(source, "old-parent", target, "new-parent"); err != nil {
		t.Fatal(err)
	}
	target = decode("new", "new-parent", "")
	requireNativeError(t, verifyNativePendingContent(source, "old-parent", target, "new-parent"), "native_fork_pending_mismatch")
}

func writeTimeline(w http.ResponseWriter, event any) {
	data, _ := json.Marshal(map[string]any{"event": event})
	w.Write(connectFrame(0, data))
}

func TestNativePendingTimelineRotationDoesNotRepeatResultsOrOutput(t *testing.T) {
	var reads, receipts atomic.Int32
	var resultPayload string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "PerformAction") {
			w.Header().Set("Content-Type", "application/json")
			var body struct {
				Header struct {
					Mutation nativeMutation `json:"mutationId"`
				} `json:"header"`
				Result *struct {
					ID    string `json:"toolUseId"`
					JSON  string `json:"resultJson"`
					Error bool   `json:"isError"`
				} `json:"submitClientToolResult"`
			}
			json.NewDecoder(r.Body).Decode(&body)
			if body.Result == nil || body.Result.ID != "call-real" || !body.Result.Error {
				t.Error("lost true result identity/error")
			} else {
				resultPayload = body.Result.JSON
				receipts.Add(1)
			}
			json.NewEncoder(w).Encode(map[string]any{"ack": map[string]any{"highWaterMark": body.Header.Mutation, "applied": true}})
			return
		}
		w.Header().Set("Content-Type", "application/connect+json")
		common := map[string]any{"replaceAllState": true, "conversation": map[string]any{"id": "target", "model": map[string]string{"identifier": "claude-sonnet-test"}}, "displayGroups": []any{map[string]any{"id": "group", "messageId": "assistant", "index": 0}}, "contentBlocks": []any{map[string]any{"id": "reply", "displayGroupId": "group", "index": 1, "text": "hel", "isComplete": false}}}
		if reads.Add(1) == 1 {
			writeTimeline(w, map[string]any{"update": common})
			w.Write(connectFrame(2, []byte(`{}`)))
			return
		}
		writeTimeline(w, map[string]any{"update": common})
		writeTimeline(w, map[string]any{"append": map[string]any{"contentBlockId": "reply", "textDelta": "lo"}})
		common["replaceAllState"] = false
		common["contentBlocks"] = []any{map[string]any{"id": "reply", "displayGroupId": "group", "index": 1, "text": "hello", "isComplete": true}}
		common["messages"] = []any{map[string]any{"id": "assistant", "isComplete": true, "stopReason": "STOP_REASON_END_TURN"}}
		writeTimeline(w, map[string]any{"update": common})
	}))
	defer server.Close()
	fixture := pendingFixture(t)
	e := fixture.Elicitations[0]
	b := &nativePendingBackend{claudeNativeBackend: &claudeNativeBackend{baseURL: server.URL, client: NewClaudeAI("fixture", "", "target", "target-org"), conversation: "target"}, pending: map[string]nativeElicitation{"call-real": e}, seenTools: map[string]bool{"call-real": true}, baseline: map[string]nativeTimelineBlock{}, assistant: "assistant", model: nativeReq().Model, activeNative: true}
	defer b.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	actual := NativeResult{ID: "call-real", IsError: true, Content: []any{map[string]any{"type": "text", "text": "actual tool failure", "exact": json.Number("9007199254740993")}}}
	if err := b.Submit(ctx, actual); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := b.followPending(ctx, &output); err != nil {
		t.Fatal(err)
	}
	var answer string
	starts, stops := 0, 0
	for packet := range readNativeEvents(ctx, strings.NewReader(output.String())) {
		switch packet.event.Type {
		case "content_block_start":
			starts++
		case "content_block_stop":
			stops++
		case "content_block_delta":
			answer += packet.event.Delta["text"].(string)
		}
	}
	if reads.Load() != 2 || receipts.Load() != 1 || answer != "hello" || starts != 1 || stops != 1 || !strings.Contains(resultPayload, "9007199254740993") {
		t.Fatalf("rotation replayed data %d %d %s %s", reads.Load(), receipts.Load(), answer, resultPayload)
	}
	if err := b.Submit(ctx, actual); err == nil || receipts.Load() != 1 {
		t.Fatal("duplicate result reached upstream")
	}
}

type rejectingNativeReceipt struct {
	*fakeNative
	attempts atomic.Int32
}

func (b *rejectingNativeReceipt) Submit(context.Context, NativeResult) error {
	b.attempts.Add(1)
	return &NativeError{Status: 429, Code: "upstream_rate_limited", Message: "explicit receipt rejection"}
}

func TestNativePendingManagerCommitsOnlyAfterResultAcknowledged(t *testing.T) {
	m, backends := nativeFixture(t, 2)
	a := &rejectingNativeReceipt{fakeNative: backends["account-0"]}
	m.backend = func(_ context.Context, id, model string) (NativeBackend, error) {
		if id == "account-0" {
			return a, nil
		}
		return backends[id], nil
	}
	m.forkPolicy = nativeForkPolicy{enabled: true, budget: time.Second, attempts: 2}
	m.forkBackend = newNativeForkBackend
	var receipts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "PerformAction") {
			w.Header().Set("Content-Type", "application/json")
			var body map[string]json.RawMessage
			json.NewDecoder(r.Body).Decode(&body)
			if body["submitClientToolResult"] == nil {
				t.Error("pending recovery sent a user/history message")
			}
			receipts.Add(1)
			var header struct {
				Mutation nativeMutation `json:"mutationId"`
			}
			json.Unmarshal(body["header"], &header)
			json.NewEncoder(w).Encode(map[string]any{"ack": map[string]any{"highWaterMark": header.Mutation, "applied": true}})
			return
		}
		w.Header().Set("Content-Type", "application/connect+json")
		writeTimeline(w, map[string]any{"update": map[string]any{"replaceAllState": true, "conversation": map[string]any{"id": "target"}, "displayGroups": []any{map[string]any{"id": "g", "messageId": "copied-parent"}}, "contentBlocks": []any{map[string]any{"id": "reply", "displayGroupId": "g", "text": "continued", "isComplete": true}}, "messages": []any{map[string]any{"id": "copied-parent", "isComplete": true, "stopReason": "STOP_REASON_END_TURN"}}}})
	}))
	defer server.Close()
	m.forkPending = func(ctx context.Context, original NativeBackend, target repository.Account, parent, model string, calls map[string]NativeBlock) (*nativePendingBackend, string, error) {
		if original != a || target.Email != "account-1" || calls["call-real"].Name != "echo" {
			t.Fatal("wrong pending migration source or identity")
		}
		e := pendingFixture(t).Elicitations[0]
		return &nativePendingBackend{claudeNativeBackend: &claudeNativeBackend{baseURL: server.URL, client: NewClaudeAI("fixture", "", "target", "org-b"), conversation: "target"}, pending: map[string]nativeElicitation{"call-real": e}, seenTools: map[string]bool{"call-real": true}, baseline: map[string]nativeTimelineBlock{}, assistant: "copied-parent", model: model, activeNative: true}, "copied-parent", nil
	}
	go a.send(t, append([]string{`{"type":"message_start","message":{"uuid":"old-parent"}}`}, toolEvents("call-real")...)...)
	first, err := m.Run(context.Background(), nativeReq(), nil)
	if err != nil {
		t.Fatal(err)
	}
	r := nativeReq()
	r.ResumeID = first.SessionID
	r.Text = ""
	r.Results = []NativeResult{{ID: "call-real", Content: "actual tool result"}}
	out, err := m.Run(context.Background(), r, nil)
	if err != nil || out.Account != "account-1" || out.SessionID != first.SessionID || out.StopReason != "end_turn" || receipts.Load() != 1 || a.attempts.Load() != 1 {
		t.Fatalf("pending recovery failed or replayed %+v %v", out, err)
	}
	if len(out.Blocks) != 1 || out.Blocks[0].Text != "continued" || m.Status(nil).ActiveCompletions != 0 {
		t.Fatal("bad resumed stream or capacity leak")
	}
}

func TestNativeForkSSEMustConfirmGenerationAndPreservePrelude(t *testing.T) {
	sse := "data: {\"type\":\"ping\"}\n\ndata: {\"type\":\"message_start\",\"message\":{\"uuid\":\"new\",\"model\":\"claude-sonnet-test\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n"
	body, err := verifyNativeForkStart(io.NopCloser(strings.NewReader(sse)), nativeReq().Model)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(body)
	body.Close()
	if string(data) != sse {
		t.Fatal("prelude consumed or rewritten")
	}
	_, err = verifyNativeForkStart(io.NopCloser(strings.NewReader("data: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\"}}\n\n")), nativeReq().Model)
	requireNativeError(t, err, "upstream_rate_limited")
}

func TestNativePendingBackendReturnsToLegacyOnNextGenuineUserTurn(t *testing.T) {
	var opens, results atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/organizations/org/chat_conversations/target/completion":
			opens.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"uuid\":\"next-assistant\"}}\n\n")
		case "/api/organizations/org/chat_conversations/target/tool_result":
			results.Add(1)
			io.WriteString(w, `{}`)
		default:
			t.Errorf("ordinary turn incorrectly used experimental transport: %s", r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	b := &nativePendingBackend{claudeNativeBackend: &claudeNativeBackend{baseURL: server.URL, client: NewClaudeAI("fixture", "", "a", "org"), conversation: "target"}, pending: map[string]nativeElicitation{}}
	defer b.Close()
	body, err := b.Open(context.Background(), "completed-native-parent", nativeReq())
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, body)
	body.Close()
	if err = b.Submit(context.Background(), NativeResult{ID: "new-legacy-tool", Content: "new genuine result"}); err != nil {
		t.Fatal(err)
	}
	if opens.Load() != 1 || results.Load() != 1 {
		t.Fatal("next user turn did not restore ordinary transport")
	}
}

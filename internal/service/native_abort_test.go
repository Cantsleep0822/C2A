package service

import (
	"context"
	"encoding/json"
	"io"
	"sync/atomic"
	"testing"
	"time"
)

type abortableNative struct {
	*fakeNative
	aborts       atomic.Int32
	validContext atomic.Bool
	opening      chan struct{}
}

func (b *abortableNative) Open(ctx context.Context, parent string, r NativeRequest) (io.ReadCloser, error) {
	if b.opening != nil {
		close(b.opening)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return b.fakeNative.Open(ctx, parent, r)
}

func (b *abortableNative) Abort(ctx context.Context) error {
	b.aborts.Add(1)
	deadline, ok := ctx.Deadline()
	b.validContext.Store(ctx.Err() == nil && ok && time.Until(deadline) > 0 && time.Until(deadline) <= 5*time.Second)
	return nil
}

func TestNativeAbortsOnlyAbandonedCompletion(t *testing.T) {
	for _, scenario := range []string{"protocol_failure", "cancelled_open", "cancelled_read", "expiry", "tool_yield", "standalone_output", "completed"} {
		t.Run(scenario, func(t *testing.T) {
			m, backends := nativeFixture(t, 1)
			b := &abortableNative{fakeNative: backends["account-0"]}
			m.backend = func(context.Context, string, string) (NativeBackend, error) { return b, nil }
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			want := int32(1)
			switch scenario {
			case "protocol_failure":
				go b.send(t, `{"type":"content_block_delta","index":42,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)
				_, err := m.Run(ctx, nativeReq(), nil)
				requireNativeError(t, err, "native_protocol_error")
			case "cancelled_open":
				b.opening = make(chan struct{})
				go func() { <-b.opening; cancel() }()
				_, err := m.Run(ctx, nativeReq(), nil)
				requireNativeError(t, err, "request_cancelled")
			case "cancelled_read":
				_, err := m.Run(ctx, nativeReq(), func(e NativeEvent) {
					if e.Type == "ready" {
						cancel()
					}
				})
				requireNativeError(t, err, "request_cancelled")
			case "expiry", "tool_yield":
				go b.send(t, toolEvents("abort-call")...)
				if _, err := m.Run(ctx, nativeReq(), nil); err != nil {
					t.Fatal(err)
				}
				if b.aborts.Load() != 0 {
					t.Fatal("successful tool yield stopped upstream")
				}
				if scenario == "expiry" {
					m.expire(time.Now().Add(m.toolTTL + time.Second))
				} else {
					m.Close()
				}
			case "standalone_output":
				go b.send(t, toolEvents("output-call")...)
				r := nativeReq()
				r.CloseAfterTurn = true
				if out, err := m.Run(ctx, r, nil); err != nil || out.StopReason != "tool_use" || len(b.results) != 0 {
					t.Fatalf("standalone output was not collected without a result submission: %+v %v", out, err)
				}
			case "completed":
				want = 0
				go b.send(t, finalEvents...)
				if _, err := m.Run(ctx, nativeReq(), nil); err != nil {
					t.Fatal(err)
				}
				m.Close()
			}
			select {
			case <-b.closed:
			case <-time.After(time.Second):
				t.Fatal("backend was not closed")
			}
			if b.aborts.Load() != want || want > 0 && !b.validContext.Load() {
				t.Fatal("wrong abort count or cancelled cleanup context")
			}
			m.Close()
			if b.aborts.Load() != want {
				t.Fatal("duplicate stop")
			}
		})
	}
}

func TestNativeTerminalToolAllowsResultAndExpiresAbandonedStream(t *testing.T) {
	for _, name := range []string{"SubagentHandback", "StructuredOutput"} {
		for _, submit := range []bool{false, true} {
			m, backends := nativeFixture(t, 1)
			b := &abortableNative{fakeNative: backends["account-0"]}
			m.backend = func(context.Context, string, string) (NativeBackend, error) { return b, nil }
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			r := nativeReq()
			r.Tools = []map[string]any{{"name": name, "input_schema": map[string]any{
				"type": "object", "additionalProperties": false, "required": []any{"message"},
				"properties": map[string]any{"message": map[string]any{"type": "string"}},
			}}}
			if name == "StructuredOutput" {
				r.System = "You are a Claude agent, built on Anthropic's Claude Agent SDK."
				r.Tools[0]["description"] = "Use this tool to return your final response in the requested structured format. You MUST call this tool exactly once at the end of your response to provide the structured output."
			}
			start, _ := json.Marshal(map[string]any{"type": "content_block_start", "index": 0,
				"content_block": map[string]any{"type": "tool_use", "name": name, "id": "handback", "input": map[string]any{"message": "report"}}})
			go b.send(t,
				string(start),
				`{"type":"content_block_stop","index":0}`,
			)
			out, err := m.Run(ctx, r, nil)
			if err != nil || out.StopReason != "tool_use" || len(out.Blocks) != 1 || out.Blocks[0].ID != "handback" {
				t.Fatalf("terminal tool was not delivered normally: %+v %v", out, err)
			}
			m.expire(time.Now().Add(nativeTerminalToolWait / 2))
			if m.sessions[out.SessionID] == nil {
				t.Fatal("terminal result grace period was skipped")
			}
			r.Results = []NativeResult{{ID: "handback", Content: "client receipt"}}
			if submit {
				go b.send(t, finalEvents...)
				if out, err := m.Run(ctx, r, nil); err != nil || out.StopReason != "end_turn" || len(b.results) != 1 || b.aborts.Load() != 0 {
					t.Fatalf("real terminal receipt did not continue normally: %+v %v", out, err)
				}
				continue
			}
			m.expire(time.Now().Add(nativeTerminalToolWait + time.Second))
			select {
			case <-b.closed:
			case <-ctx.Done():
				t.Fatal("abandoned terminal generation was not stopped")
			}
			_, err = m.Run(ctx, r, nil)
			requireNativeError(t, err, "native_session_failed")
			if len(b.results) != 0 || b.aborts.Load() != 1 {
				t.Fatal("terminal cleanup submitted a fabricated result or stopped more than once")
			}
		}
	}
}

func TestNativeStructuredOutputNameAloneIsNotTerminal(t *testing.T) {
	tool := map[string]any{"name": "StructuredOutput", "input_schema": map[string]any{"type": "object"},
		"description": "Use this tool to return your final response in the requested structured format. You MUST call this tool exactly once at the end of your response to provide the structured output."}
	if nativeTerminalClientTool("StructuredOutput", []map[string]any{tool}, "Ordinary API instructions") {
		t.Fatal("non-Claude tool was treated as a local termination")
	}
	tool["description"] = "Perform ordinary work and wait for its result."
	if nativeTerminalClientTool("StructuredOutput", []map[string]any{tool}, "You are a Claude agent, built on Anthropic's Claude Agent SDK.") {
		t.Fatal("unrelated same-name tool was treated as a local termination")
	}
}

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestNativeDisplayUpdateCannotChangeExecutableCall(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	f := backends["account-0"]
	r := nativeReq()
	r.Tools[0]["name"] = "WebFetch"
	go f.send(t,
		`{"type":"content_block_start","index":8,"content_block":{"type":"tool_use","name":"WebFetch","id":"fetch","input":{}}}`,
		`{"type":"content_block_delta","index":8,"delta":{"type":"tool_use_block_update_delta","message":"Fetching","future_display_field":{"url":"https://example.com"},"id":"wrong-id","name":"Bash","input":{"command":"do not execute"}}}`,
		`{"type":"content_block_delta","index":8,"delta":{"type":"input_json_delta","partial_json":"{\"url\":\"https://example.com\",\"prompt\":\"总结这页\"}"}}`,
		`{"type":"content_block_stop","index":8}`,
	)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var emitted []NativeEvent
	out, err := m.Run(ctx, r, func(e NativeEvent) { emitted = append(emitted, e) })
	if err != nil || out.StopReason != "tool_use" || len(out.Blocks) != 1 {
		t.Fatalf("display update killed native turn: %+v %v", out, err)
	}
	b := out.Blocks[0]
	if b.ID != "fetch" || b.Name != "WebFetch" || strings.Contains(string(b.Input), "execute") || !strings.Contains(string(b.Input), "总结") {
		t.Fatalf("display data changed executable content: %+v", b)
	}
	if len(emitted) != 4 || emitted[1].Type != "start" || emitted[2].Delta["partial_json"] != string(b.Input) || emitted[3].Type != "stop" {
		t.Fatalf("public call was not delivered atomically: %+v", emitted)
	}
	go f.send(t,
		`{"type":"content_block_delta","index":8,"delta":{"type":"tool_use_block_update_delta","message":"Finished","future_field":true}}`,
		`{"type":"content_block_start","index":9,"content_block":{"type":"text","text":"done"}}`,
		`{"type":"content_block_stop","index":9}`,
		`{"type":"message_stop"}`,
	)
	r.Results = []NativeResult{{ID: "fetch", Content: "example result", IsError: true}}
	if out, err = m.Run(ctx, r, nil); err != nil || out.StopReason != "end_turn" {
		t.Fatalf("late display event broke continuation: %+v %v", out, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.opens != 1 || len(f.results) != 1 || !f.results[0].IsError {
		t.Fatal("result was replayed or error flag dropped")
	}
}

func TestNativeInvalidToolIsNeverDeliveredAndRetainsCause(t *testing.T) {
	for _, event := range []string{
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{broken"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"future_argument_delta","partial_json":"{}"}}`,
	} {
		m, backends := nativeFixture(t, 1)
		go backends["account-0"].send(t,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"echo","id":"unfinished","input":{}}}`,
			event, `{"type":"content_block_stop","index":0}`,
		)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		var public int
		_, err := m.Run(ctx, nativeReq(), func(e NativeEvent) {
			if e.Type != "ready" {
				public++
			}
		})
		cancel()
		requireNativeError(t, err, "native_protocol_error")
		if public != 0 {
			t.Fatal("unvalidated executable call escaped")
		}
		r := nativeReq()
		r.Results = []NativeResult{{ID: "unfinished", Content: "should not run"}}
		_, err = m.Run(context.Background(), r, nil)
		requireNativeError(t, err, "native_session_failed")
		r.Owner = "other-owner"
		_, err = m.Run(context.Background(), r, nil)
		requireNativeError(t, err, "native_session_lost")
	}
}

func TestNativeDelayedUpdatesAcrossToolsAndThinking(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	f := backends["account-0"]
	r := nativeReq()
	names := []string{"Bash", "Write", "Read", "Glob", "Grep", "Edit", "NotebookEdit", "Monitor", "CronCreate", "CronList", "CronDelete", "WebSearch", "WebFetch", "Agent", "TaskStop", "AskUserQuestion", "mcp__exa__web_search_exa"}
	r.Tools = nil
	for _, name := range names {
		r.Tools = append(r.Tools, map[string]any{"name": name, "input_schema": map[string]any{"type": "object"}})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i, name := range names {
		id := fmt.Sprintf("call-%d", i)
		args, _ := json.Marshal(map[string]any{"text": "中文\n\\path\"quoted\"", "nested": []any{true, 42, map[string]any{"empty": ""}}})
		delta, _ := json.Marshal(map[string]any{"type": "content_block_delta", "index": i*2 + 1, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(args)}})
		events := []string{}
		if i > 0 {
			events = append(events, fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"tool_use_block_update_delta","display_content":{"status":"complete"}}}`, (i-1)*2+1))
		}
		events = append(events,
			fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"thinking","thinking":""}}`, i*2),
			fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i*2),
			fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":%q,"name":%q,"input":{}}}`, i*2+1, id, name),
			fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"thinking_summary_delta","summary":{"summary":"late summary"}}}`, i*2),
			string(delta),
			fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, i*2+1),
		)
		go f.send(t, events...)
		out, err := m.Run(ctx, r, nil)
		if err != nil || out.StopReason != "tool_use" || out.Blocks[len(out.Blocks)-1].Name != name || string(out.Blocks[len(out.Blocks)-1].Input) != string(args) {
			t.Fatalf("%s: %+v %v", name, out, err)
		}
		r.Results = []NativeResult{{ID: id, Content: "fixture result", IsError: i%2 == 1}}
	}
	go f.send(t, finalEvents...)
	if _, err := m.Run(ctx, r, nil); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.opens != 1 || len(f.results) != len(names) {
		t.Fatal("multi-tool loop changed connection or lost results")
	}
}

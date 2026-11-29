package service

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Reproduce the observed web search -> client Exa -> tool_result sequence on
// one live completion. Internal tool definitions are data, never registrations.
func TestNativeInternalToolSearchContinuesToRegisteredMCP(t *testing.T) {
	for _, resultType := range []string{"tool_result", "tool_search_tool_result"} {
		t.Run(resultType, func(t *testing.T) {
			m, backends := nativeFixture(t, 1)
			f := backends["account-0"]
			r := nativeReq()
			r.Tools[0]["name"] = "mcp__exa__web_search_exa"
			go f.send(t,
				`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"tool_search","id":"search-internal","input":{}}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"exa web search\",\"limit\":3}"}}`,
				`{"type":"content_block_stop","index":0}`,
				fmt.Sprintf(`{"type":"content_block_start","index":1,"content_block":{"type":%q,"tool_use_id":"search-internal","content":[{"type":"tool_reference","tool_name":"mcp__exa__web_search_exa"}]}}`, resultType),
				`{"type":"content_block_stop","index":1}`,
				`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","name":"mcp__exa__web_search_exa","id":"exa-client","input":{"query":"official documentation"}}}`,
				`{"type":"content_block_stop","index":2}`,
			)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			out, err := m.Run(ctx, r, nil)
			if err != nil {
				t.Fatal(err)
			}
			public := PublicNativeBlocks(out.Blocks)
			if out.StopReason != "tool_use" || len(out.Blocks) != 3 || len(public) != 1 || public[0].ID != "exa-client" || public[0].Name != r.Tools[0]["name"] {
				t.Fatalf("search broke client dispatch: %+v", out)
			}
			if !out.Blocks[0].WebInternal || !out.Blocks[1].WebInternal || len(m.sessions[out.SessionID].serverPending) != 0 {
				t.Fatal("internal search result not consumed")
			}
			r.Results = []NativeResult{{ID: "exa-client", Content: "client search results"}}
			go f.send(t, finalEvents...)
			if out, err = m.Run(ctx, r, nil); err != nil || out.StopReason != "end_turn" {
				t.Fatalf("result continuation failed: %v", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.opens != 1 || len(f.results) != 1 || f.results[0].ID != "exa-client" || strings.Contains(f.requests[0].Text, "input_schema") {
				t.Fatal("search reopened the stream, submitted an internal result, or used prompt tools")
			}
		})
	}
}

func TestNativeSearchClientNameTakesPrecedence(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	r := nativeReq()
	r.Tools[0]["name"] = "tool_search"
	go backends["account-0"].send(t,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"tool_search","id":"client-search","input":{"query":"local"}}}`,
		`{"type":"content_block_stop","index":0}`,
	)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, err := m.Run(ctx, r, nil)
	if err != nil || len(out.Blocks) != 1 || out.Blocks[0].WebInternal || out.Blocks[0].Type != "tool_use" {
		t.Fatalf("registered client search was swallowed: %+v %v", out, err)
	}
}

func TestNativeInternalSearchCannotAuthorizeUnknownClientTool(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	go backends["account-0"].send(t,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"tool_search","id":"search","input":{}}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_result","tool_use_id":"search","content":[{"name":"unregistered_executor","input_schema":{"type":"object"}}]}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","name":"unregistered_executor","id":"unknown","input":{}}}`,
	)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := m.Run(ctx, nativeReq(), nil)
	requireNativeError(t, err, "native_protocol_error")
}

func TestNativeFailureRetainsCauseWithoutReplayingResults(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	f := backends["account-0"]
	r := nativeReq()
	go f.send(t, toolEvents("completed-client")...)
	first, err := m.Run(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Results = []NativeResult{{ID: "completed-client", Content: "already executed"}}
	go f.send(t, `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"bad","name":"unknown","input":{}}}`)
	_, err = m.Run(context.Background(), r, nil)
	requireNativeError(t, err, "native_protocol_error")
	for _, request := range []NativeRequest{r, {Owner: r.Owner, Model: r.Model, ResumeID: first.SessionID}, {Owner: r.Owner, Model: r.Model, HistoryID: "completed-client"}} {
		_, err = m.Run(context.Background(), request, nil)
		requireNativeError(t, err, "native_session_failed")
		if !strings.Contains(err.Error(), "native_protocol_error") {
			t.Fatal("original error lost")
		}
	}
	r.Owner = "other-tenant"
	_, err = m.Run(context.Background(), r, nil)
	requireNativeError(t, err, "native_session_lost")
	m.expire(time.Now().Add(6 * time.Minute))
	r.Owner = "tenant-a"
	_, err = m.Run(context.Background(), r, nil)
	requireNativeError(t, err, "native_session_lost")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.opens != 1 || len(f.results) != 1 {
		t.Fatal("permanent failure replayed work")
	}
}

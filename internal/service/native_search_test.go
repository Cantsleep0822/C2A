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
	requireNativeError(t, err, "native_session_failed")
	if failure := err.(*NativeError); failure.Status != 422 || failure.CauseCode != "native_protocol_error" || failure.RetryAfter != 0 {
		t.Fatalf("unrecoverable result advertised as retryable: %+v", failure)
	}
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
	r.Owner = "tenant-a"
	m.expire(time.Now().Add(6 * time.Minute))
	_, err = m.Run(context.Background(), r, nil)
	requireNativeError(t, err, "native_session_failed")
	m.expire(time.Now().Add(nativeFailureTTL + time.Second))
	_, err = m.Run(context.Background(), r, nil)
	requireNativeError(t, err, "native_session_lost")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.opens != 1 || len(f.results) != 1 {
		t.Fatal("permanent failure replayed work")
	}
}

func TestNativeWebArtifactKeepsListAgentsContinuation(t *testing.T) {
	for _, tc := range []struct {
		name, origin, resultType string
		register                 bool
	}{
		{"Artifact", "", "tool_result", false},
		{"Artifact", ",\"tool_origin\":\"first_party\"", "artifact_tool_result", true},
		{"future_web_tool", ",\"tool_origin\":\"first_party\"", "tool_result", false},
	} {
		t.Run(tc.name+tc.resultType, func(t *testing.T) {
			m, backends := nativeFixture(t, 1)
			f := backends["account-0"]
			r := nativeReq()
			r.Tools[0]["name"] = "ListAgents"
			if tc.register {
				r.Tools = append(r.Tools, map[string]any{"name": tc.name, "input_schema": map[string]any{"type": "object"}})
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			go f.send(t,
				`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"list-agents","name":"ListAgents","input":{}}}`,
				`{"type":"content_block_stop","index":0}`,
			)
			first, err := m.Run(ctx, r, nil)
			if err != nil || first.StopReason != "tool_use" {
				t.Fatalf("ListAgents did not reach the client: %+v %v", first, err)
			}
			r.Results = []NativeResult{{ID: "list-agents", Content: "Explore is running"}}
			go f.send(t,
				fmt.Sprintf(`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"account-artifact","name":%q,"input":{"action":"list"}%s}}`, tc.name, tc.origin),
				`{"type":"content_block_stop","index":1}`,
				fmt.Sprintf(`{"type":"content_block_start","index":2,"content_block":{"type":%q,"tool_use_id":"account-artifact","content":[{"type":"text","text":"account history"}]}}`, tc.resultType),
				`{"type":"content_block_stop","index":2}`,
				`{"type":"content_block_start","index":3,"content_block":{"type":"text","text":"continued"}}`,
				`{"type":"content_block_stop","index":3}`,
				`{"type":"message_stop"}`,
			)
			out, err := m.Run(ctx, r, func(e NativeEvent) {
				if e.Type != "ready" && e.Type != "metadata" && e.Index != 2 {
					t.Errorf("private tool event reached the public stream: %+v", e)
				}
			})
			public := PublicNativeBlocks(out.Blocks)
			if err != nil || out.SessionID != first.SessionID || out.StopReason != "end_turn" || len(out.Blocks) != 3 || len(public) != 1 || public[0].Text != "continued" {
				t.Fatalf("web activity interrupted or leaked through the native session: %+v %v", out, err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.opens != 1 || len(f.results) != 1 || f.results[0].ID != "list-agents" {
				t.Fatalf("native bridge reopened or submitted a first-party result: %+v", f.results)
			}
		})
	}
}

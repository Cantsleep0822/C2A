package service

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"gopkg.in/yaml.v3"
)

func forkSnapshotFixture(conversation, prefix string) *nativeForkSnapshot {
	return &nativeForkSnapshot{ID: conversation, Leaf: prefix + "-a", Settings: json.RawMessage(`{"enabled_web_search":false,"future_setting":7}`), Messages: []json.RawMessage{
		json.RawMessage(fmt.Sprintf(`{"uuid":%q,"parent_message_uuid":"00000000-0000-4000-8000-000000000000","sender":"human","content":[{"type":"text","text":"original question"}],"attachments":[],"stop_reason":null}`, prefix+"-u")),
		json.RawMessage(fmt.Sprintf(`{"uuid":%q,"parent_message_uuid":%q,"sender":"assistant","content":[{"type":"thinking","thinking":"","signature":"opaque-signature","future_field":{"n":9007199254740993}},{"type":"redacted_thinking","data":"opaque-redacted"},{"type":"tool_use","id":"real-tool-id","name":"echo","input":{"n":9007199254740993}},{"type":"tool_result","tool_use_id":"real-tool-id","content":[{"type":"text","text":"real result"}],"is_error":false},{"type":"text","text":"done"}],"stop_reason":"end_turn"}`, prefix+"-a", prefix+"-u")),
	}}
}

func TestNativeForkRequiresExactNativeBranch(t *testing.T) {
	source := forkSnapshotFixture("source", "old")
	branch, err := nativeForkBranch(source, "old-a")
	if err != nil {
		t.Fatal(err)
	}
	target := forkSnapshotFixture("target", "new")
	if parent, err := validateNativeFork(source, branch, target); err != nil || parent != "new-a" {
		t.Fatalf("valid native fork rejected: %s %v", parent, err)
	}
	for _, tc := range []struct{ name, from, to string }{
		{"thinking_signature", "opaque-signature", "other-signature"},
		{"hidden_redacted", "opaque-redacted", "lost-redacted"},
		{"large_integer", "9007199254740993", "9007199254740992"},
		{"tool_result", "real result", "invented result"},
		{"tool_id", "real-tool-id", "changed-tool-id"},
		{"unknown_field", `"future_field":{"n":9007199254740993}`, `"future_field":{}`},
		{"empty_thinking", `"thinking":"",`, ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate := forkSnapshotFixture("target", "new")
			candidate.Messages[1] = json.RawMessage(strings.ReplaceAll(string(candidate.Messages[1]), tc.from, tc.to))
			_, err := validateNativeFork(source, branch, candidate)
			requireNativeError(t, err, "native_fork_state_mismatch")
		})
	}
	target.Messages = target.Messages[:1]
	_, err = validateNativeFork(source, branch, target)
	requireNativeError(t, err, "native_fork_incomplete")
	target = forkSnapshotFixture("target", "new")
	target.Settings = json.RawMessage(`{}`)
	_, err = validateNativeFork(source, branch, target)
	requireNativeError(t, err, "native_fork_settings")
	target = forkSnapshotFixture("target", "new")
	target.Messages[0] = json.RawMessage(strings.ReplaceAll(string(target.Messages[0]), "00000000-0000-4000-8000-000000000000", "new-a"))
	_, err = validateNativeFork(source, branch, target)
	requireNativeError(t, err, "native_fork_incomplete")
}

func connectFrame(flags byte, payload []byte) []byte {
	b := make([]byte, 5)
	b[0] = flags
	binary.BigEndian.PutUint32(b[1:], uint32(len(payload)))
	return append(b, payload...)
}

func TestNativeForkAcknowledgementIdentityAndTrailers(t *testing.T) {
	id := nativeMutation{SessionID: "our-mutation", Version: "1"}
	for _, tc := range []struct {
		name, body string
		done       bool
		fail       string
	}{
		{"accepted_is_not_applied", `{"event":{"mutationAccepted":{"mutationId":{"sessionId":"our-mutation","version":"1"}}}}`, false, ""},
		{"foreign_ack", `{"event":{"mutationAck":{"highWaterMark":{"sessionId":"someone-else","version":"1"},"applied":true}}}`, false, ""},
		{"wrong_version", `{"event":{"mutationAck":{"highWaterMark":{"sessionId":"our-mutation","version":"2"},"applied":true}}}`, false, ""},
		{"applied", `{"event":{"mutationAck":{"highWaterMark":{"sessionId":"our-mutation","version":"1"},"applied":true}}}`, true, ""},
		{"async_failure", `{"event":{"update":{"mutationAcks":[{"highWaterMark":{"sessionId":"our-mutation","version":"1"},"error":{"error":{"type":"stale_parent"}}}]}}}`, false, "native_fork_mutation_rejected"},
		{"async_quota", `{"event":{"mutationAck":{"highWaterMark":{"sessionId":"our-mutation","version":"1"},"error":{"error":{"type":"rate_limit_error","rateLimit":{"retryAfterSeconds":"3600"}}}}}}`, false, "upstream_rate_limited"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done, err := readNativeAckFrames(bytes.NewReader(append(connectFrame(0, []byte(tc.body)), connectFrame(2, []byte(`{}`))...)), id)
			if done != tc.done {
				t.Fatalf("wrong completion: %v", done)
			}
			if tc.fail != "" {
				requireNativeError(t, err, tc.fail)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
	_, err := readNativeAckFrames(bytes.NewReader(connectFrame(2, []byte(`{"error":{"code":"permission_denied"}}`))), id)
	requireNativeError(t, err, "native_fork_stream_rejected")
	header := make([]byte, 5)
	binary.BigEndian.PutUint32(header[1:], 16<<20+1)
	_, err = readNativeAckFrames(bytes.NewReader(header), id)
	requireNativeError(t, err, "native_fork_protocol")
}

func TestNativeForkTransportWaitsForAppliedAndEntireCopy(t *testing.T) {
	var mutation nativeMutation
	var actions, streams, reads atomic.Int32
	source := forkSnapshotFixture("source", "old")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/organizations/source-org/chat_conversations/source":
			json.NewEncoder(w).Encode(source)
		case nativeRPCPath + "PerformAction":
			actions.Add(1)
			if r.Header.Get("X-Organization-UUID") != "target-org" {
				t.Error("source identity used for target fork")
			}
			var body map[string]json.RawMessage
			json.NewDecoder(r.Body).Decode(&body)
			if len(body) != 2 || body["continueBranchAsNewChat"] == nil {
				t.Error("fork contains unexpected history/message payload")
			}
			var header struct {
				ConversationID string         `json:"conversationId"`
				MutationID     nativeMutation `json:"mutationId"`
			}
			json.Unmarshal(body["header"], &header)
			mutation = header.MutationID
			if header.ConversationID != "target" {
				t.Error("source conversation mutated")
			}
			io.WriteString(w, `{}`)
		case nativeRPCPath + "StreamTimeline":
			w.Header().Set("Content-Type", "application/connect+json")
			if streams.Add(1) == 1 {
				w.Write(connectFrame(2, []byte(`{}`)))
				return
			}
			data, _ := json.Marshal(map[string]any{"event": map[string]any{"mutationAck": map[string]any{"highWaterMark": mutation, "applied": true}}})
			w.Write(connectFrame(0, data))
		case "/api/organizations/target-org/chat_conversations/target":
			target := forkSnapshotFixture("target", "new")
			if reads.Add(1) == 1 {
				target.Messages = target.Messages[:1]
			}
			json.NewEncoder(w).Encode(target)
		default:
			t.Errorf("unexpected upstream request: %s", r.URL.Path)
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	a := &claudeNativeBackend{baseURL: server.URL, client: NewClaudeAI("source-cookie", "", "source", "source-org"), conversation: "source"}
	b := &claudeNativeBackend{baseURL: server.URL, client: NewClaudeAI("target-cookie", "", "target", "target-org"), conversation: "target"}
	defer a.Close()
	defer b.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	parent, err := b.copyNativeBranch(ctx, a, "old-a")
	if err != nil || parent != "new-a" || actions.Load() != 1 || streams.Load() != 2 || reads.Load() != 2 {
		t.Fatalf("fork verification failed %s %v actions=%d streams=%d reads=%d", parent, err, actions.Load(), streams.Load(), reads.Load())
	}
}

func TestNativeForkDoesNotTransplantInterruptedToolTurn(t *testing.T) {
	var actions atomic.Int32
	source := forkSnapshotFixture("source", "old")
	source.Messages[1] = json.RawMessage(strings.ReplaceAll(string(source.Messages[1]), `"end_turn"`, `"usage_limit"`))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			actions.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(source)
	}))
	defer server.Close()
	a := &claudeNativeBackend{baseURL: server.URL, client: NewClaudeAI("fixture", "", "a", "org"), conversation: "source"}
	defer a.Close()
	b := &claudeNativeBackend{baseURL: server.URL, client: NewClaudeAI("fixture", "", "b", "org"), conversation: "target"}
	defer b.Close()
	_, err := b.copyNativeBranch(context.Background(), a, "old-a")
	requireNativeError(t, err, "native_fork_active_turn")
	if actions.Load() != 0 {
		t.Fatal("interrupted turn copied as if it were complete")
	}
}

func completeForkFixture(t *testing.T, m *NativeManager, backends map[string]*fakeNative) NativeTurn {
	t.Helper()
	go backends["account-0"].send(t, append([]string{`{"type":"message_start","message":{"uuid":"old-parent"}}`}, finalEvents...)...)
	out, err := m.Run(context.Background(), nativeReq(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestNativeForkManagerPreservesIdentityAndToolStreamLifetime(t *testing.T) {
	m, backends := nativeFixture(t, 3)
	first := completeForkFixture(t, m, backends)
	m.forkPolicy = nativeForkPolicy{enabled: true, budget: 40 * time.Millisecond, attempts: 2}
	var forks int
	m.forkBackend = func(ctx context.Context, original NativeBackend, saved *repository.NativeContinuation, target repository.Account, parent, model string) (NativeBackend, string, error) {
		forks++
		if original != backends["account-0"] || parent != "old-parent" || model != nativeReq().Model || target.Email != "account-2" {
			t.Fatal("wrong source/eligible target")
		}
		return backends["account-2"], "new-parent", nil
	}
	m.quotas.observeLimit("account-0", nativeReq().Model, nil, time.Now())
	m.quotas.observeLimit("account-1", nativeReq().Model, nil, time.Now())
	r := nativeReq()
	r.ResumeID = first.SessionID
	r.Text = "next genuine user message"
	go backends["account-2"].send(t, append([]string{`{"type":"message_start","message":{"uuid":"new-assistant"}}`}, toolEvents("migrated-call")...)...)
	second, err := m.Run(context.Background(), r, nil)
	if err != nil || second.SessionID != first.SessionID || second.Account != "account-2" || forks != 1 {
		t.Fatalf("failed migration %+v %v", second, err)
	}
	if backends["account-0"].opens != 1 || backends["account-2"].parents[0] != "new-parent" || backends["account-2"].requests[0].Text != r.Text {
		t.Fatal("history replayed or original account generated again")
	}
	// Lifetime must extend beyond the short migration budget and API turn.
	time.Sleep(70 * time.Millisecond)
	r.Text = ""
	r.Results = []NativeResult{{ID: "migrated-call", Content: "actual local result"}}
	go backends["account-2"].send(t, finalEvents...)
	third, err := m.Run(context.Background(), r, nil)
	if err != nil || third.StopReason != "end_turn" || len(backends["account-2"].results) != 1 || len(backends["account-0"].results) != 0 {
		t.Fatalf("migrated tool stream expired/replayed: %v", err)
	}
	if m.Status(nil).ActiveCompletions != 0 {
		t.Fatal("migration leaked account slots")
	}
}

func TestNativeForkFailurePreservesSourceAndCachesNegativeResult(t *testing.T) {
	m, backends := nativeFixture(t, 2)
	first := completeForkFixture(t, m, backends)
	m.forkPolicy = nativeForkPolicy{enabled: true, budget: time.Second, attempts: 2}
	var forks int
	m.forkBackend = func(context.Context, NativeBackend, *repository.NativeContinuation, repository.Account, string, string) (NativeBackend, string, error) {
		forks++
		return nil, "", forkError("permission", "target not authorized")
	}
	m.quotas.observeLimit("account-0", nativeReq().Model, nil, time.Now())
	r := nativeReq()
	r.ResumeID = first.SessionID
	r.Text = "follow up"
	for range 2 {
		_, err := m.Run(context.Background(), r, nil)
		requireNativeError(t, err, "native_account_rate_limited")
	}
	if forks != 1 || m.Status(nil).ActiveCompletions != 0 || m.sessions[first.SessionID].account != "account-0" || m.sessions[first.SessionID].parent != "old-parent" {
		t.Fatal("failed fork moved binding, retried pool or leaked slots")
	}
	// Once A's quota resets it can still use its original genuine parent.
	m.quotas.success("account-0", r.Model, time.Now().Add(2*time.Hour))
	go func() {
		for {
			backends["account-0"].mu.Lock()
			n := backends["account-0"].opens
			backends["account-0"].mu.Unlock()
			if n == 2 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		backends["account-0"].send(t, finalEvents...)
	}()
	_, err := m.Run(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if backends["account-0"].parents[1] != "old-parent" {
		t.Fatal("source parent overwritten")
	}
}

func TestNativeForkNoWorkOnNormalRequestsOrPendingReceipts(t *testing.T) {
	m, backends := nativeFixture(t, 1)
	m.forkPolicy = nativeForkPolicy{enabled: true, budget: time.Second, attempts: 1}
	m.forkBackend = func(context.Context, NativeBackend, *repository.NativeContinuation, repository.Account, string, string) (NativeBackend, string, error) {
		t.Fatal("forked a normal request or live tool")
		return nil, "", nil
	}
	go backends["account-0"].send(t, toolEvents("live-tool")...)
	first, err := m.Run(context.Background(), nativeReq(), nil)
	if err != nil {
		t.Fatal(err)
	}
	m.quotas.observeLimit(first.Account, nativeReq().Model, nil, time.Now())
	r := nativeReq()
	r.ResumeID = first.SessionID
	r.Text = ""
	r.Results = []NativeResult{{ID: "live-tool", Content: "real result"}}
	go backends["account-0"].send(t, finalEvents...)
	_, err = m.Run(context.Background(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(backends["account-0"].results) != 1 {
		t.Fatal("receipt not delivered exactly once to original stream")
	}
}

func TestNativeForkDeadlineCancellationReleasesCandidateReservation(t *testing.T) {
	m, backends := nativeFixture(t, 2)
	first := completeForkFixture(t, m, backends)
	m.forkPolicy = nativeForkPolicy{enabled: true, budget: 30 * time.Millisecond, attempts: 2}
	m.forkBackend = func(ctx context.Context, _ NativeBackend, _ *repository.NativeContinuation, _ repository.Account, _, _ string) (NativeBackend, string, error) {
		<-ctx.Done()
		return nil, "", ctx.Err()
	}
	m.quotas.observeLimit(first.Account, nativeReq().Model, nil, time.Now())
	r := nativeReq()
	r.ResumeID = first.SessionID
	start := time.Now()
	_, err := m.Run(context.Background(), r, nil)
	if err == nil || time.Since(start) > 500*time.Millisecond || m.Status(nil).ActiveCompletions != 0 {
		t.Fatalf("migration timeout not bounded: %v", err)
	}
}

func TestNativeRecoveryPreservesRealReceiptsAndDoesNotReplay(t *testing.T) {
	before, _ := yaml.Marshal(config.Get())
	t.Cleanup(func() { _ = config.ConfigurePersistence(before, nil) })
	t.Setenv("DATA_DIR", t.TempDir())
	t.Setenv("TURSO_DATABASE_URL", "")
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repository.CloseDB() })
	m, backends := nativeFixture(t, 1)
	m.forkPolicy = nativeForkPolicy{enabled: true}
	m.forkBackend = newNativeForkBackend
	go backends["account-0"].send(t, toolEvents("ran-once")...)
	first, err := m.Run(context.Background(), nativeReq(), nil)
	if err != nil {
		t.Fatal(err)
	}
	r := nativeReq()
	r.ResumeID = first.SessionID
	r.Text = ""
	r.Results = []NativeResult{{ID: "ran-once", Content: []any{map[string]any{"type": "text", "text": "file successfully written", "future": json.Number("9007199254740993")}}}}
	go backends["account-0"].send(t, `{"type":"message_delta","delta":{"stop_reason":"usage_limit"}}`, `{"type":"message_stop"}`)
	_, err = m.Run(context.Background(), r, nil)
	var ne *NativeError
	if !errors.As(err, &ne) || !ne.NoRetry || ne.Status != 422 {
		t.Fatalf("unsafe replay advice: %v", err)
	}
	record, err := repository.LoadNativeRecovery(context.Background(), first.SessionID)
	if err != nil || record == nil || !bytes.Contains(record.Payload, []byte("9007199254740993")) || !bytes.Contains(record.Payload, []byte("file successfully written")) {
		t.Fatalf("lost genuine receipt %v", err)
	}
	_, err = m.Run(context.Background(), r, nil)
	if err == nil || len(backends["account-0"].results) != 1 {
		t.Fatal("quota retry repeated delivered result")
	}
}

func BenchmarkNativeReceiptRetention(b *testing.B) {
	r := NativeResult{ID: "actual-id", Content: strings.Repeat("x", 256<<10)}
	s := nativeSession{receipts: make([]NativeResult, 0, 1)}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		s.receipts = s.receipts[:0]
		s.receiptBytes = 0
		s.keepReceipt(r)
	}
}

func TestNativeForkColdFailureKeepsDurableSourceWhenChatDeleteEnabled(t *testing.T) {
	before, _ := yaml.Marshal(config.Get())
	t.Cleanup(func() { _ = config.ConfigurePersistence(before, nil) })
	t.Setenv("TURSO_DATABASE_URL", "")
	t.Setenv("DATA_DIR", t.TempDir())
	_ = config.ConfigurePersistence([]byte("delete_chat: true\n"), nil)
	if err := repository.InitDB(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repository.CloseDB() })
	m, _ := nativeFixture(t, 2)
	m.forkPolicy = nativeForkPolicy{enabled: true, budget: time.Second, attempts: 1}
	m.resumeBackend = func(context.Context, *repository.NativeContinuation) (NativeBackend, error) {
		t.Fatal("exhausted source was connected for generation")
		return nil, nil
	}
	m.forkBackend = func(ctx context.Context, backend NativeBackend, saved *repository.NativeContinuation, target repository.Account, parent, model string) (NativeBackend, string, error) {
		if backend != nil || saved == nil || saved.ParentID != "retained-parent" {
			t.Fatal("missing cold checkpoint")
		}
		return nil, "", forkError("permission", "target cannot copy source")
	}
	saved := &repository.NativeContinuation{SessionID: "ns-cold-quota", Owner: "tenant-a", Account: "account-0", Model: nativeReq().Model, ConversationID: "retained-conversation", ParentID: "retained-parent", ProtectedAfterQuota: true}
	if err := repository.SaveNativeContinuation(context.Background(), saved); err != nil {
		t.Fatal(err)
	}
	m.quotas.observeLimit("account-0", saved.Model, nil, time.Now())
	r := nativeReq()
	r.ResumeID = saved.SessionID
	for range 2 {
		_, err := m.Run(context.Background(), r, nil)
		requireNativeError(t, err, "native_account_rate_limited")
	}
	retained, err := repository.LoadNativeContinuation(context.Background(), saved.Owner, saved.SessionID, "")
	if err != nil || retained == nil || retained.Account != "account-0" || retained.ParentID != "retained-parent" || m.sessions[saved.SessionID] == nil || m.sessions[saved.SessionID].closed {
		t.Fatalf("cold failed migration consumed source: %+v %v", retained, err)
	}
}

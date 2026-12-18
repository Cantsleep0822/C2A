package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Only a closed web input may start a wait. Pending decisions are scoped to
// the current completion and resolved by the original tool_use_id. No watcher
// goroutine or extra request is needed on ordinary client and server calls.
type webToolWait map[string]webToolDecision

type webToolDecision struct {
	name, key       string
	until           time.Time
	allowOnce, sent bool
}

const (
	webPromptGrace = time.Second
	webResultGrace = 12 * time.Second
)

func (w *webToolWait) track(b NativeBlock, observe NativeObserver) {
	key, _ := b.Field("approval_key").(string)
	var timeout time.Duration
	switch {
	case b.Name == "list_mcp_resources", b.Name == "read_resource_link":
		timeout = webResultGrace
	case webSuggestionTool(b.Name), b.Name == "fetch_sports_data", b.Name == "search_plugins",
		b.Name == "search_skills", b.Name == "search_mcp_registry":
		timeout = 45 * time.Second
	}
	if key == "" && timeout == 0 && !b.unverifiedWeb && b.Field("awaiting_approval") != true && b.Field("approval_options") == nil && b.approvalNotice == "" {
		return
	}
	pending := webToolDecision{name: b.Name, key: key}
	if key == "" {
		pending.key = b.approvalNotice
	}
	if pending.key != "" {
		// Invalid source names, already-resolved requests and policy denials
		// often return immediately despite having approval metadata.
		timeout = webPromptGrace
		pending.allowOnce = key != "" && allowResourceOnce(b, key)
		observe.record(NativeObservation{Stage: "web_approval_wait"})
	} else if timeout == 0 {
		timeout = webResultGrace
	}
	pending.until = time.Now().Add(timeout)
	if *w == nil {
		*w = make(webToolWait)
	}
	(*w)[b.ID] = pending
}

func hasWebConnectorState(b NativeBlock) bool {
	for _, key := range [...]string{"mcp_auth_required", "mcp_elicitation", "connector_id", "mcp_server_url",
		"mcp_server_id", "connector_url", "approval_notices", "approval_rich_notices", "file_inputs"} {
		if raw := b.Extra[key]; len(raw) != 0 && string(raw) != "null" {
			return true
		}
	}
	return false
}

// The default covers only one listing of a built-in public catalog. An
// explicit deployment setting replaces it, including an empty deny-all list.
// Reading a resource always requires operator opt-in.
func allowResourceOnce(b NativeBlock, key string) bool {
	if !b.WebInternal || b.Type != "server_tool_use" || b.ID == "" || b.Name != key || b.Field("approval_key") != key ||
		(b.Name != "list_mcp_resources" && b.Name != "read_resource_link") || nativeWebIncomplete(b) ||
		hasWebConnectorState(b) {
		return false
	}
	if origin := b.Field("tool_origin"); origin != nil && origin != "first_party" {
		return false
	}
	if decline := b.Field("approval_decline_by_default"); decline != nil && decline != false {
		return false
	}
	args := make(map[string]string, 2)
	dec := json.NewDecoder(bytes.NewReader(b.Input))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok || (name != "source" && name != "uri") {
			return false
		}
		if _, exists := args[name]; exists {
			return false
		}
		var value string
		if dec.Decode(&value) != nil || value == "" {
			return false
		}
		args[name] = value
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return false
	}
	if _, err := dec.Token(); err != io.EOF {
		return false
	}
	source := args["source"]
	if source != "Claude Docs" && source != "visualize" {
		return false
	}
	if b.Name == "list_mcp_resources" && len(args) != 1 || b.Name == "read_resource_link" && (len(args) != 2 || !publicResourceURI(args["uri"])) {
		return false
	}
	options, _ := b.Field("approval_options").([]any)
	if len(options) != 1 || options[0] != "once" {
		return false
	}
	sources, configured := os.LookupEnv("CLAUDE_WEB_READONLY_SOURCES")
	listing := b.Name == "list_mcp_resources"
	if !configured {
		return listing
	}
	for entry := range strings.SplitSeq(sources, ",") {
		entry = strings.TrimSpace(entry)
		if entry == source || listing && entry == "list:"+source {
			return true
		}
	}
	return false
}

// A read must be for connector-owned resources, never an arbitrary
// network location, a file URL, or a credential embedded in a URI.
func publicResourceURI(uri string) bool {
	if len(uri) > 1024 || strings.ContainsAny(uri, "?#@%\\\r\n\t ") || strings.Contains(uri, "..") {
		return false
	}
	scheme, path, ok := strings.Cut(uri, "://")
	return ok && path != "" && (scheme == "skill" || scheme == "resource" || scheme == "docs")
}

func (w webToolWait) deadline() time.Time {
	var next time.Time
	for _, d := range w {
		if next.IsZero() || d.until.Before(next) {
			next = d.until
		}
	}
	return next
}

// A separate prompt notification may precede the last input fragment.
// Only bind it to a known, pending website call. It cannot grant access.
func (s *nativeSession) webApprovalNotice(e nativeWireEvent, blocks []NativeBlock, open map[int]int) error {
	id, key := e.ToolUseID, e.ApprovalKey
	if id == "" || key == "" || !s.serverPending[id] || !s.webCalls[id] {
		return nil
	}
	if _, exists := s.webWait[id]; exists {
		return s.webWait.approval(id, key)
	}
	for _, index := range open {
		b := &blocks[index]
		if b.ID != id || !b.WebInternal || b.Type != "server_tool_use" {
			continue
		}
		if current, _ := b.Field("approval_key").(string); current != "" && current != key {
			return nativeProtocolError("web approval key does not match its tool call")
		}
		if b.approvalNotice != "" && b.approvalNotice != key {
			return nativeProtocolError("conflicting web approval notifications")
		}
		b.approvalNotice = key
		return nil
	}
	if s.webWait == nil {
		s.webWait = make(webToolWait)
	}
	s.webWait[id] = webToolDecision{name: s.serverCalls[id]}
	return s.webWait.approval(id, key)
}

func (w webToolWait) approval(id, key string) error {
	d, ok := w[id]
	if !ok || d.sent || key == "" {
		return nil
	}
	if d.key != "" && d.key != key {
		return nativeProtocolError("web approval key does not match its tool call")
	}
	// A late standalone key lacks the original approval contract. Only a
	// decline may be sent for such a notification.
	if d.key == "" {
		d.key = key
		d.until = time.Now().Add(webPromptGrace)
		w[id] = d
	}
	return nil
}

type nativeWebApprover interface {
	answerWebApproval(context.Context, string, string, bool) error
}

func (b *claudeNativeBackend) answerWebApproval(ctx context.Context, id, key string, allow bool) error {
	body := map[string]any{"tool_use_id": id, "approval_key": key, "is_approved": allow}
	if allow {
		body["approval_option"] = "once"
	}
	reply, err := b.post(ctx, "tool_approval", body, false)
	if err != nil {
		return err
	}
	reply.Close()
	return nil
}

func (w webToolWait) expire(ctx context.Context, backend NativeBackend, observe NativeObserver) error {
	for id, d := range w {
		if time.Now().Before(d.until) {
			continue
		}
		if d.key == "" {
			return &NativeError{Status: 422, Code: "native_web_tool_unconfirmed", NoRetry: true,
				Message: "No matching upstream result for hosted tool " + protocolLabel(d.name) + ". The gateway did not invoke a client tool"}
		}
		if d.sent {
			return &NativeError{Status: 424, Code: "native_web_approval_unconfirmed", NoRetry: true,
				Message: "The hosted tool did not return a result after the approval response. Check the original conversation before continuing"}
		}
		approver, ok := backend.(nativeWebApprover)
		if !ok {
			return nativeProtocolError("web tool approval channel unavailable")
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		submit, cancel := context.WithTimeout(ctx, 4*time.Second)
		err := approver.answerWebApproval(submit, id, d.key, d.allowOnce)
		cancel()
		stage := "web_approval_declined"
		if d.allowOnce {
			stage = "web_approval_once"
			if d.name == "list_mcp_resources" {
				stage = "web_approval_list_once"
			}
		}
		var failure *NativeError
		if err != nil {
			stage = "web_approval_unconfirmed"
			// A response can race a tool result or an action in the mirror.
			// Await the real SSE receipt once, never resend an approval.
			if errors.As(err, &failure) && (failure.Status == http.StatusNotFound || failure.Status == http.StatusConflict) {
				stage = "web_approval_already_resolved"
			}
		}
		observe.record(NativeObservation{Stage: stage})
		d.sent = true
		d.until = time.Now().Add(webResultGrace)
		w[id] = d
		break
	}
	return nil
}

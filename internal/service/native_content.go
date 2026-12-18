package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

func nativeToolBlock(kind string) bool {
	return kind == "tool_use" || kind == "server_tool_use" || kind == "mcp_tool_use"
}

func nativeHasContainer(raw json.RawMessage) bool {
	value := strings.TrimSpace(string(raw))
	return value != "" && value != "null"
}

// Web thinking summaries are display metadata, not signed API thinking text.
// Keep them separate so a signature is never paired with rewritten content.
func summaryText(value any) string {
	for depth := 0; depth < 4; depth++ {
		switch v := value.(type) {
		case string:
			return v
		case map[string]any:
			if nested, ok := v["summary"]; ok {
				value = nested
			} else {
				value = v["text"]
			}
		default:
			return ""
		}
	}
	return ""
}

// ReasoningText exposes only text supplied by the upstream, including the
// short public summaries used by the web UI when thinking text is unavailable.
func (b NativeBlock) ReasoningText() string {
	if b.Thinking != "" {
		return b.Thinking
	}
	if len(b.Extra["summaries"]) == 0 {
		return ""
	}
	var summaries []any
	_ = json.Unmarshal(b.Extra["summaries"], &summaries)
	parts := make([]string, 0, len(summaries))
	for _, summary := range summaries {
		if text := summaryText(summary); text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
}

type nativeBlockDeltas struct {
	text, signature      strings.Builder
	input                json.RawMessage
	summaries, citations []any
	webCitations         *webCitationSpans
}

func (p *nativeBlockDeltas) appendText(initial, delta string) string {
	if p.text.Len() == 0 {
		p.text.WriteString(initial)
	}
	p.text.WriteString(delta)
	return p.text.String()
}

func (p *nativeBlockDeltas) finish(b *NativeBlock) {
	if b.Type == "tool_result" && len(p.input) > 0 {
		raw := bytes.TrimSpace(p.input)
		if len(raw) > 0 && raw[0] == '[' && json.Valid(raw) {
			if b.Extra == nil {
				b.Extra = make(map[string]json.RawMessage)
			}
			b.Extra["content"] = raw
		} else {
			b.Set("content", []map[string]string{{"type": "text", "text": string(p.input)}})
		}
	}
	if p.summaries != nil {
		b.Set("summaries", p.summaries)
	}
	if p.citations != nil {
		b.Set("citations", p.citations)
	}
	if p.text.Len() != 0 && (b.WebInternal || webSandboxName(b.InternalName) != "") {
		switch {
		case nativeToolBlock(b.Type):
			b.Set("web_progress_text", p.text.String())
		case ServerResultType(b.Type) || b.Type == "tool_result":
			b.Set("content", p.text.String())
		}
	}
}

// applyNativeDelta validates semantic deltas, and accepts additive web display
// metadata without sending those unknown delta types to public API clients.
// Unknown tool deltas fail closed: discarding one could corrupt executable input.
func applyNativeDelta(b *NativeBlock, delta map[string]any, partial *nativeBlockDeltas) (map[string]any, error) {
	kind, ok := delta["type"].(string)
	if !ok || kind == "" {
		return nil, nativeProtocolError("content delta is missing its type")
	}
	readString := func(field string, valid bool) (string, error) {
		value, ok := delta[field].(string)
		if !valid || !ok {
			return "", nativeProtocolError(fmt.Sprintf("invalid %s for %s block (expected string %s)", protocolLabel(kind), protocolLabel(b.Type), field))
		}
		return value, nil
	}
	switch kind {
	case "text_delta":
		if (b.WebInternal || webSandboxName(b.InternalName) != "") && (nativeToolBlock(b.Type) || ServerResultType(b.Type) || b.Type == "tool_result") {
			value, err := readString("text", true)
			if err != nil {
				return nil, err
			}
			if partial.text.Len() == 0 {
				field := "content"
				if nativeToolBlock(b.Type) {
					field = "web_progress_text"
				}
				text, _ := b.Field(field).(string)
				partial.text.WriteString(text)
			}
			partial.text.WriteString(value)
			return nil, nil
		}
		value, err := readString("text", b.Type == "text")
		if err != nil {
			return nil, err
		}
		b.Text = partial.appendText(b.Text, value)
	case "thinking_delta":
		value, err := readString("thinking", b.Type == "thinking")
		if err != nil {
			return nil, err
		}
		b.Thinking = partial.appendText(b.Thinking, value)
	case "signature_delta":
		value, err := readString("signature", b.Type == "thinking")
		if err != nil {
			return nil, err
		}
		if partial.signature.Len() == 0 {
			partial.signature.WriteString(b.Signature)
		}
		partial.signature.WriteString(value)
		b.Signature = partial.signature.String()
	case "thinking_summary_delta":
		if b.Type != "thinking" {
			return nil, nativeProtocolError("thinking summary outside a thinking block")
		}
		// Observed web shape: {summary: {summary: "..."}}. Some
		// versions supply a string instead. Unknown shapes remain metadata.
		if summary, exists := delta["summary"]; exists {
			if partial == nil {
				var summaries []any
				_ = json.Unmarshal(b.Extra["summaries"], &summaries)
				b.Set("summaries", append(summaries, summary))
			} else {
				if partial.summaries == nil {
					_ = json.Unmarshal(b.Extra["summaries"], &partial.summaries)
				}
				partial.summaries = append(partial.summaries, summary)
			}
		}
		return nil, nil
	case "input_json_delta":
		if b.Type == "tool_result" && (b.WebInternal || webSandboxName(b.InternalName) != "") {
			value, err := readString("partial_json", true)
			if err != nil {
				return nil, err
			}
			partial.input = append(partial.input, value...)
			return nil, nil
		}
		value, err := readString("partial_json", nativeToolBlock(b.Type))
		if err != nil {
			return nil, err
		}
		partial.input = append(partial.input, value...)
	case "tool_use_block_update_delta":
		if !nativeToolBlock(b.Type) {
			return nil, nativeProtocolError("tool display update outside a tool block")
		}
		// The web reducer reads message/display_content from this event, never
		// executable input. Additive fields must not terminate a client stream.
		// Retain a bounded diagnostic tail without merging ANY field into the
		// call: even an input/name/id inside a display update cannot execute.
		var updates []any
		_ = json.Unmarshal(b.Extra["web_tool_updates"], &updates)
		if len(updates) >= 16 {
			updates = updates[len(updates)-15:]
		}
		b.Set("web_tool_updates", append(updates, delta))
		return nil, nil
	case "citations_delta":
		citation, ok := delta["citation"].(map[string]any)
		if b.Type != "text" || !ok || citation == nil {
			return nil, nativeProtocolError("invalid citation delta")
		}
		if partial.citations == nil {
			_ = json.Unmarshal(b.Extra["citations"], &partial.citations)
		}
		partial.citations = append(partial.citations, citation)
	default:
		if b.WebInternal {
			// Sandbox progress is display data and is never executable client
			// input. Preserve it for diagnostics without forwarding a web delta.
			b.Set(kind, delta)
			return nil, nil
		}
		if (b.Type != "text" && b.Type != "thinking" && b.Type != "redacted_thinking") || delta["partial_json"] != nil {
			return nil, nativeProtocolError(fmt.Sprintf("unsupported content delta %s for %s block", protocolLabel(kind), protocolLabel(b.Type)))
		}
		return nil, nil
	}
	return delta, nil
}

func lateNativeDisplayDelta(blockType, kind string) bool {
	return kind == "tool_use_block_update_delta" && nativeToolBlock(blockType) ||
		kind == "thinking_summary_delta" && blockType == "thinking"
}

// Error/log labels must never include arbitrary upstream content or identifiers.
func protocolLabel(value string) string {
	if value == "" || len(value) > 80 {
		return "unknown"
	}
	for _, r := range value {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return "unknown"
		}
	}
	return value
}

func nativeStreamError(kind string) error {
	switch kind {
	case "rate_limit_error", "rate_limit_exceeded", "message_limit_error", "usage_limit", "usage_limit_error":
		return nativeError(429, "upstream_rate_limited", "Claude.ai returned a rate limit event")
	case "overloaded_error":
		return nativeError(529, "upstream_overloaded", "Claude.ai is temporarily overloaded; retry shortly")
	case "authentication_error":
		return nativeError(401, "upstream_session_expired", "Claude.ai session expired; refresh the account session")
	case "permission_error":
		return nativeError(403, "upstream_access_denied", "Claude.ai denied access to this model or conversation")
	case "invalid_request_error":
		return nativeError(400, "native_upstream_rejected", "Claude.ai rejected the completion parameters")
	default:
		return nativeError(502, "native_upstream_error", "Claude.ai returned an error event ("+protocolLabel(kind)+")")
	}
}

func nativeStopError(reason string) *NativeError {
	if reason == "usage_limit" {
		return &NativeError{Status: http.StatusTooManyRequests, Code: "upstream_rate_limited", limitStage: "usage_limit", Message: "Claude.ai stopped generation because the account reached its usage limit"}
	}
	return nil
}

func (e nativeWireEvent) stopReason() string {
	if e.StopReason == "usage_limit" {
		return e.StopReason
	}
	if reason, _ := e.Delta["stop_reason"].(string); reason != "" {
		return reason
	}
	return e.StopReason
}

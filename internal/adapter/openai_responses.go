package adapter

import (
	"encoding/json"

	"github.com/gin-gonic/gin"
)

// responsesRequest 是 Responses API 请求。
type responsesRequest struct {
	nativeOptions
	Model        string          `json:"model"`
	Instructions json.RawMessage `json:"instructions"`
	Input        json.RawMessage `json:"input"`
	Stream       bool            `json:"stream"`
}

func OpenAIResponses(c *gin.Context) {
	var req responsesRequest
	raw, err := bindRequest(c, &req)
	if err != nil {
		apiBindError(c, err)
		return
	}
	serveNative(c, raw, &req.nativeOptions, "responses", req.Model, req.Stream, false, &req)
}

func normalizeResponseInput(raw json.RawMessage) ([]Message, []string, []map[string]json.RawMessage) {
	var text string
	if len(raw) > 0 && raw[0] != '[' && json.Unmarshal(raw, &text) == nil {
		return []Message{{Role: "user", Content: text}}, nil, nil
	}
	var items []map[string]json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil, nil, nil
	}
	// A native conversation resumes at its most recent structured call.
	// Earlier instructions still apply, but decoding old message bodies
	// would copy text and images that will never reach this turn.
	historyStart := 0
	for i := len(items) - 1; i > 0; i-- {
		switch receiptString(items[i]["type"]) {
		case "function_call", "custom_tool_call":
			historyStart = i
		case "web_search_call", "code_interpreter_call", "mcp_call", "native_server_tool_call":
			if receiptString(items[i]["id"]) != "" {
				historyStart = i
			}
		}
		if historyStart != 0 {
			break
		}
	}
	var msgs []Message
	var images []string
	for i, item := range items {
		role := receiptString(item["role"])
		if i < historyStart && !nativeInstructionRole(role) {
			continue
		}
		itemType := receiptString(item["type"])

		switch itemType {
		case "web_search_call", "code_interpreter_call", "mcp_call", "native_server_tool_call":
			if id := receiptString(item["id"]); id != "" {
				msgs = append(msgs, Message{Role: "assistant", HasCall: true, LastCallID: id})
			}
			continue
		case "function_call", "custom_tool_call":
			msgs = append(msgs, Message{Role: "assistant", HasCall: true, LastCallID: receiptString(item["call_id"])})
			continue
		case "function_call_output", "custom_tool_call_output":
			msgs = append(msgs, Message{Role: "tool"})
			continue
		}
		if role == "" {
			role = "user"
		}
		content, imgs := flattenContent(item["content"])
		images = append(images, imgs...)
		if content != "" || len(imgs) > 0 {
			msgs = append(msgs, Message{Role: role, Content: content, images: imgs})
		}
	}
	return msgs, images, items
}

func responseEnvelope(id, model, status, text string, created int64, previous string) gin.H {
	var parent any
	if previous != "" {
		parent = previous
	}
	return gin.H{"previous_response_id": parent, "output": []any{},
		"id": id, "object": "response", "created_at": created, "status": status,
		"model": model, "error": nil, "incomplete_details": nil,
		"output_text":         text,
		"parallel_tool_calls": false,
		"tool_choice":         "auto", "tools": []any{},
		"text": gin.H{"format": gin.H{"type": "text"}},
	}
}

type responseStream struct {
	*sseWriter
	seq int
}

func (s *responseStream) emit(event string, payload gin.H) {
	payload["type"] = event
	payload["sequence_number"] = s.seq
	s.seq++
	s.event(event, payload)
}

// functionCallItem 构造 Responses API 的 function_call 输出项。
func functionCallItem(callID, name, arguments string) gin.H {
	return gin.H{
		"id":        "fc_" + shortID(),
		"type":      "function_call",
		"status":    "completed",
		"call_id":   callID,
		"name":      name,
		"arguments": arguments,
	}
}

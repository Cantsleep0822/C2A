package adapter

import (
	"claude2api/internal/service"
	"github.com/gin-gonic/gin"
)

// Claude.ai display-only thinking has no API signature. Do not fabricate one
// or turn its summary into answer text (which would pollute title generation).
func anthropicNativeBlock(b service.NativeBlock) (gin.H, bool) {
	if b.WebInternal {
		return nil, false
	}
	if b.Type == "thinking" {
		if b.Signature == "" {
			return nil, false
		}
		return gin.H{"type": "thinking", "thinking": b.Thinking, "signature": b.Signature}, true
	}
	if b.Type == "redacted_thinking" {
		data, _ := b.Field("data").(string)
		if data == "" {
			return nil, false
		}
		return gin.H{"type": "redacted_thinking", "data": data}, true
	}
	obj := nativeBlockObject(b)
	for _, key := range []string{"start_timestamp", "stop_timestamp", "flags", "cut_off", "truncated", "summaries", "web_tool_updates",
		"approval_key", "approval_key_legacy", "approval_options", "context", "display_content", "hidden_in_chat", "icon_name",
		"integration_icon_url", "integration_name", "is_mcp_app", "mcp_server_url", "message", "tool_identifier", "tool_origin"} {
		delete(obj, key)
	}
	if b.Type == "tool_use" || b.Type == "server_tool_use" || b.Type == "mcp_tool_use" {
		if obj["input"] == nil {
			obj["input"] = gin.H{}
		}
	}
	return obj, true
}

func anthropicNativeContent(blocks []service.NativeBlock) []gin.H {
	content := make([]gin.H, 0, len(blocks))
	for _, b := range blocks {
		if block, ok := anthropicNativeBlock(b); ok {
			content = append(content, block)
		}
	}
	return content
}

func (n *nativeOutput) messageEvent(e service.NativeEvent, b service.NativeBlock) {
	// The signature usually arrives last. Buffer just this block so web-only
	// thinking can be omitted without emitting an uncloseable/unsigned block.
	if b.Type == "thinking" {
		if e.Type == "stop" && b.Signature != "" {
			n.message.open(gin.H{"type": "thinking", "thinking": "", "signature": ""})
			if b.Thinking != "" {
				n.message.delta(gin.H{"type": "thinking_delta", "thinking": b.Thinking})
			}
			n.message.delta(gin.H{"type": "signature_delta", "signature": b.Signature})
			n.message.close()
		}
		return
	}
	switch e.Type {
	case "start":
		block, ok := anthropicNativeBlock(b)
		if !ok {
			return
		}
		if b.Type == "tool_use" || b.Type == "server_tool_use" || b.Type == "mcp_tool_use" {
			// SDKs accumulate tool input from deltas, including when the web
			// backend supplies the entire object in content_block_start.
			block["input"] = gin.H{}
		}
		n.message.open(block)
		n.messageIndexes[e.Index] = n.message.index
	case "delta":
		index, ok := n.messageIndexes[e.Index]
		if !ok {
			return
		}
		if e.Delta["type"] == "input_json_delta" && strValue(e.Delta["partial_json"]) != "" {
			n.argumentsSent[e.Index] = true
		}
		n.message.event("content_block_delta", gin.H{"type": "content_block_delta", "index": index, "delta": e.Delta})
	case "stop":
		index, ok := n.messageIndexes[e.Index]
		if !ok {
			return
		}
		if (b.Type == "tool_use" || b.Type == "server_tool_use" || b.Type == "mcp_tool_use") && !n.argumentsSent[e.Index] {
			input := string(b.Input)
			if input == "" {
				input = "{}"
			}
			n.message.event("content_block_delta", gin.H{"type": "content_block_delta", "index": index, "delta": gin.H{"type": "input_json_delta", "partial_json": input}})
		}
		n.message.event("content_block_stop", gin.H{"type": "content_block_stop", "index": index})
		delete(n.messageIndexes, e.Index)
	}
}

func (n *nativeOutput) reasoningEvent(e service.NativeEvent, b service.NativeBlock) {
	if e.Type != "stop" || b.Type != "thinking" {
		return
	}
	text := b.ReasoningText()
	if text == "" {
		return
	}
	if n.chat != nil {
		n.chat.send(gin.H{"reasoning_content": text}, nil)
		return
	}
	idx := len(n.items)
	item := gin.H{"id": "rs_" + shortID(), "type": "reasoning", "summary": []any{}}
	n.items[e.Index] = item
	n.toolIndexes[e.Index] = idx
	n.response.emit("response.output_item.added", gin.H{"output_index": idx, "item": item})
	p := gin.H{"output_index": idx, "item_id": item["id"], "summary_index": 0}
	p["part"] = gin.H{"type": "summary_text", "text": ""}
	n.response.emit("response.reasoning_summary_part.added", p)
	delete(p, "part")
	p["delta"] = text
	n.response.emit("response.reasoning_summary_text.delta", p)
	delete(p, "delta")
	p["text"] = text
	n.response.emit("response.reasoning_summary_text.done", p)
	delete(p, "text")
	part := gin.H{"type": "summary_text", "text": text}
	p["part"] = part
	n.response.emit("response.reasoning_summary_part.done", p)
	item["summary"] = []gin.H{part}
	n.response.emit("response.output_item.done", gin.H{"output_index": idx, "item": item})
}

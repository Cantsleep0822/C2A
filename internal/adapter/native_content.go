package adapter

import (
	"strings"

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
	if b.Type == "tool_result" {
		translateWebToolResult(obj, b)
	}
	for _, key := range []string{"start_timestamp", "stop_timestamp", "flags", "cut_off", "truncated", "summaries", "web_tool_updates",
		"awaiting_approval", "approval_decline_by_default", "approval_notices", "approval_rich_notices", "web_progress_text",
		"approval_key", "approval_key_legacy", "approval_options", "context", "display_content", "hidden_in_chat", "icon_name",
		"integration_icon_url", "integration_name", "is_mcp_app", "mcp_server_url", "message", "tool_identifier", "tool_origin"} {
		delete(obj, key)
	}
	if b.Type == "tool_use" || b.Type == "server_tool_use" || b.Type == "mcp_tool_use" {
		if obj["input"] == nil || string(b.Input) == "null" {
			obj["input"] = gin.H{}
		}
	}
	return obj, true
}

// The website returns knowledge blocks on the server call's original ID.
// Messages consumers such as DEEIX associate server results by the block type
// and tool_use_id. Keep available source metadata even if the website returned
// no API document or encrypted result.
func translateWebToolResult(obj gin.H, b service.NativeBlock) {
	name := b.InternalName
	if name != "web_search" && name != "web_fetch" {
		return
	}
	obj["type"] = name + "_tool_result"
	// These are web envelope fields. Public Messages results refer to the
	// server call by tool_use_id and encode errors in the content object.
	delete(obj, "name")
	delete(obj, "is_error")
	for _, key := range [...]string{"meta", "structured_content"} {
		if string(b.Extra[key]) == "null" {
			delete(obj, key)
		}
	}
	content := b.Field("content")
	if b.Field("is_error") == true {
		code, _ := b.Field("error_code").(string)
		if detail, ok := content.(map[string]any); ok {
			if nested, ok := detail["error_code"].(string); ok {
				code = nested
			}
		}
		if code == "" {
			code = "unavailable"
		}
		delete(obj, "error_code")
		obj["content"] = gin.H{"type": name + "_tool_result_error", "error_code": code, "native_content": content}
		return
	}
	items, ok := content.([]any)
	if !ok {
		return
	}
	if name == "web_fetch" {
		result := gin.H{"type": "web_fetch_result", "native_content": items}
		for _, item := range items {
			if source, ok := item.(map[string]any); ok && source["type"] == "knowledge" && strValue(source["url"]) != "" {
				result["url"] = source["url"]
				break
			}
		}
		obj["content"] = result
		return
	}
	for _, item := range items {
		if source, ok := item.(map[string]any); ok && source["type"] == "knowledge" && strValue(source["url"]) != "" {
			source["type"] = "web_search_result"
		}
	}
	obj["content"] = items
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
				if n.timing != nil {
					n.timing.mark(&n.timing.firstReasoning)
				}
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
		if b.Type == "text" {
			block["text"] = ""
		}
		n.message.open(block)
		n.messageIndexes[e.Index] = n.message.index
		if b.Type == "text" && b.Text != "" {
			n.message.delta(gin.H{"type": "text_delta", "text": b.Text})
		}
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
	if b.Type != "thinking" {
		return
	}
	switch e.Type {
	case "start":
		if b.Thinking == "" {
			n.reasoningUpdate(e.Index, b.ReasoningText())
		}
	case "thinking_progress":
		n.reasoningUpdate(e.Index, e.Progress)
	case "stop":
		if n.reasoning[e.Index] == nil {
			n.reasoningUpdate(e.Index, b.ReasoningText())
		}
		n.finishReasoning(e.Index)
	}
}

func (n *nativeOutput) reasoningUpdate(index int, text string) {
	if text == "" {
		return
	}
	if n.timing != nil {
		n.timing.mark(&n.timing.firstReasoning)
	}
	progress := n.reasoning[index]
	if progress == nil {
		progress = &strings.Builder{}
		if n.reasoning == nil {
			n.reasoning = make(map[int]*strings.Builder)
		}
		n.reasoning[index] = progress
		if n.response != nil {
			idx := len(n.items)
			item := gin.H{"id": "rs_" + shortID(), "type": "reasoning", "summary": []any{}}
			n.items[index], n.toolIndexes[index] = item, idx
			n.response.emit("response.output_item.added", gin.H{"output_index": idx, "item": item})
			n.response.emit("response.reasoning_summary_part.added", gin.H{
				"output_index": idx, "item_id": item["id"], "summary_index": 0,
				"part": gin.H{"type": "summary_text", "text": ""},
			})
		}
	} else {
		text = "\n\n" + text
	}
	if n.chat != nil {
		n.chat.send(gin.H{"reasoning_content": text}, nil)
		return
	}
	progress.WriteString(text)
	n.response.emit("response.reasoning_summary_text.delta", gin.H{
		"output_index": n.toolIndexes[index], "item_id": n.items[index]["id"], "summary_index": 0, "delta": text,
	})
}

func (n *nativeOutput) finishReasoning(index int) {
	progress := n.reasoning[index]
	delete(n.reasoning, index)
	if progress == nil || n.response == nil {
		return
	}
	text := progress.String()
	idx, item := n.toolIndexes[index], n.items[index]
	p := gin.H{"output_index": idx, "item_id": item["id"], "summary_index": 0}
	p["text"] = text
	n.response.emit("response.reasoning_summary_text.done", p)
	delete(p, "text")
	part := gin.H{"type": "summary_text", "text": text}
	p["part"] = part
	n.response.emit("response.reasoning_summary_part.done", p)
	item["summary"] = []gin.H{part}
	n.response.emit("response.output_item.done", gin.H{"output_index": idx, "item": item})
}

// Chat combines the visible summaries across consecutive thinking blocks.
// Responses output indexes are created only after the candidate is verified.
func (n *nativeOutput) handoffSummary(e service.NativeEvent) {
	index := e.Index
	if n.chat != nil {
		index = -1
	}
	if e.Type == "summary_end" {
		if n.response != nil {
			n.finishReasoning(index)
		}
		return
	}
	if e.Progress == "" || n.message != nil {
		return
	}
	before := n.sseWriter.frames
	n.reasoningUpdate(index, e.Progress)
	if n.timing != nil && n.sseWriter.frames > before {
		n.timing.mark(&n.timing.firstClient)
	}
}

package adapter

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"claude2api/internal/service"
	"github.com/gin-gonic/gin"
)

func freeText(b service.NativeBlock) string {
	var args struct {
		Input string `json:"input"`
	}
	_ = json.Unmarshal(b.Input, &args)
	return args.Input
}

func nativeBlockObject(b service.NativeBlock) gin.H {
	obj := gin.H(b.JSONFields())
	delete(obj, "web_tool_updates")
	return obj
}

// Web citations mark spans of the answer. API cited_text, when present,
// is a source excerpt and may not occur verbatim in the answer.
func responseTextPart(b service.NativeBlock) gin.H {
	annotations := []gin.H{}
	part := gin.H{"type": "output_text", "text": b.Text, "annotations": annotations}
	citations, _ := b.Field("citations").([]any)
	if citations == nil {
		return part
	}
	part["native_citations"] = citations
	if len(citations) == 0 {
		return part
	}
	length := utf8.RuneCountInString(b.Text)
	for _, value := range citations {
		citation, _ := value.(map[string]any)
		url, _ := citation["url"].(string)
		if url == "" {
			continue
		}
		from, hasStart := citation["start_index"].(float64)
		to, hasEnd := citation["end_index"].(float64)
		start, end := int(from), int(to)
		if !hasStart || !hasEnd || from != float64(start) || to != float64(end) || start < 0 || end <= start || end > length {
			quote, _ := citation["cited_text"].(string)
			index := strings.Index(b.Text, quote)
			if quote == "" || index < 0 {
				continue
			}
			start = utf8.RuneCountInString(b.Text[:index])
			end = start + utf8.RuneCountInString(quote)
		}
		annotations = append(annotations, gin.H{"type": "url_citation", "url": url, "title": citation["title"], "start_index": start, "end_index": end})
	}
	part["annotations"] = annotations
	return part
}

func responseServerItem(b service.NativeBlock, status string) gin.H {
	var input map[string]any
	_ = json.Unmarshal(b.Input, &input)
	item := gin.H{"id": b.ID, "status": status, "native_content": []any{nativeBlockObject(b)}}
	switch {
	case b.Type == "mcp_tool_use":
		item["type"] = "mcp_call"
		item["name"] = b.Name
		item["server_label"] = b.Field("server_name")
		item["arguments"] = string(b.Input)
		item["output"] = nil
		item["error"] = nil
	case b.Name == "web_search":
		item["type"] = "web_search_call"
		item["action"] = gin.H{"type": "search", "query": input["query"]}
	case b.Name == "web_fetch":
		item["type"] = "web_search_call"
		item["action"] = gin.H{"type": "open_page", "url": input["url"]}
	case strings.Contains(b.Name, "code_execution"):
		item["type"] = "code_interpreter_call"
		item["container_id"] = ""
		item["code"] = input["code"]
		if item["code"] == nil {
			item["code"] = input["command"]
		}
		item["outputs"] = []any{}
	default:
		// Keep unknown native tool events explicit, never turn a cloud call
		// into a client function that could execute it for a second time.
		item["type"] = "native_server_tool_call"
		item["name"] = b.Name
		item["arguments"] = string(b.Input)
	}
	return item
}

func attachServerResult(item gin.H, result service.NativeBlock) {
	blocks, _ := item["native_content"].([]any)
	item["native_content"] = append(blocks, nativeBlockObject(result))
	item["status"] = "completed"
	content := result.Field("content")
	if result.Field("is_error") == true {
		item["status"] = "failed"
	}
	if obj, ok := content.(map[string]any); ok {
		if code, ok := obj["error_code"]; ok {
			item["status"] = "failed"
			item["error"] = gin.H{"code": code, "message": "Upstream server tool returned an error"}
		}
	}
	switch item["type"] {
	case "mcp_call":
		data, _ := json.Marshal(content)
		item["output"] = string(data)
		if result.Field("is_error") == true {
			item["error"] = gin.H{"type": "mcp_tool_error", "message": "MCP tool returned isError"}
		}
	case "code_interpreter_call":
		if obj, ok := content.(map[string]any); ok {
			logs := strValue(obj["stdout"]) + strValue(obj["stderr"])
			if logs != "" {
				item["outputs"] = []gin.H{{"type": "logs", "logs": logs}}
			}
		}
	}
}

func responseNativeItems(out service.NativeTurn) []gin.H {
	items := []gin.H{}
	servers := map[string]gin.H{}
	for _, b := range out.Blocks {
		if b.WebInternal {
			continue
		}
		switch {
		case b.Type == "thinking":
			if text := b.ReasoningText(); text != "" {
				items = append(items, gin.H{"id": "rs_" + shortID(), "type": "reasoning", "summary": []gin.H{{"type": "summary_text", "text": text}}})
			}
		case b.Type == "tool_use":
			if b.Freeform {
				items = append(items, gin.H{"id": "ct_" + shortID(), "type": "custom_tool_call", "call_id": b.ID, "name": b.Name, "input": freeText(b)})
			} else {
				items = append(items, functionCallItem(b.ID, b.Name, string(b.Input)))
			}
		case b.Type == "server_tool_use" || b.Type == "mcp_tool_use":
			item := responseServerItem(b, "in_progress")
			setNativeContainer(item, out.Metadata)
			items = append(items, item)
			servers[b.ID] = item
		case service.ServerResultType(b.Type) || b.Type == "tool_result":
			id, _ := b.Field("tool_use_id").(string)
			if item := servers[id]; item != nil {
				attachServerResult(item, b)
			} else {
				items = append(items, gin.H{"id": "native_" + shortID(), "type": "native_server_tool_result", "native_content": nativeBlockObject(b)})
			}
		case b.Type == "text":
			part := responseTextPart(b)
			items = append(items, gin.H{"id": "msg_" + shortID(), "type": "message", "status": "completed", "role": "assistant", "content": []gin.H{part}})
		}
	}
	return items
}

func chatServerHistoryID(messages []openAIMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		msg := messages[i]
		if msg.Role != "assistant" || len(msg.NativeContent) == 0 {
			continue
		}
		var blocks []struct{ Type, ID string }
		if json.Unmarshal(msg.NativeContent, &blocks) != nil {
			continue
		}
		for j := len(blocks) - 1; j >= 0; j-- {
			block := blocks[j]
			if block.ID != "" && (block.Type == "server_tool_use" || block.Type == "mcp_tool_use") {
				return block.ID
			}
		}
	}
	return ""
}

// Server-executed calls are streamed as activity/results, never as client
// tool_calls. Native blocks remain available even when no OpenAI equivalent
// exists, so citations, errors and file references are not lost.
func (n *nativeOutput) serverEvent(e service.NativeEvent) bool {
	b := n.blocks[e.Index]
	call := b.Type == "server_tool_use" || b.Type == "mcp_tool_use"
	result := service.ServerResultType(b.Type) || b.Type == "tool_result"
	if !call && !result {
		return false
	}
	if n.chat != nil {
		if e.Type == "stop" {
			n.chat.send(gin.H{"native_content": []any{nativeBlockObject(e.Block)}}, nil)
		}
		return true
	}
	if result {
		if e.Type != "stop" {
			return true
		}
		id, _ := e.Block.Field("tool_use_id").(string)
		key, ok := n.serverItems[id]
		if !ok {
			idx := len(n.items)
			item := gin.H{"id": "native_" + shortID(), "type": "native_server_tool_result", "native_content": nativeBlockObject(e.Block)}
			n.items[e.Index] = item
			n.toolIndexes[e.Index] = idx
			n.response.emit("response.output_item.added", gin.H{"output_index": idx, "item": item})
			n.response.emit("response.output_item.done", gin.H{"output_index": idx, "item": item})
			return true
		}
		item := n.items[key]
		attachServerResult(item, e.Block)
		idx := n.toolIndexes[key]
		if item["status"] == "completed" {
			switch item["type"] {
			case "web_search_call":
				n.response.emit("response.web_search_call.completed", gin.H{"output_index": idx, "item_id": item["id"]})
			case "code_interpreter_call":
				n.response.emit("response.code_interpreter_call.completed", gin.H{"output_index": idx, "item_id": item["id"]})
			case "mcp_call":
				n.response.emit("response.mcp_call.completed", gin.H{"output_index": idx, "item_id": item["id"]})
			}
		}
		n.response.emit("response.output_item.done", gin.H{"output_index": idx, "item": item})
		return true
	}
	switch e.Type {
	case "start":
		idx := len(n.items)
		item := responseServerItem(b, "in_progress")
		setNativeContainer(item, n.metadata)
		n.items[e.Index] = item
		n.toolIndexes[e.Index] = idx
		n.serverItems[b.ID] = e.Index
		n.response.emit("response.output_item.added", gin.H{"output_index": idx, "item": item})
		switch item["type"] {
		case "web_search_call":
			n.response.emit("response.web_search_call.in_progress", gin.H{"output_index": idx, "item_id": item["id"]})
		case "code_interpreter_call":
			n.response.emit("response.code_interpreter_call.in_progress", gin.H{"output_index": idx, "item_id": item["id"]})
		case "mcp_call":
			n.response.emit("response.mcp_call.in_progress", gin.H{"output_index": idx, "item_id": item["id"]})
		}
	case "delta":
		if b.Type == "mcp_tool_use" && e.Delta["type"] == "input_json_delta" {
			n.response.emit("response.mcp_call_arguments.delta", gin.H{"output_index": n.toolIndexes[e.Index], "item_id": b.ID, "delta": e.Delta["partial_json"]})
			if strValue(e.Delta["partial_json"]) != "" {
				n.argumentsSent[e.Index] = true
			}
		}
	case "stop":
		item := responseServerItem(e.Block, "in_progress")
		setNativeContainer(item, n.metadata)
		n.items[e.Index] = item
		if b.Type == "mcp_tool_use" {
			if !n.argumentsSent[e.Index] && len(e.Block.Input) != 0 {
				n.response.emit("response.mcp_call_arguments.delta", gin.H{"output_index": n.toolIndexes[e.Index], "item_id": b.ID, "delta": string(e.Block.Input)})
			}
			n.response.emit("response.mcp_call_arguments.done", gin.H{"output_index": n.toolIndexes[e.Index], "item_id": b.ID, "arguments": string(e.Block.Input)})
		}
	}
	return true
}

func setNativeContainer(item gin.H, metadata map[string]json.RawMessage) {
	if item["type"] != "code_interpreter_call" {
		return
	}
	var container struct{ ID string }
	_ = json.Unmarshal(metadata["container"], &container)
	item["container_id"] = container.ID
	if container.ID == "" {
		item["native_container_unavailable"] = true
	}
}

package adapter

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
)

type anthropicRequest struct {
	nativeOptions
	Model    string             `json:"model"`
	System   json.RawMessage    `json:"system"`
	Messages []anthropicMessage `json:"messages"`
	Stream   bool               `json:"stream"`
}

// anthropicMessage 是 Anthropic 原生消息（content 可为字符串或 block 数组）。
type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	ClearAt json.RawMessage `json:"clear_at,omitempty"`
}

func AnthropicMessages(c *gin.Context) {
	var req anthropicRequest
	raw, err := bindRequest(c, &req)
	if err != nil {
		apiBindError(c, err)
		return
	}
	if len(req.Messages) == 0 {
		apiError(c, http.StatusBadRequest, "messages 不能为空")
		return
	}
	serveNative(c, raw, &req.nativeOptions, "messages", req.Model, req.Stream, false, &req)
}

// normalizeAnthropicMessages 归一化 Anthropic 消息，识别 tool_use / tool_result。
// 含 tool_result 的 user 消息会被拆成 tool 角色。
func normalizeAnthropicMessages(msgs []anthropicMessage, claudeCode bool) ([]Message, []string, error) {
	out := make([]Message, 0, min(len(msgs), 8))
	var images []string
	foundCall := false
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if nativeInstructionRole(m.Role) {
			var err error
			out, err = appendAnthropicInstructions(out, m, i, claudeCode)
			if err != nil {
				return nil, nil, err
			}
			continue
		}
		// Older receipts can contain large images and documents. Keep only
		// instructions before the call that identifies the retained conversation.
		if foundCall {
			continue
		}
		before := len(out)
		var group []string
		out, group = appendAnthropicMessage(out, m)
		if len(out) > before && out[before].HasCall {
			foundCall = true
		}
		slices.Reverse(out[before:])
		slices.Reverse(group)
		images = append(images, group...)
	}
	slices.Reverse(out)
	slices.Reverse(images)
	return out, images, nil
}

// Validate each instruction once, including history. Keep sibling blocks
// distinct until the adapter identifies CLI metadata and joins the rest.
// normalizeAnthropicMessages visits the input and builds out in reverse.
func appendAnthropicInstructions(out []Message, m anthropicMessage, index int, claudeCode bool) ([]Message, error) {
	if len(m.ClearAt) > 0 && string(m.ClearAt) != "null" {
		return out, fmt.Errorf("messages[%d].clear_at is not available in the Claude.ai web transport", index)
	}
	if len(m.Content) == 0 {
		return out, nil
	}
	if m.Content[0] == '"' {
		return append(out, Message{Role: m.Role, Content: receiptString(m.Content)}), nil
	}
	var blocks []struct {
		Type string  `json:"type"`
		Text *string `json:"text"`
	}
	if json.Unmarshal(m.Content, &blocks) != nil {
		return out, fmt.Errorf("messages[%d] system content must be a string or text blocks", index)
	}
	for _, block := range blocks {
		if block.Type != "text" || block.Text == nil {
			return out, fmt.Errorf("messages[%d] only supports text in system messages in the Claude.ai web transport", index)
		}
	}
	if len(blocks) > 1 && (!claudeCode || m.Role != "system") {
		parts := make([]string, len(blocks))
		for i, block := range blocks {
			parts[i] = *block.Text
		}
		return append(out, Message{Role: m.Role, Content: strings.Join(parts, "\n\n")}), nil
	}
	for i := len(blocks) - 1; i >= 0; i-- {
		if text := *blocks[i].Text; text != "" {
			out = append(out, Message{Role: m.Role, Content: text})
		}
	}
	return out, nil
}

// These fields suffice to identify a native call and its receipt. Other
// block types can use the same field names with different JSON shapes.
type anthropicBlockFields struct {
	Type, Text, Thinking, Source, ID any
}

func appendAnthropicMessage(out []Message, m anthropicMessage) ([]Message, []string) {
	var s string
	if len(m.Content) > 0 && m.Content[0] != '[' && json.Unmarshal(m.Content, &s) == nil {
		return append(out, Message{Role: m.Role, Content: s}), nil
	}
	var textParts []string
	var imgs []string
	var lastCallID string
	var hasCall bool
	var toolResults []Message
	// Receipt content and arguments are decoded separately, without float conversion.
	var blocks []anthropicBlockFields
	if json.Unmarshal(m.Content, &blocks) != nil {
		return out, nil
	}
	for i := range blocks {
		b := &blocks[i]
		switch b.Type {
		case "text":
			if t, ok := b.Text.(string); ok {
				textParts = append(textParts, t)
			}
		case "thinking":
			if t, ok := b.Thinking.(string); ok && t != "" && m.Role != "assistant" {
				textParts = append(textParts, t)
			}
		case "image":
			if src, ok := b.Source.(map[string]any); ok {
				media, _ := src["media_type"].(string)
				source, _ := src["data"].(string)
				if src["type"] == "url" {
					source, _ = src["url"].(string)
				}
				if source = normalizeImageSource(source, media); source != "" {
					imgs = append(imgs, source)
				}
			}
		case "tool_use", "server_tool_use", "mcp_tool_use":
			lastCallID, hasCall = strValue(b.ID), true
		case "tool_result":
			toolResults = append(toolResults, Message{Role: "tool"})
		}
	}

	text := strings.Join(textParts, "\n\n")
	if m.Role == "assistant" {
		out = append(out, Message{Role: "assistant", Content: text, LastCallID: lastCallID, HasCall: hasCall, images: imgs})
	} else if m.Role == "user" {
		// user：先追加文本（若有），再追加 tool 结果。
		if text != "" || len(imgs) != 0 {
			out = append(out, Message{Role: "user", Content: text, images: imgs})
		}
		out = append(out, toolResults...)
	} else if text != "" {
		out = append(out, Message{Role: m.Role, Content: text})
	}
	return out, imgs
}

type messageStream struct {
	*sseWriter
	index int
}

func (s *messageStream) open(block gin.H) {
	s.index++
	s.event("content_block_start", gin.H{"type": "content_block_start", "index": s.index, "content_block": block})
}

func (s *messageStream) delta(delta gin.H) {
	s.event("content_block_delta", gin.H{"type": "content_block_delta", "index": s.index, "delta": delta})
}

func (s *messageStream) close() {
	if s.index >= 0 {
		s.event("content_block_stop", gin.H{"type": "content_block_stop", "index": s.index})
	}
}

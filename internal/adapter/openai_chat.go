package adapter

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/service"

	"github.com/gin-gonic/gin"
)

func availableModels(ctx context.Context) ([]gin.H, error) {
	now := time.Now().Unix()
	data := make([]gin.H, 0)
	seen := map[string]bool{}
	accounts, err := repository.LoadAccountsContext(ctx)
	if err != nil {
		return nil, &service.NativeError{Status: 503, Code: "native_database_unavailable", Message: "Cannot read account model records; check Turso connectivity", RetryAfter: 5}
	}
	for _, account := range accounts {
		if !service.AccountUsable(&account) {
			continue
		}
		for _, model := range service.AccountModels(&account) {
			id := service.CanonicalModel(model.ID)
			if !seen[id] {
				seen[id] = true
				data = append(data, gin.H{"id": id, "object": "model", "type": "model", "created": now, "created_at": time.Unix(now, 0).UTC().Format(time.RFC3339), "owned_by": "anthropic", "name": model.Name, "display_name": model.Name, "context_window": model.ContextWindow})
			}
		}
	}
	return data, nil
}

func ListModels(c *gin.Context) {
	data, err := availableModels(c.Request.Context())
	if err != nil {
		nativeAPIError(c, err)
		return
	}
	var first, last any
	if len(data) > 0 {
		first, last = data[0]["id"], data[len(data)-1]["id"]
	}
	c.JSON(http.StatusOK, gin.H{"object": "list", "data": data, "has_more": false, "first_id": first, "last_id": last})
}

func GetModel(c *gin.Context) {
	models, err := availableModels(c.Request.Context())
	if err != nil {
		nativeAPIError(c, err)
		return
	}
	for _, model := range models {
		if model["id"] == service.CanonicalModel(c.Param("model")) {
			c.JSON(http.StatusOK, model)
			return
		}
	}
	c.JSON(http.StatusNotFound, gin.H{"type": "error", "error": gin.H{"type": "not_found_error", "message": "Model is not available in this account pool"}})
}

type openAIChatRequest struct {
	nativeOptions
	Model         string          `json:"model"`
	Messages      []openAIMessage `json:"messages"`
	Stream        bool            `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

type openAIMessage struct {
	Role          string           `json:"role"`
	Content       json.RawMessage  `json:"content"`
	ToolCalls     []openAIToolCall `json:"tool_calls"`
	ToolCallID    string           `json:"tool_call_id"`
	IsError       json.RawMessage  `json:"is_error,omitempty"`
	NativeContent json.RawMessage  `json:"native_content"`
}

type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name string `json:"name"`
	} `json:"function"`
	Custom struct {
		Name string `json:"name"`
	} `json:"custom"`
}

// normalizeOpenAIChatMessages 归一化消息并抽出图片。
func normalizeOpenAIChatMessages(msgs []openAIMessage) ([]Message, []string) {
	var images []string
	historyStart := 0
	for i := len(msgs) - 1; i > 0; i-- {
		if msgs[i].Role == "assistant" && len(msgs[i].ToolCalls) > 0 {
			historyStart = i
			break
		}
	}
	out := make([]Message, 0, len(msgs)-historyStart)
	for i, m := range msgs {
		if i < historyStart && !nativeInstructionRole(m.Role) {
			continue
		}
		var text string
		var imgs []string
		// The native result parser preserves structured receipt content.
		if m.Role != "tool" {
			text, imgs = flattenContent(m.Content)
		}
		images = append(images, imgs...)
		am := Message{Role: m.Role, Content: text, images: imgs}
		if n := len(m.ToolCalls); n != 0 {
			am.HasCall, am.LastCallID = true, m.ToolCalls[n-1].ID
		}
		out = append(out, am)
	}
	return out, images
}

// flattenContent 压平多模态 content。
func flattenContent(raw json.RawMessage) (string, []string) {
	if len(raw) == 0 {
		return "", nil
	}
	var s string
	if raw[0] != '[' && json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		return "", nil
	}
	var texts []string
	var images []string
	for _, item := range arr {
		switch item["type"] {
		case "input_text", "output_text", "text":
			if t, ok := item["text"].(string); ok {
				texts = append(texts, t)
			}
		case "input_image", "image_url":
			var source string
			switch image := item["image_url"].(type) {
			case string:
				source = image
			case map[string]any:
				source, _ = image["url"].(string)
			}
			if source = normalizeImageSource(source, ""); source != "" {
				images = append(images, source)
			}
		}
	}
	return strings.Join(texts, "\n\n"), images
}

func OpenAIChat(c *gin.Context) {
	var req openAIChatRequest
	raw, err := bindRequest(c, &req)
	if err != nil {
		apiBindError(c, err)
		return
	}
	if len(req.Messages) == 0 {
		apiError(c, http.StatusBadRequest, "messages 不能为空")
		return
	}
	serveNative(c, raw, &req.nativeOptions, "chat/completions", req.Model, req.Stream, req.StreamOptions.IncludeUsage, &req)
}

type chatStream struct {
	*sseWriter
	id      string
	model   string
	created int64
}

// A Chat stream emits one choice per delta. Avoid rebuilding and sorting
// nested maps on every frame, including keepalives and tool arguments.
type chatChoice struct {
	Delta  gin.H `json:"delta"`
	Finish any   `json:"finish_reason"`
	Index  int   `json:"index"`
}

type chatChunk struct {
	Choices [1]chatChoice `json:"choices"`
	Created int64         `json:"created"`
	ID      string        `json:"id"`
	Model   string        `json:"model"`
	Object  string        `json:"object"`
}

func (s *chatStream) send(delta gin.H, finish any) {
	s.data(chatChunk{
		ID: s.id, Object: "chat.completion.chunk", Created: s.created, Model: s.model,
		Choices: [1]chatChoice{{Delta: delta, Finish: finish}},
	})
	if s.err == nil {
		s.textBytes += int64(len(strValue(delta["content"])))
		s.reasonBytes += int64(len(strValue(delta["reasoning_content"])))
	}
}

func (s *chatStream) finish(reason string, usage repository.TextUsage, includeUsage bool) {
	s.finishDelta(gin.H{}, reason, usage, includeUsage)
}

func (s *chatStream) finishDelta(delta gin.H, reason string, usage repository.TextUsage, includeUsage bool) {
	s.send(delta, reason)
	if includeUsage {
		s.data(gin.H{
			"id": s.id, "object": "chat.completion.chunk", "created": s.created, "model": s.model,
			"choices": []any{}, "usage": gin.H{
				"prompt_tokens":     usage.InputTokens,
				"completion_tokens": usage.OutputTokens + usage.ThinkingTokens,
				"total_tokens":      usage.InputTokens + usage.OutputTokens + usage.ThinkingTokens,
			},
		})
	}
	s.done()
}

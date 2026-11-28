package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"claude2api/internal/config"
	fhttp "github.com/bogdanfinn/fhttp"
)

type claudeNativeBackend struct {
	baseURL         string
	client          *ClaudeAI
	conversation    string
	deleteChat      bool
	toolsConfigured bool
}

func (b *claudeNativeBackend) Open(ctx context.Context, parent string, r NativeRequest) (io.ReadCloser, error) {
	tools, settings, err := webNativeTools(r.Tools)
	if err != nil {
		return nil, err
	}
	if !b.toolsConfigured && len(settings) > 0 {
		body, e := b.send(ctx, "", map[string]any{"settings": settings}, false, fhttp.MethodPut)
		if e != nil {
			return nil, e
		}
		body.Close()
		b.toolsConfigured = true
	}
	b.client.requestContext = ctx
	files, err := b.client.UploadFile(r.Images)
	b.client.requestContext = nil
	if err != nil {
		return nil, err
	}
	if parent == "" {
		parent = "00000000-0000-4000-8000-000000000000"
	}
	payload := map[string]any{
		"prompt": r.Text, "model": strings.TrimSuffix(r.Model, "-thinking"),
		"tools": tools, "parent_message_uuid": parent,
		"rendering_mode": "messages", "timezone": "UTC",
		"attachments": []any{}, "files": files, "sync_sources": []any{},
	}
	if files == nil {
		payload["files"] = []any{}
	}
	if r.Tools == nil {
		payload["tools"] = []any{}
	}
	// As in Clove, the web transport cannot provide a true system role.
	// Keep user instructions separate from the structured tool definitions.
	if r.System != "" && parent == "00000000-0000-4000-8000-000000000000" {
		payload["attachments"] = b.client.BigContextAttachment(r.System)
	}
	return b.post(ctx, "completion", payload, true)
}

func (b *claudeNativeBackend) Submit(ctx context.Context, result NativeResult) error {
	result.Type = "tool_result"
	if text, ok := result.Content.(string); ok {
		result.Content = []map[string]any{{"type": "text", "text": text}}
	}
	body, err := b.post(ctx, "tool_result", result, false)
	if err == nil {
		body.Close()
	}
	return err
}

func (b *claudeNativeBackend) post(ctx context.Context, action string, payload any, stream bool) (io.ReadCloser, error) {
	return b.send(ctx, action, payload, stream, fhttp.MethodPost)
}

func (b *claudeNativeBackend) send(ctx context.Context, action string, payload any, stream bool, method string) (io.ReadCloser, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	base := b.baseURL
	if base == "" {
		base = claudeAIBaseURL
	}
	target := fmt.Sprintf("%s/api/organizations/%s/chat_conversations/%s", base, b.client.orgUUID, b.conversation)
	if action != "" {
		target += "/" + action
	}
	req, err := b.client.request(method, target, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req = req.WithContext(ctx)
	req.Header.Set("content-type", "application/json")
	req.Header.Set("referer", claudeAIBaseURL+"/chat/"+b.conversation)
	if stream {
		req.Header.Set("accept", "text/event-stream")
	}
	resp, err := b.client.client.Do(req)
	if err != nil {
		return nil, nativeError(502, "upstream_connection_error", "Claude.ai connection failed")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		// Do not return cookies, upstream identifiers or arbitrary error bodies.
		code := "native_upstream_rejected"
		if resp.StatusCode == 429 {
			code = "upstream_rate_limited"
		}
		return nil, nativeError(resp.StatusCode, code, fmt.Sprintf("Claude.ai rejected native %s (HTTP %d); no prompt fallback was used", action, resp.StatusCode))
	}
	return resp.Body, nil
}

func (b *claudeNativeBackend) Close() {
	if b.deleteChat {
		b.client.DeleteConversation(b.conversation)
	}
	b.client.client.CloseIdleConnections()
}

func newNativeBackend(ctx context.Context, accountID, model string) (NativeBackend, error) {
	account := AccountByEmail(accountID)
	if account == nil {
		return nil, nativeError(409, "account_unavailable", "Selected account is no longer available")
	}
	client := NewClaudeAI(SessionKey(account), config.Get().Proxy, account.Email, account.OrgUUID)
	setupCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	client.requestContext = setupCtx
	initialized := false
	defer func() {
		client.requestContext = nil
		cancel()
		if !initialized {
			client.client.CloseIdleConnections()
		}
	}()
	if err := client.WarmUp(); err != nil {
		return nil, nativeError(502, "upstream_connection_error", "Claude.ai session initialization failed")
	}
	if client.orgUUID == "" {
		if _, err := client.GetUserInfo(); err != nil {
			return nil, nativeError(502, "upstream_connection_error", "Claude.ai organization lookup failed")
		}
	}
	conv, err := client.CreateConversation(strings.TrimSuffix(model, "-thinking"), strings.HasSuffix(model, "-thinking"))
	if err != nil {
		return nil, nativeError(502, "upstream_connection_error", "Claude.ai conversation creation failed")
	}
	initialized = true
	return &claudeNativeBackend{client: client, conversation: conv, deleteChat: config.Get().ChatDelete}, nil
}

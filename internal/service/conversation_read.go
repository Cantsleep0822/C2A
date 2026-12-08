package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/internal/utils"
	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/google/uuid"
)

// ReadConversation only issues GET. Opening diagnostics must never attach to,
// restart, cancel or submit results to a live native completion.
func ReadConversation(ctx context.Context, account *repository.Account, conversation string) (map[string]any, error) {
	if account == nil || !AccountUsable(account) || account.OrgUUID == "" {
		return nil, nativeError(409, "account_unavailable", "The log's account is unavailable; refresh that account before reading its history")
	}
	if _, err := uuid.Parse(conversation); err != nil {
		return nil, nativeError(400, "invalid_conversation", "Invalid conversation identifier")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client := NewClaudeAI(SessionKey(account), config.Get().Proxy, account.Email, account.OrgUUID)
	defer client.client.CloseIdleConnections()
	return client.readConversation(ctx, claudeAIBaseURL, conversation)
}

func (client *ClaudeAI) readConversation(ctx context.Context, base, conversation string) (map[string]any, error) {
	var value map[string]any
	if err := client.fetchConversation(ctx, base, conversation, &value); err != nil {
		return nil, err
	}
	if value["chat_messages"] == nil {
		return nil, nativeError(502, "conversation_format_error", "Upstream did not return a conversation with chat_messages; check account authentication and web protocol")
	}
	return utils.RedactMedia(value).(map[string]any), nil
}

func (client *ClaudeAI) fetchConversation(ctx context.Context, base, conversation string, dst any) error {
	if base == "" {
		base = claudeAIBaseURL
	}
	target := base + "/api/organizations/" + url.PathEscape(client.orgUUID) + "/chat_conversations/" + url.PathEscape(conversation) + "?tree=True&rendering_mode=messages&render_all_tools=true"
	req, err := client.requestWithContext(ctx, fhttp.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := doUpstream(client.client, req.WithContext(ctx))
	if err != nil {
		return nativeError(502, "upstream_connection_error", "Cannot read the upstream conversation")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nativeError(http.StatusNotFound, "conversation_not_found", "Claude.ai 找不到这条会话。可从调用日志查看已有记录，或打开该账号的镜像新对话。")
	}
	if resp.StatusCode != 200 {
		return upstreamRejection(resp.StatusCode, "conversation read")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (16<<20)+1))
	if err != nil || len(data) > 16<<20 {
		return nativeError(502, "conversation_read_failed", "Conversation response was interrupted or exceeded 16 MiB")
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return nativeError(502, "conversation_format_error", "Upstream did not return a conversation with chat_messages; check account authentication and web protocol")
	}
	return nil
}

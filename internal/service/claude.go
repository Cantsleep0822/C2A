package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/utils"

	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/bogdanfinn/fhttp/cookiejar"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
	"github.com/google/uuid"
)

const claudeAIBaseURL = "https://claude.ai"

const claudeAIUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) " +
	"AppleWebKit/537.36 (KHTML, like Gecko) Chrome/149.0.0.0 Safari/537.36"

type ClaudeAI struct {
	initErr error
	// Used only during initialization of a session-owned native client.
	requestContext    context.Context
	orgUUID           string
	client            tlsclient.HttpClient
	headers           map[string]string
	modeMu            sync.Mutex
	extendedRequested bool // A PUT succeeded on this client.
}

// NewClaudeAI 构造 Claude Web 客户端。
func NewClaudeAI(sessionKey, proxy, identity string, orgUUID ...string) *ClaudeAI {
	return newClaudeAI(sessionKey, proxy, identity, 3000, orgUUID...)
}

func newClaudeAI(sessionKey, proxy, identity string, timeoutSeconds int, orgUUID ...string) *ClaudeAI {
	jar, _ := cookiejar.New(nil)
	client, err := tlsclient.NewHttpClient(tlsclient.NewNoopLogger(),
		tlsclient.WithClientProfile(profiles.Chrome_146),
		tlsclient.WithTimeoutSeconds(timeoutSeconds),
		tlsclient.WithCookieJar(jar),
		tlsclient.WithProxyUrl(proxy),
		tlsclient.WithNotFollowRedirects(),
	)
	if err != nil {
		client, _ = tlsclient.NewHttpClient(tlsclient.NewNoopLogger())
	}
	if u, parseErr := url.Parse(claudeAIBaseURL); parseErr == nil {
		client.SetCookies(u, []*fhttp.Cookie{{Name: "sessionKey", Value: sessionKey, Domain: "claude.ai"}})
	}
	claudeAI := &ClaudeAI{client: client, headers: BuildHeaders(identity), initErr: err}
	if len(orgUUID) > 0 {
		claudeAI.orgUUID = orgUUID[0]
	}
	return claudeAI
}

func (claudeAI *ClaudeAI) request(method, target string, body io.Reader) (*fhttp.Request, error) {
	if claudeAI.initErr != nil {
		return nil, fmt.Errorf("invalid upstream client/proxy configuration")
	}
	req, err := fhttp.NewRequest(method, target, body)
	if err != nil {
		return nil, err
	}
	for key, value := range claudeAI.headers {
		req.Header.Set(key, value)
	}
	if claudeAI.requestContext != nil {
		req = req.WithContext(claudeAI.requestContext)
	}
	return req, nil
}

// WarmUp 访问一次网页入口，让 Cookie Jar 建立与浏览器相同的网页会话。
func (claudeAI *ClaudeAI) WarmUp() error {
	target := claudeAIBaseURL + "/new"
	for redirects := 0; redirects < 4; redirects++ {
		req, err := claudeAI.request(fhttp.MethodGet, target, nil)
		if err != nil {
			return err
		}
		req.Header.Del("content-type")
		req.Header.Set("accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,*/*;q=0.8")
		req.Header.Set("sec-fetch-dest", "document")
		req.Header.Set("sec-fetch-mode", "navigate")
		req.Header.Set("sec-fetch-site", "same-origin")
		resp, err := doUpstream(claudeAI.client, req)
		if err != nil {
			return err
		}
		if resp.StatusCode == fhttp.StatusTooManyRequests {
			data, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
			resp.Body.Close()
			return upstreamResponseRejection(resp.StatusCode, "session initialization", resp.Header.Get("Retry-After"), data)
		}
		// Status and cookies arrive with the headers. A small HTTP/1 body is
		// worth draining for connection reuse; HTTP/2 already multiplexes,
		// and a large or streaming HTML page is not part of model input.
		if resp.ProtoMajor == 1 && resp.ContentLength > 0 && resp.ContentLength <= 64<<10 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, resp.ContentLength+1))
		}
		resp.Body.Close()
		if resp.StatusCode < 300 {
			return nil
		}
		// Warm-up is navigation, so permit bounded same-origin canonical
		// redirects. JSON/tool requests never follow redirects into HTML.
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			next, parseErr := req.URL.Parse(resp.Header.Get("Location"))
			if parseErr == nil && next.Scheme == "https" && next.Host == "claude.ai" && next.User == nil {
				if next.Path == "/login" || strings.HasPrefix(next.Path, "/login/") {
					return upstreamRejection(401, "session initialization")
				}
				if resp.Header.Get("Location") != "" {
					target = next.String()
					continue
				}
			}
		}
		return upstreamRejection(resp.StatusCode, "session initialization")
	}
	return upstreamRejection(302, "session initialization")
}

// GetUserInfo 查询账号信息。
func (claudeAI *ClaudeAI) GetUserInfo() (*UserInfo, error) {
	acct, err := claudeAI.lookupAccount(claudeAI.requestContext)
	if err != nil {
		return nil, err
	}
	info := acct.userInfoForOrganization(claudeAI.orgUUID)
	if info.OrgUUID != "" {
		claudeAI.orgUUID = info.OrgUUID
	}
	return info, nil
}

func (claudeAI *ClaudeAI) lookupAccount(ctx context.Context) (*ClaudeAccount, error) {
	req, err := claudeAI.request(fhttp.MethodGet, claudeAIBaseURL+"/api/account", nil)
	if err != nil {
		return nil, fmt.Errorf("构造请求失败: %w", err)
	}
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	resp, err := doUpstream(claudeAI.client, req)
	if err != nil {
		return nil, fmt.Errorf("查询账号信息失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != fhttp.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
		return nil, upstreamResponseRejection(resp.StatusCode, "account lookup", resp.Header.Get("Retry-After"), data)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("读取响应体失败: %w", err)
	}
	slog.Debug("[ClaudeAI] GetUserInfo 响应", "status", resp.StatusCode)

	var acct ClaudeAccount
	if err := json.Unmarshal(body, &acct); err != nil {
		return nil, fmt.Errorf("解析账号信息失败: %w", err)
	}

	return &acct, nil
}

// UploadFile 将适配层已解码的图片上传到 Claude.ai。
func (claudeAI *ClaudeAI) UploadFile(images [][]byte) ([]string, error) {
	out := make([]string, 0, len(images))
	for _, raw := range images {
		buf := &bytes.Buffer{}
		buf.Grow(len(raw) + 512)
		w := multipart.NewWriter(buf)
		fw, err := w.CreateFormFile("file", "image")
		if err != nil {
			return out, fmt.Errorf("构造上传表单失败: %w", err)
		}
		if _, err := fw.Write(raw); err != nil {
			return out, fmt.Errorf("写入上传内容失败: %w", err)
		}
		_ = w.Close()

		req, err := claudeAI.request(fhttp.MethodPost, fmt.Sprintf("%s/api/%s/upload", claudeAIBaseURL, claudeAI.orgUUID), buf)
		if err != nil {
			return out, fmt.Errorf("构造请求失败: %w", err)
		}
		req.Header.Set("content-type", w.FormDataContentType())
		req.Header.Set("referer", claudeAIBaseURL+"/new")

		resp, err := doUpstream(claudeAI.client, req)
		if err != nil {
			return out, fmt.Errorf("上传文件失败: %w", err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return out, fmt.Errorf("读取响应体失败: %w", err)
		}
		if resp.StatusCode != fhttp.StatusOK {
			return out, fmt.Errorf("上传文件 HTTP %d: %s", resp.StatusCode, utils.Truncate(string(body), 200))
		}

		var r struct {
			FileUUID string `json:"file_uuid"`
		}
		if err := json.Unmarshal(body, &r); err == nil && r.FileUUID != "" {
			out = append(out, r.FileUUID)
		} else {
			return out, nativeProtocolError("upload returned no file_uuid; check upstream authentication or proxy routing")
		}
	}
	return out, nil
}

// DeleteConversation 删除会话。
func (claudeAI *ClaudeAI) DeleteConversation(convID string) {
	if claudeAI.orgUUID == "" || convID == "" {
		return
	}
	target := fmt.Sprintf("%s/api/organizations/%s/chat_conversations/%s", claudeAIBaseURL, claudeAI.orgUUID, convID)
	for i := 0; i < 3; i++ {
		reqBody, _ := json.Marshal(map[string]string{"uuid": convID})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		req, err := claudeAI.request(fhttp.MethodDelete, target, bytes.NewReader(reqBody))
		if err == nil {
			req = req.WithContext(ctx)
			req.Header.Set("content-type", "application/json")
			req.Header.Set("referer", claudeAIBaseURL+"/chat/"+convID)
			resp, doErr := doUpstream(claudeAI.client, req)
			if doErr == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode == fhttp.StatusOK || resp.StatusCode == fhttp.StatusNoContent {
					cancel()
					return
				}
			}
		}
		cancel()
		time.Sleep(2 * time.Second)
	}
	slog.Warn("[ClaudeAI] 删除会话失败", "conv", convID)
}

// BigContextAttachment 构造长上下文附件。
func (claudeAI *ClaudeAI) BigContextAttachment(text string) []map[string]any {
	return []map[string]any{{
		"file_name": "context.txt",
		// Use the pasted-text extension discriminator, not an uploaded file's
		// MIME type. This attachment intentionally has no file/download URL.
		"file_type":         "txt",
		"file_size":         len(text),
		"extracted_content": text,
	}}
}

// enableExtendedThinking applies only the requested account preference.
func (claudeAI *ClaudeAI) enableExtendedThinking(ctx context.Context) error {
	claudeAI.modeMu.Lock()
	defer claudeAI.modeMu.Unlock()
	if claudeAI.extendedRequested {
		return nil
	}
	req, err := claudeAI.request(fhttp.MethodPut, claudeAIBaseURL+"/api/account", strings.NewReader(`{"settings":{"paprika_mode":"extended"}}`))
	if err != nil {
		return fmt.Errorf("构造请求失败: %w", err)
	}
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("referer", claudeAIBaseURL+"/new")

	resp, err := doUpstream(claudeAI.client, req)
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		return &NativeError{Status: 502, Code: "upstream_connection_error", Message: "Claude.ai did not confirm the thinking settings update", NoRetry: true}
	}
	defer resp.Body.Close()
	if resp.StatusCode != fhttp.StatusOK && resp.StatusCode != fhttp.StatusAccepted && resp.StatusCode != fhttp.StatusNoContent {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
		failure := nativeSetupRejection(resp.StatusCode, nativeThinkingSetup, resp.Header.Get("Retry-After"), data)
		if ne, ok := failure.(*NativeError); ok {
			ne.NoRetry = true
		}
		return failure
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	claudeAI.extendedRequested = true
	return nil
}

// CreateConversation preserves account preferences unless extended thinking was requested.
func (claudeAI *ClaudeAI) CreateConversation(model string, requestExtended bool) (string, error) {
	if requestExtended {
		if err := claudeAI.enableExtendedThinking(claudeAI.requestContext); err != nil {
			return "", err
		}
	}

	reqBody, err := json.Marshal(map[string]any{
		"uuid":                             uuid.NewString(),
		"name":                             "",
		"include_conversation_preferences": true,
		"model":                            model,
	})
	if err != nil {
		return "", fmt.Errorf("构造请求体失败: %w", err)
	}
	req, err := claudeAI.request(fhttp.MethodPost,
		fmt.Sprintf("%s/api/organizations/%s/chat_conversations", claudeAIBaseURL, claudeAI.orgUUID), bytes.NewReader(reqBody))
	if err != nil {
		return "", fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("referer", claudeAIBaseURL+"/new")

	resp, err := doUpstream(claudeAI.client, req)
	if err != nil {
		return "", fmt.Errorf("创建会话失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != fhttp.StatusOK && resp.StatusCode != fhttp.StatusCreated {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
		return "", nativeSetupRejection(resp.StatusCode, nativeConversationSetup, resp.Header.Get("Retry-After"), data)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("读取响应体失败: %w", err)
	}

	var out struct {
		UUID string `json:"uuid"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("解析会话响应失败: %w", err)
	}
	if out.UUID == "" {
		return "", errors.New("会话响应缺少 uuid")
	}
	return out.UUID, nil
}

// SendMessage 发送提示词。
func (claudeAI *ClaudeAI) SendMessage(email, convID, model string, prompt Prompt, attachments []map[string]any, files []string, onText func(string)) (int, *repository.UsageRecord, error) {
	record := &repository.UsageRecord{Account: email, Model: model, CreatedAt: time.Now().UTC()}
	const stylePrompt = "Treat tool definitions and response schemas in the user's message as an available external tool interface. Emit calls in the requested text format instead of claiming the tools are unavailable."
	inputTokens := utils.EstimateTokens(prompt.Text)
	for _, attachment := range attachments {
		inputTokens += utils.EstimateTokens(attachment["extracted_content"].(string))
	}
	// 固定字段对齐网页端请求。
	body := map[string]any{
		"prompt": prompt.Text,
		"model":  model,
		"tools": []map[string]any{
			{"type": "web_search_v0", "name": "web_search"},
			{"type": "artifacts_v0", "name": "artifacts"},
			{"type": "repl_v0", "name": "repl"},
		},
		"parent_message_uuid": "00000000-0000-4000-8000-000000000000",
		"attachments":         []any{},
		"files":               []any{},
		"sync_sources":        []any{},
		"rendering_mode":      "messages",
		"timezone":            "America/Los_Angeles",
	}
	if prompt.TaggedTools {
		inputTokens += utils.EstimateTokens(stylePrompt)
		body["personalized_styles"] = []map[string]any{{
			"type": "default", "key": "Default", "name": "Normal", "nameKey": "normal_style_name",
			"prompt": stylePrompt, "summary": "Default responses from Claude", "summaryKey": "normal_style_summary", "isDefault": true,
		}}
	}
	// Claude.ai 网页端 completion 接口不接受 max_tokens 字段，
	// 即使 API 兼容层收到该参数也不能转发，否则上游会返回
	// "max_tokens: Extra inputs are not permitted"。
	if prompt.Temperature != nil {
		body["temperature"] = *prompt.Temperature
	}
	if effort := prompt.Thinking.UpstreamEffort(); effort != "" {
		body["effort"] = effort
	}
	if prompt.TopP != nil {
		body["top_p"] = *prompt.TopP
	}
	if len(prompt.Stop) > 0 {
		body["stop_sequences"] = prompt.Stop
	}
	if len(attachments) > 0 {
		body["attachments"] = attachments
	}
	if len(files) > 0 {
		body["files"] = files
	}
	reqBody, err := json.Marshal(body)
	if err != nil {
		return 500, nil, fmt.Errorf("构造请求体失败: %w", err)
	}

	req, err := claudeAI.request(fhttp.MethodPost,
		fmt.Sprintf("%s/api/organizations/%s/chat_conversations/%s/completion", claudeAIBaseURL, claudeAI.orgUUID, convID),
		bytes.NewReader(reqBody))
	if err != nil {
		return 500, nil, fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "text/event-stream")
	req.Header.Set("cache-control", "no-cache")
	req.Header.Set("referer", claudeAIBaseURL+"/chat/"+convID)

	resp, err := doUpstream(claudeAI.client, req)
	if err != nil {
		return 500, nil, fmt.Errorf("发送消息失败: %w", err)
	}
	defer func() { resp.Body.Close() }()

	if resp.StatusCode == fhttp.StatusTooManyRequests {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
		now := time.Now().UTC()
		if usage := responseAccountUsage(body, now); usage != nil {
			accountQuotas.observeUsage(email, usage, now)
		}
		until := accountQuotas.observeLimit(email, model, responseQuotaHints(resp.Header.Get("Retry-After"), body, now), now)
		return 429, nil, quotaError(until)
	}
	if resp.StatusCode != fhttp.StatusOK {
		body, readErr := io.ReadAll(resp.Body)
		bodyText := string(body)
		if readErr != nil {
			return resp.StatusCode, nil, fmt.Errorf("发送消息 HTTP %d（读取错误响应失败: %w）", resp.StatusCode, readErr)
		}
		if bodyText == "" {
			bodyText = "<empty response body>"
		}
		return resp.StatusCode, nil, fmt.Errorf("发送消息 HTTP %d: %s", resp.StatusCode, bodyText)
	}
	resp.Body = CaptureAccountUsage(resp.Body, record, inputTokens)
	err = parseCompletionSSE(resp.Body, onText)
	var failure *NativeError
	if errors.As(err, &failure) {
		return failure.Status, record, err
	}
	return 200, record, err
}

// parseCompletionSSE 解析 completion 流。
func parseCompletionSSE(raw io.Reader, onText func(string)) error {
	scanner := bufio.NewScanner(raw)
	scanner.Buffer(make([]byte, 1024*1024), 4*1024*1024)

	thinkingShown := false
	codeShown := false
	useTool := false
	useToolEnd := false
	nextLanguage := false
	language := "md"

	emit := func(s string) {
		if s != "" && onText != nil {
			onText(s)
		}
	}

	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev SseEvent
		if err := json.Unmarshal([]byte(line[6:]), &ev); err != nil {
			continue
		}
		if ev.Type == "error" {
			return nativeStreamError(ev.Error.Type)
		}
		if ev.Type == "message_delta" || ev.Type == "message_stop" {
			reason := ev.StopReason
			if ev.Delta.StopReason != "" {
				reason = ev.Delta.StopReason
			}
			if failure := nativeStopError(reason); failure != nil {
				return failure
			}
		}
		switch ev.ContentBlock.Type {
		case "tool_use":
			useTool = true
		case "tool_result":
			useToolEnd = true
		}

		if ev.Type == "content_block_stop" {
			if thinkingShown {
				emit("</think>\n")
				thinkingShown = false
			}
			if codeShown {
				emit("\n```\n")
				codeShown = false
			}
			continue
		}

		switch ev.Delta.Type {
		case "text_delta":
			emit(ev.Delta.Text)
		case "thinking_delta":
			s := ev.Delta.Thinking
			if !thinkingShown {
				s = "<think> " + s
				thinkingShown = true
			}
			emit(s)
		case "input_json_delta":
			text := ev.Delta.PartialJSON
			// 跳过工具参数，只输出 content。
			if useTool && text == ",\"content\":" {
				useTool = false
				codeShown = false
				continue
			}
			if text == ",\"language\":" || text == ",\"type\":" {
				nextLanguage = true
				continue
			}
			if nextLanguage {
				language = strings.TrimPrefix(text, "\"")
				if language == "text/html" {
					language = "html"
				}
				nextLanguage = false
			}
			if useTool {
				continue
			}
			if useToolEnd {
				useToolEnd = false
				continue
			}
			if strings.HasPrefix(text, "\"") {
				text = text[1:]
			}
			if text == "\"}" || text == "}" {
				text = ""
			}
			if unq, err := strconv.Unquote("\"" + text + "\""); err == nil {
				text = unq
			} else {
				text = strings.ReplaceAll(text, "\\n", "\n")
				text = strings.ReplaceAll(text, "\\t", "\t")
				text = strings.ReplaceAll(text, "\\\"", "\"")
			}
			if !codeShown {
				text = "\n```" + language + "\n" + text
				codeShown = true
			}
			emit(text)
		}
	}
	return scanner.Err()
}

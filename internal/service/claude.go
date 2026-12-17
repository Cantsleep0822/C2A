package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/url"
	"strings"
	"sync"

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
			return upstreamHTTPRejection(resp.StatusCode, "session initialization", data, resp.Header)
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
		return nil, upstreamHTTPRejection(resp.StatusCode, "account lookup", data, resp.Header)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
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
		if resp.StatusCode == fhttp.StatusTooManyRequests {
			data, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
			resp.Body.Close()
			return out, upstreamHTTPRejection(resp.StatusCode, "image upload", data, resp.Header)
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil {
			return out, fmt.Errorf("读取响应体失败: %w", err)
		}
		if resp.StatusCode != fhttp.StatusOK {
			return out, fmt.Errorf("上传文件 HTTP %d", resp.StatusCode)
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
		failure := nativeSetupRejection(resp.StatusCode, nativeThinkingSetup, resp.Header, data)
		if ne, ok := failure.(*NativeError); ok {
			ne.NoRetry = true
		}
		return failure
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	claudeAI.extendedRequested = true
	return nil
}

type webConversation struct {
	UUID     string          `json:"uuid"`
	Settings json.RawMessage `json:"settings"`
	Wiggle   json.RawMessage `json:"is_wiggle_enabled"`
}

// The optional settings belong to this new conversation only. Never change
// the account's code execution or file creation preference.
func (claudeAI *ClaudeAI) createConversation(model string, requestExtended bool, settings map[string]any) (webConversation, error) {
	if requestExtended {
		if err := claudeAI.enableExtendedThinking(claudeAI.requestContext); err != nil {
			return webConversation{}, err
		}
	}
	payload := map[string]any{
		"uuid":                             uuid.NewString(),
		"name":                             "",
		"include_conversation_preferences": true,
		"model":                            model,
	}
	if len(settings) != 0 {
		payload["settings"] = settings
		created, err := claudeAI.postConversation(payload)
		if !workspaceSettingsRejected(err) {
			return created, err
		}
		// Only an explicit validation rejection can retry without inline
		// settings. Keep the same UUID and use a scoped PUT before generation.
		delete(payload, "settings")
	}
	return claudeAI.postConversation(payload)
}

func (claudeAI *ClaudeAI) postConversation(payload map[string]any) (webConversation, error) {
	reqBody, err := json.Marshal(payload)
	if err != nil {
		return webConversation{}, fmt.Errorf("构造请求体失败: %w", err)
	}
	req, err := claudeAI.request(fhttp.MethodPost,
		fmt.Sprintf("%s/api/organizations/%s/chat_conversations", claudeAIBaseURL, claudeAI.orgUUID), bytes.NewReader(reqBody))
	if err != nil {
		return webConversation{}, fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("referer", claudeAIBaseURL+"/new")

	resp, err := doUpstream(claudeAI.client, req)
	if err != nil {
		return webConversation{}, fmt.Errorf("创建会话失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != fhttp.StatusOK && resp.StatusCode != fhttp.StatusCreated {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
		return webConversation{}, nativeSetupRejection(resp.StatusCode, nativeConversationSetup, resp.Header, data)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return webConversation{}, fmt.Errorf("读取响应体失败: %w", err)
	}

	var out webConversation
	if err := json.Unmarshal(body, &out); err != nil {
		return webConversation{}, fmt.Errorf("解析会话响应失败: %w", err)
	}
	if out.UUID == "" {
		return webConversation{}, errors.New("会话响应缺少 uuid")
	}
	return out, nil
}

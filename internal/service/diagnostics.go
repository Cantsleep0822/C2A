package service

import (
	"context"
	"encoding/json"
	"io"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	fhttp "github.com/bogdanfinn/fhttp"
)

type ConnectionProbe struct {
	Status     string `json:"status"`
	HTTPStatus int    `json:"http_status,omitempty"`
	DurationMs int64  `json:"duration_ms"`
	Message    string `json:"message"`
}

// A read-only account request checks the same cookie/TLS/egress path as native
// completions. Never return a cookie, account identifier, proxy URL or body.
func ProbeClaude(ctx context.Context) (probe ConnectionProbe) {
	started := time.Now()
	defer func() { probe.DurationMs = time.Since(started).Milliseconds() }()
	var account *repository.Account
	for _, candidate := range repository.LoadAccounts() {
		if AccountUsable(&candidate) {
			account = &candidate
			break
		}
	}
	if account == nil {
		return ConnectionProbe{Status: "unavailable", Message: "没有可用账号，请先导入或刷新账号"}
	}
	client := NewClaudeAI(SessionKey(account), config.Get().Proxy, account.Email, account.OrgUUID)
	defer client.client.CloseIdleConnections()
	req, err := client.request(fhttp.MethodGet, claudeAIBaseURL+"/api/account", nil)
	if err != nil {
		return ConnectionProbe{Status: "error", Message: "无法创建上游诊断请求"}
	}
	resp, err := doUpstream(client.client, req.WithContext(ctx))
	if err != nil {
		return ConnectionProbe{Status: "error", Message: "连接上游失败或超时；检查出口代理、DNS、TLS 和 Render 出口网络"}
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	probe.HTTPStatus = resp.StatusCode
	if resp.StatusCode == 200 {
		var accountInfo ClaudeAccount
		if readErr != nil || json.Unmarshal(body, &accountInfo) != nil || accountInfo.EmailAddress == "" {
			probe.Status = "error"
			probe.Message = "上游未返回有效账号信息；可能返回了登录页或验证页"
			return
		}
		probe.Status = "ok"
		probe.Message = "账号接口连接正常（尚未验证模型生成）"
		return
	}
	probe.Status = "error"
	switch resp.StatusCode {
	case 401:
		probe.Message = "账号会话失效，请更新 sessionKey"
	case 403:
		probe.Message = "上游拒绝访问；可能是账号权限或出口网络限制"
	case 429:
		probe.Message = "上游限流，请检查账号额度"
	default:
		probe.Message = "上游返回异常状态，请结合调用日志排查"
	}
	if resp.Header.Get("Cf-Mitigated") == "challenge" {
		probe.Message = "出口连接遇到 Cloudflare 验证；服务已连到上游，但上游未放行"
	}
	return
}

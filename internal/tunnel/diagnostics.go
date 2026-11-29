package tunnel

import (
	"context"
	"net"
	"net/http"
	"time"
)

var readinessClient = &http.Client{
	Timeout: 2 * time.Second,
	// Local health probes must never use HTTP_PROXY/HTTPS_PROXY or redirects.
	Transport:     &http.Transport{DialContext: (&net.Dialer{Timeout: time.Second}).DialContext},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type ProbeResult struct {
	Enabled    bool   `json:"enabled"`
	Status     string `json:"status"`
	HTTPStatus int    `json:"http_status,omitempty"`
	DurationMs int64  `json:"duration_ms"`
	Message    string `json:"message"`
}

func Probe(ctx context.Context) (result ProbeResult) {
	if !Configured() {
		return ProbeResult{Status: "disabled", Message: "未启用 Cloudflare Tunnel；当前使用原部署入口"}
	}
	started := time.Now()
	defer func() { result.DurationMs = time.Since(started).Milliseconds() }()
	result.Enabled, result.Status = true, "error"
	result.Message = "隧道尚未连接；检查 Render 日志、隧道令牌及出口网络"
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+MetricsAddress+"/ready", nil)
	resp, err := readinessClient.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	result.HTTPStatus = resp.StatusCode
	if resp.StatusCode == http.StatusOK {
		result.Status = "ok"
		result.Message = "隧道已连接 Cloudflare；仍需从绑定域名验证 DNS、回源配置及 WAF 规则"
	}
	return
}

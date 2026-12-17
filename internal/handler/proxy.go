package handler

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"claude2api/internal/config"
	"claude2api/internal/middleware"
	"claude2api/internal/repository"
	"claude2api/internal/service"
	"claude2api/internal/utils"

	"github.com/andybalholm/brotli"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	upstreamHost = "claude.ai"
	assetsHost   = "assets-proxy.anthropic.com"
	ucHost       = "www.claudeusercontent.com"
	authPrefix   = "/__auth/"
	authAcctPath = "__acct/"
)

// 转发到上游的请求头白名单。
var forwardReqHeaders = map[string]bool{
	"accept": true, "accept-language": true, "content-type": true, "user-agent": true,
	"anthropic-client-platform": true, "anthropic-client-version": true,
	"anthropic-client-sha": true, "anthropic-anonymous-id": true, "anthropic-device-id": true,
	"x-service-name": true, "x-organization-uuid": true,
	// Frame uses this routing header to select its backend. Omitting it sends
	// /api/frame/* to the legacy API, which answers not_found_error.
	"x-frame-cp": true, "x-frame-surface": true, "x-frame-platform": true,
	"x-frame-thumb-host": true, "x-frame-client-version": true, "x-frame-session-id": true,
	"x-expected-account": true, "cache-control": true, "pragma": true,
	"x-device-attestation": true, "x-trusted-device-signature-format": true,
	"x-trusted-device-signature": true, "x-trusted-device-timestamp": true,
	"connect-protocol-version": true, "connect-timeout-ms": true,
	"connect-accept-encoding": true, "connect-content-encoding": true,
	"x-csrf-token": true, "anthropic-client-feature-flags": true,
	"anthropic-client-build": true, "anthropic-client-capabilities": true,
	"anthropic-client-request-reason": true, "anthropic-client-feature": true,
	"anthropic-consent-preferences": true, "anthropic-beta": true, "anthropic-version": true,
	"anthropic-chat-conversation-uuid": true, "anthropic-chat-snapshot-uuid": true,
	"anthropic-artifact-entity-type": true, "anthropic-artifact-id": true, "anthropic-file-path": true,
	"x-activity-session-id": true, "x-app-locale": true,
	"x-requested-with": true, "sec-fetch-dest": true, "sec-fetch-mode": true, "sec-fetch-site": true,
	"rsc": true, "next-router-state-tree": true, "next-router-prefetch": true,
	"next-url": true, "next-action": true, "x-nextjs-data": true,
	"last-event-id": true, "connection": true, "upgrade": true,
	"range": true, "if-range": true,
	"sec-websocket-key": true, "sec-websocket-version": true,
	"sec-websocket-protocol": true, "sec-websocket-extensions": true,
}

// 上游响应头黑名单。
var stripRespHeaders = map[string]bool{
	"content-encoding": true, "content-length": true, "transfer-encoding": true,
	"connection": true, "content-security-policy": true,
	"content-security-policy-report-only": true, "x-frame-options": true,
	"strict-transport-security": true, "report-to": true, "nel": true, "alt-svc": true,
}

// 需要改写 body 的内容类型。
var rewriteCT = []string{"text/html", "application/javascript", "text/javascript",
	"application/json", "text/css", "text/x-component"}

// proxyCtx 供 Director 和 ModifyResponse 共享。
type proxyCtx struct {
	record         *repository.Account
	email          string
	browserCookies string
	onMain         bool
	publicAsset    bool
	mainOrig       string
	ucOrig         string
	usage          *repository.UsageRecord
	inputTokens    int
	requestID      string
	model          string
}

type ctxKey struct{}

var newProxy = buildReverseProxy()

// buildReverseProxy 构造共享反代。
func buildReverseProxy() *httputil.ReverseProxy {
	rp := &httputil.ReverseProxy{
		Transport:      mirrorAssetTransport{service.NewProxyRoundTripper()},
		FlushInterval:  -1,
		Director:       proxyDirector,
		ModifyResponse: proxyModifyResponse,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if pc, ok := r.Context().Value(ctxKey{}).(*proxyCtx); ok && pc.usage != nil {
				pc.usage.DurationMs = time.Since(pc.usage.CreatedAt).Milliseconds()
				if saveErr := repository.InsertUsage(*pc.usage); saveErr != nil {
					slog.Error("[用量统计] 保存失败请求用量失败", "err", saveErr)
				}
			}
			if errors.Is(r.Context().Err(), context.Canceled) {
				if trace := middleware.MirrorAuditFrom(r); trace != nil {
					trace.ClientCanceled = true
				}
				w.WriteHeader(499)
				return
			}
			if errors.Is(err, http.ErrAbortHandler) {
				return
			}
			if errors.Is(err, context.DeadlineExceeded) {
				w.Header().Set("X-Mirror-Error", "upstream_timeout")
				http.Error(w, "Claude.ai did not return response headers in time", http.StatusGatewayTimeout)
				return
			}
			slog.Error("[反代] 上游连接失败", "method", r.Method, "host", r.URL.Host, "path", r.URL.Path)
			w.Header().Set("X-Mirror-Error", "upstream_connection_error")
			http.Error(w, "Claude.ai upstream connection failed; check Render outbound connectivity and CLAUDE_PROXY", http.StatusBadGateway)
		},
	}
	return rp
}

// proxyDirector 改写上游请求。
func proxyDirector(req *http.Request) {
	pc, _ := req.Context().Value(ctxKey{}).(*proxyCtx)
	if pc == nil {
		return
	}
	path := req.URL.Path

	orig := req.Header.Clone()

	var targetHost, scheme string
	switch {
	case !pc.onMain:
		targetHost, scheme = ucHost, "https"
	case strings.HasPrefix(path, "/claude-ai/") || strings.HasPrefix(path, "/api/assets/"):
		targetHost, scheme = assetsHost, "https"
	default:
		targetHost, scheme = upstreamHost, "https"
	}

	req.URL.Scheme = scheme
	req.URL.Host = targetHost
	req.Host = targetHost

	req.Header = http.Header{}
	for k, v := range service.BuildHeaders(pc.email) {
		req.Header.Set(k, v)
	}
	for k, vs := range orig {
		if forwardReqHeaders[strings.ToLower(k)] {
			for _, v := range vs {
				req.Header.Set(k, v)
			}
		}
	}
	originURL := scheme + "://" + upstreamHost
	if !pc.onMain {
		originURL = scheme + "://" + ucHost
	}
	req.Header.Set("origin", originURL)
	req.Header.Set("referer", originURL+"/")
	if !pc.publicAsset {
		req.Header.Set("cookie", mergeProxyCookies(pc.browserCookies, cookieHeader(pc.record)))
		if pc.record != nil && pc.record.OrgUUID != "" && orig.Get("X-Organization-UUID") != "" {
			req.Header.Set("X-Organization-UUID", pc.record.OrgUUID)
		}
	} else {
		for _, key := range []string{"X-Expected-Account", "X-Organization-UUID", "X-Device-Attestation", "X-Trusted-Device-Signature-Format", "X-Trusted-Device-Signature", "X-Trusted-Device-Timestamp"} {
			req.Header.Del(key)
		}
	}
	// Avoid forwarding a compressed body after stripping Content-Encoding.
	req.Header.Set("accept-encoding", "identity")
}

// maxRewriteBody 是 body 改写上限。
const maxRewriteBody = 10 << 20

type readCloserPair struct {
	io.Reader
	io.Closer
}

// proxyModifyResponse 改写上游响应。
func proxyModifyResponse(resp *http.Response) error {
	pc, _ := resp.Request.Context().Value(ctxKey{}).(*proxyCtx)
	if pc == nil {
		return nil
	}
	// ReverseProxy must see the Upgrade headers and the duplex response body.
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return nil
	}
	trace := middleware.MirrorAuditFrom(resp.Request)
	if trace != nil {
		trace.UpstreamHost, trace.UpstreamStatus = resp.Request.URL.Host, resp.StatusCode
	}
	// Only locally assigned, bounded labels enter the audit log. Never copy
	// arbitrary upstream error HTML, cookies or tokens into diagnostics.
	resp.Header.Del("X-Mirror-Error")
	if resp.StatusCode >= 400 {
		resp.Header.Set("X-Mirror-Error", fmt.Sprintf("upstream_http_%d", resp.StatusCode))
		resp.Header.Set("Cache-Control", "no-store")
	}
	preserveBody := strings.Contains(strings.ToLower(resp.Header.Get("Content-Disposition")), "attachment") || resp.StatusCode == http.StatusPartialContent
	if !preserveBody {
		if err := decodeProxyBody(resp); err != nil {
			return err
		}
	}
	ct := resp.Header.Get("content-type")
	if pc.onMain && strings.Contains(ct, "text/html") {
		// Account HTML and its versioned module graph must be fetched together.
		resp.Header.Set("Cache-Control", "no-store")
	}
	isStream := strings.Contains(ct, "text/event-stream")
	if pc.onMain && isLoginRedirect(resp.Header.Get("Location")) && !strings.Contains(resp.Request.Header.Get("Accept"), "text/html") {
		resp.Body.Close()
		data := `{"type":"error","error":{"type":"authentication_error","message":"Claude.ai session expired; refresh the account session"}}`
		resp.StatusCode, resp.Status = http.StatusUnauthorized, "401 Unauthorized"
		resp.Header.Del("Location")
		resp.Header.Del("Content-Disposition")
		resp.Header.Del("Content-Encoding")
		resp.Header.Set("Content-Type", "application/json")
		resp.Header.Set("Cache-Control", "no-store")
		resp.Header.Set("X-Mirror-Error", "upstream_session_expired")
		resp.Body = io.NopCloser(strings.NewReader(data))
		resp.ContentLength = int64(len(data))
		ct = "application/json"
		isStream, preserveBody = false, false
	}

	keys := make([]string, 0, len(resp.Header))
	for k := range resp.Header {
		keys = append(keys, k)
	}
	for _, k := range keys {
		lk := strings.ToLower(k)
		if stripRespHeaders[lk] {
			if preserveBody && (lk == "content-encoding" || lk == "content-length") {
				continue
			}
			resp.Header.Del(k)
			continue
		}
		if lk == "location" {
			v := resp.Header.Get(k)
			// /login 重定向短窗口内二次确认后才标失效。
			if pc.onMain && isLoginRedirect(v) {
				if confirmLoginExpired(pc.email) {
					repository.UpdateAccount(pc.email, func(a *repository.Account) {
						a.Status, a.StatusReason = "expired", "login_redirect_confirmed"
					})
					slog.Warn("[号池] 账号会话失效（二次确认），已踢回选择页", "email", pc.email)
				} else {
					slog.Info("[号池] 账号疑似会话失效（首次 /login 重定向），暂不标记", "email", pc.email)
				}
				resp.Header.Set(k, "/")
				resp.Header.Add("Set-Cookie", "pool_acct=; Path=/; Max-Age=0")
				continue
			}
			v = strings.ReplaceAll(v, "https://"+ucHost+"?", pc.ucOrig+"/?")
			v = strings.ReplaceAll(v, "https://"+ucHost, pc.ucOrig)
			v = strings.ReplaceAll(v, "https://"+upstreamHost, pc.mainOrig)
			resp.Header.Set(k, v)
		} else if lk == "set-cookie" {
			vals := resp.Header.Values(k)
			resp.Header.Del(k)
			for _, v := range vals {
				name, _, _ := strings.Cut(v, "=")
				if pc.publicAsset || name == middleware.AuthCookieName || name == "pool_acct" || name == "mirror" || name == "pool_cid" {
					continue
				}
				v = domainStripRe.ReplaceAllString(v, "")
				if !strings.HasPrefix(pc.mainOrig, "https://") {
					v = strings.ReplaceAll(v, "; Secure", "")
					v = strings.ReplaceAll(v, "; secure", "")
				}
				resp.Header.Add(k, v)
			}
		}
	}

	if isStream {
		resp.Header.Set("Cache-Control", "no-cache, no-store, no-transform")
		resp.Header.Set("X-Accel-Buffering", "no")
		if pc.usage != nil {
			method, path := resp.Request.Method, resp.Request.URL.Path
			conversationID := ""
			if trace != nil {
				conversationID = trace.ConversationID
			}
			resp.Body = service.CaptureAccountUsage(resp.Body, pc.usage, pc.inputTokens, func(status int, code string, diagnostic *repository.NativeLogDiagnostics) {
				repository.InsertAPILog(repository.APILog{RequestID: pc.requestID, Endpoint: "mirror", Source: "mirror", Method: method, Path: path,
					NativeDiagnostics: diagnostic,
					Account:           pc.email, Model: pc.usage.Model, ConversationID: conversationID, Stream: true, StatusCode: status, DurationMs: pc.usage.DurationMs,
					Error: code + ": Mirror upstream stream failed after HTTP headers; the stream was forwarded unchanged"})
			})
		}
		return nil
	}
	if pc.usage != nil {
		pc.usage.DurationMs = time.Since(pc.usage.CreatedAt).Milliseconds()
		if err := repository.InsertUsage(*pc.usage); err != nil {
			slog.Error("[用量统计] 保存非流式响应记录失败", "err", err)
		}
		pc.usage = nil
	}
	// Downloaded files and byte ranges are user data, not the mirror shell.
	// Rewriting HTML/SVG downloads would alter the file and invalidate ranges.
	if preserveBody {
		return nil
	}

	needRewrite := false
	for _, t := range rewriteCT {
		if strings.Contains(ct, t) {
			needRewrite = true
			break
		}
	}
	injectBar := pc.onMain && !pc.publicAsset && strings.Contains(ct, "text/html")
	captureLimit := pc.onMain && !pc.publicAsset && pc.email != "" && resp.StatusCode == http.StatusTooManyRequests &&
		resp.Request != nil && strings.Contains(resp.Request.URL.Path, "/chat_conversations/") &&
		(strings.HasSuffix(resp.Request.URL.Path, "/completion") || strings.HasSuffix(resp.Request.URL.Path, "/tool_result"))
	if !needRewrite && !injectBar && !captureLimit {
		return nil
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRewriteBody+1))
	if err != nil {
		resp.Body.Close()
		return err
	}
	if len(data) > maxRewriteBody {
		// 超限时拼回已读内容并透传。
		slog.Info("[反代] 响应过大，跳过域名改写直接透传", "limit_mb", maxRewriteBody>>20, "content_type", ct)
		resp.Body = readCloserPair{io.MultiReader(bytes.NewReader(data), resp.Body), resp.Body}
		return nil
	}
	resp.Body.Close()
	if trace != nil && resp.StatusCode >= 400 {
		trace.UpstreamError = utils.UpstreamErrorLabel(data)
		trace.Validation = utils.UpstreamValidationIssues(data)
	}
	if captureLimit {
		stage := "completion"
		if strings.HasSuffix(resp.Request.URL.Path, "/tool_result") {
			stage = "tool_result"
		}
		diagnostic := service.RecordMirrorLimit(pc.email, pc.model, stage, resp.Header, data)
		if trace != nil {
			trace.LimitDiagnostics = diagnostic
		}
	}
	if needRewrite {
		data = rewriteBody(data, pc.mainOrig, pc.ucOrig)
	}
	if injectBar {
		data = injectPoolBar(data, pc.email)
	}
	// Validators from the upstream no longer describe a rewritten response.
	resp.Header.Del("ETag")
	resp.Header.Del("Content-MD5")
	resp.Body = io.NopCloser(bytes.NewReader(data))
	resp.Header.Set("Content-Length", fmt.Sprintf("%d", len(data)))
	resp.ContentLength = int64(len(data))
	return nil
}

func decodeProxyBody(resp *http.Response) error {
	encoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	var reader io.Reader
	switch encoding {
	case "", "identity":
		return nil
	case "gzip":
		decoded, err := gzip.NewReader(resp.Body)
		if err != nil {
			return err
		}
		reader = decoded
	case "deflate":
		decoded, err := zlib.NewReader(resp.Body)
		if err != nil {
			return err
		}
		reader = decoded
	case "br":
		reader = brotli.NewReader(resp.Body)
	default:
		return fmt.Errorf("unsupported upstream content encoding %q", encoding)
	}
	resp.Body = readCloserPair{reader, resp.Body}
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	return nil
}

var domainStripRe = regexp.MustCompile(`;\s*[Dd]omain=[^;]+`)

var (
	loginSuspectLock sync.Mutex
	loginSuspect     = map[string]time.Time{}
)

const loginSuspectWindow = 10 * time.Minute

type artifactTicket struct {
	credential string
	email      string
	expires    time.Time
}

var artifactTickets = struct {
	sync.Mutex
	items map[string]artifactTicket
}{items: map[string]artifactTicket{}}

func issueArtifactTicket(credential, email string) (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	now := time.Now()
	token := base64.RawURLEncoding.EncodeToString(b)
	artifactTickets.Lock()
	for key, ticket := range artifactTickets.items {
		if now.After(ticket.expires) {
			delete(artifactTickets.items, key)
		}
	}
	artifactTickets.items[token] = artifactTicket{credential, email, now.Add(10 * time.Minute)}
	artifactTickets.Unlock()
	return token, nil
}

// confirmLoginExpired 二次确认 /login 重定向。
func confirmLoginExpired(email string) bool {
	now := time.Now()
	loginSuspectLock.Lock()
	defer loginSuspectLock.Unlock()
	if t, ok := loginSuspect[email]; ok && now.Sub(t) <= loginSuspectWindow {
		delete(loginSuspect, email)
		return true
	}
	loginSuspect[email] = now
	return false
}

// isLoginRedirect 只识别 /login。
func isLoginRedirect(loc string) bool {
	if loc == "" {
		return false
	}
	low := strings.ToLower(loc)
	return strings.HasPrefix(low, "/login") ||
		strings.Contains(low, "claude.ai/login")
}

// ServeMainProxy 处理主站反代。
func ServeMainProxy(c *gin.Context) {
	c.Request = middleware.WithMirrorAudit(c.Request, &middleware.MirrorAudit{})
	ServeReverseProxy(c.Writer, c.Request, true)
}

// ServeUCProxy 处理 artifact 反代。
func ServeUCProxy(c *gin.Context) {
	ServeReverseProxy(c.Writer, c.Request, false)
}

// ServeReverseProxy 是反代入口。
func ServeReverseProxy(w http.ResponseWriter, r *http.Request, onMain bool) {
	// The web client probes this URL with credentials omitted for bundle
	// health/reload directives. The gateway has none and exposes no account data.
	if onMain && (r.Method == http.MethodGet || r.Method == http.MethodHead) && r.URL.Path == "/edge-api/client-health/check" {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"announce":[]}`)
		}
		return
	}
	// Public bundles need neither a pool login nor an account session, including
	// when a module loader omits credentials or the login cookie has expired.
	// Private /api/assets and all API/telemetry paths still require auth.
	if onMain && publicMirrorAsset(r) {
		pc := &proxyCtx{onMain: true, publicAsset: true, mainOrig: requestOrigin(r), ucOrig: artifactOrigin(r)}
		newProxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, pc)))
		return
	}
	credential := middleware.RequestCredential(r)
	artifactEmail := ""
	if !onMain {
		if pathCredential, pathAccount, path, ok := artifactAuth(r.URL.Path); ok {
			credential = pathCredential
			artifactEmail = pathAccount
			r.URL.Path = path
			r.URL.RawPath = ""
		}
	}
	valid, authErr := middleware.PoolCredentialValidContext(r.Context(), credential)
	if authErr != nil {
		w.Header().Set("Retry-After", "2")
		proxyAuthFailure(w, r, "mirror_database_unavailable", "Cannot verify credentials while the database is unavailable; retry shortly", http.StatusServiceUnavailable)
		return
	}
	if !valid {
		proxyAuthFailure(w, r, "mirror_auth_required", "Mirror authentication expired; sign in to the gateway again", http.StatusUnauthorized)
		return
	}

	browserCookies := parseCookieHeader(r.Header.Get("Cookie"))
	selected := browserCookies["pool_acct"]
	if artifactEmail != "" {
		selected = artifactEmail
		middleware.SetAuthResponseCookie(w, r, credential)
		http.SetCookie(w, &http.Cookie{Name: "pool_acct", Value: url.QueryEscape(artifactEmail), Path: "/", MaxAge: 31536000, HttpOnly: true, Secure: strings.HasPrefix(requestOrigin(r), "https://"), SameSite: http.SameSiteLaxMode})
	}
	record, accountErr := service.AccountByEmailContext(r.Context(), selected)
	if accountErr != nil {
		w.Header().Set("Retry-After", "2")
		proxyAuthFailure(w, r, "mirror_database_unavailable", "Cannot read the account database; retry shortly", http.StatusServiceUnavailable)
		return
	}

	if onMain {
		if record == nil {
			if selected != "" {
				http.SetCookie(w, &http.Cookie{Name: "pool_acct", Value: "", Path: "/", MaxAge: -1})
			}
			proxyAuthFailure(w, r, "mirror_account_required", "No selected mirror account; select an account from the gateway", http.StatusUnauthorized)
			return
		}
	}
	if record == nil {
		http.Error(w, "no selected account", http.StatusUnauthorized)
		return
	}
	email := record.Email
	if trace := middleware.MirrorAuditFrom(r); trace != nil {
		trace.Account = email
		trace.OrganizationID = record.OrgUUID
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		for i := 0; i+1 < len(parts); i++ {
			if parts[i] == "chat_conversations" || parts[i] == "chat_conversations_v2" {
				if id, err := uuid.Parse(parts[i+1]); err == nil {
					trace.ConversationID = id.String()
				}
			}
		}
	}
	mainOrig := requestOrigin(r)
	ucOrig := artifactOrigin(r)
	if onMain && ucOrig != "https://"+ucHost {
		ticket, err := issueArtifactTicket(credential, email)
		if err != nil {
			http.Error(w, "artifact authorization unavailable", http.StatusInternalServerError)
			return
		}
		ucOrig += authPrefix + ticket
	}
	if !onMain {
		ucOrig = requestOrigin(r)
		if parentOrigin := strings.TrimSpace(r.URL.Query().Get("parentOrigin")); parentOrigin != "" {
			mainOrig = parentOrigin
		}
	}
	pc := &proxyCtx{
		record:         record,
		email:          email,
		browserCookies: r.Header.Get("Cookie"),
		onMain:         onMain,
		mainOrig:       mainOrig,
		ucOrig:         ucOrig,
		requestID:      w.Header().Get("X-Request-ID"),
	}
	if onMain && r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/organizations/") && strings.HasSuffix(r.URL.Path, "/completion") {
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			http.Error(w, "无法读取对话内容", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var message struct {
			Prompt      string `json:"prompt"`
			Model       string `json:"model"`
			Attachments []struct {
				Text string `json:"extracted_content"`
			} `json:"attachments"`
			Styles []struct {
				Prompt string `json:"prompt"`
			} `json:"personalized_styles"`
		}
		// Accounting is best effort: a new web prompt/attachment shape must not
		// reject a request or hide the upstream quota response. Forward the
		// original bytes and let Claude.ai validate its own completion schema.
		if err := json.Unmarshal(body, &message); err != nil {
			// Recover the model even if a new upstream attachment shape is unknown.
			var metadata struct {
				Model string `json:"model"`
			}
			_ = json.Unmarshal(body, &metadata)
			message.Model = metadata.Model
		}
		pc.model = message.Model
		if trace := middleware.MirrorAuditFrom(r); trace != nil {
			trace.Model = pc.model
			trace.RequestShape = utils.MirrorRequestShape(body)
		}
		if until := service.AccountRateLimitUntil(record, pc.model); !until.IsZero() {
			if trace := middleware.MirrorAuditFrom(r); trace != nil {
				trace.BlockedUntil = until.UTC().Format(time.RFC3339)
			}
			w.Header().Set("Retry-After", fmt.Sprint(max(1, int(time.Until(until).Seconds()+0.999))))
			proxyAuthFailure(w, r, "mirror_account_rate_limited", "Selected account is rate limited until "+until.UTC().Format(time.RFC3339)+"; no upstream generation was started. Select an available account for a new conversation or wait for reset.", http.StatusTooManyRequests)
			return
		}
		pc.inputTokens = utils.EstimateTokens(message.Prompt)
		for _, attachment := range message.Attachments {
			pc.inputTokens += utils.EstimateTokens(attachment.Text)
		}
		for _, style := range message.Styles {
			pc.inputTokens += utils.EstimateTokens(style.Prompt)
		}
		pc.usage = &repository.UsageRecord{Account: email, Model: message.Model, Endpoint: "mirror", CreatedAt: time.Now().UTC()}
		if trace := middleware.MirrorAuditFrom(r); trace != nil {
			trace.Model = message.Model
		}
	}
	ctx := context.WithValue(r.Context(), ctxKey{}, pc)
	defer func() {
		if v := recover(); v != nil {
			if v == http.ErrAbortHandler {
				return
			}
			panic(v)
		}
	}()
	newProxy.ServeHTTP(w, r.WithContext(ctx))
}

// Fetch/SSE/download failures must not redirect to a successful dashboard HTML
// response. Only a top-level document navigation should return to the pool.
func proxyAuthFailure(w http.ResponseWriter, r *http.Request, code, message string, status int) {
	w.Header().Set("X-Mirror-Error", code)
	if status == http.StatusUnauthorized && r.Method == http.MethodGet && r.Header.Get("Sec-Fetch-Dest") != "empty" && strings.Contains(r.Header.Get("Accept"), "text/html") {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	typ := "authentication_error"
	if status == http.StatusTooManyRequests {
		typ = "rate_limit_error"
	} else if status >= 500 {
		typ = "api_error"
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": typ, "code": code, "message": message}})
}

func publicMirrorAsset(r *http.Request) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	path := r.URL.Path
	if strings.Contains(path, "\\") || strings.Contains(path, "%") {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return strings.HasPrefix(path, "/claude-ai/v2/assets/") || strings.HasPrefix(path, "/_next/static/") || publicCatalogPath.MatchString(path)
}

var publicCatalogPath = regexp.MustCompile(`^/i18n/(?:s/)?[A-Za-z][A-Za-z0-9-]{0,35}\.json$`)

func artifactAuth(path string) (string, string, string, bool) {
	if !strings.HasPrefix(path, authPrefix) {
		return "", "", "", false
	}
	rest := strings.TrimPrefix(path, authPrefix)
	token, path, _ := strings.Cut(rest, "/")
	if token == "" {
		return "", "", "", false
	}
	artifactTickets.Lock()
	ticket, found := artifactTickets.items[token]
	if found && time.Now().After(ticket.expires) {
		delete(artifactTickets.items, token)
		found = false
	}
	artifactTickets.Unlock()
	if !found {
		return "", "", "", false
	}
	return ticket.credential, ticket.email, "/" + path, true
}

// IsUCHost 判断 artifact Host。
func IsUCHost(hostport string) bool {
	host := hostname(hostport)
	if configured := hostname(config.Get().WebUCHost); configured != "" {
		return strings.EqualFold(host, configured)
	}
	return strings.EqualFold(host, "localhost") || strings.HasPrefix(strings.ToLower(host), "uc.")
}

func artifactOrigin(r *http.Request) string {
	scheme := requestScheme(r)
	mainHost := hostname(r.Host)
	ucHostName := hostname(config.Get().WebUCHost)
	// A public Render hostname has no corresponding localhost/uc.* service.
	// Leave the official isolated sandbox intact unless a real second hostname
	// has been configured; never move arbitrary artifact scripts onto the admin origin.
	local := mainHost == "127.0.0.1" || mainHost == "::1" || mainHost == "localhost"
	if !local && (ucHostName == "" || ucHostName == "localhost") {
		return "https://" + ucHost
	}
	if ucHostName == "" {
		if mainHost == "127.0.0.1" || mainHost == "::1" {
			ucHostName = "localhost"
		} else {
			ucHostName = "uc." + mainHost
		}
	}
	if port := requestPort(r.Host); port != "" {
		ucHostName = net.JoinHostPort(ucHostName, port)
	}
	return scheme + "://" + ucHostName
}

func requestOrigin(r *http.Request) string {
	return requestScheme(r) + "://" + r.Host
}

func requestScheme(r *http.Request) string {
	scheme := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0])
	if scheme == "" {
		scheme = "http"
		if r.TLS != nil {
			scheme = "https"
		}
	}
	if scheme == "wss" {
		return "https"
	}
	if scheme == "ws" {
		return "http"
	}
	return scheme
}

func hostname(hostport string) string {
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		return host
	}
	return strings.Trim(hostport, "[]")
}

func requestPort(hostport string) string {
	_, port, _ := net.SplitHostPort(hostport)
	return port
}

var skipAccountCookies = map[string]bool{
	"cf_clearance": true,
	"__cf_bm":      true,
}

func cookieHeader(record *repository.Account) string {
	if record == nil {
		return ""
	}
	ck := make(map[string]string, len(record.Cookies)+1)
	for key, value := range record.Cookies {
		ck[key] = value
	}
	if record.OrgUUID != "" {
		ck["lastActiveOrg"] = record.OrgUUID
	}
	parts := make([]string, 0, len(ck))
	for k, v := range ck {
		if skipAccountCookies[k] {
			continue
		}
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, "; ")
}

func mergeProxyCookies(browser, account string) string {
	merged := map[string]string{}
	for _, header := range []string{browser, account} {
		for _, part := range strings.Split(header, ";") {
			name, value, ok := strings.Cut(strings.TrimSpace(part), "=")
			if ok && name != middleware.AuthCookieName && name != "pool_acct" && name != "pool_cid" && name != "mirror" {
				merged[name] = value
			}
		}
	}
	parts := make([]string, 0, len(merged))
	for name, value := range merged {
		parts = append(parts, name+"="+value)
	}
	return strings.Join(parts, "; ")
}

// parseCookieHeader 解析 Cookie，并还原 URL 编码值。
func parseCookieHeader(header string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(header, ";") {
		if i := strings.IndexByte(part, '='); i >= 0 {
			key := strings.TrimSpace(part[:i])
			val := strings.TrimSpace(part[i+1:])
			if dec, err := url.QueryUnescape(val); err == nil {
				val = dec
			}
			out[key] = val
		}
	}
	return out
}

// rewriteBody 改写官网域名。
func rewriteBody(data []byte, mainOrigin, ucOrigin string) []byte {
	mainNet := strings.TrimPrefix(strings.TrimPrefix(mainOrigin, "https://"), "http://")
	ucNet := strings.TrimPrefix(strings.TrimPrefix(ucOrigin, "https://"), "http://")
	wsOrigin := strings.Replace(strings.Replace(mainOrigin, "https://", "wss://", 1), "http://", "ws://", 1)
	pairs := []string{
		"https://" + ucHost, ucOrigin, "https://claudeusercontent.com", ucOrigin,
		ucHost, ucNet, "claudeusercontent.com", ucNet,
		"https://" + assetsHost, mainOrigin, "https://" + upstreamHost, mainOrigin,
		"https://assets.claude.ai", mainOrigin, "//assets.claude.ai/", "//" + mainNet + "/",
		"wss://" + upstreamHost, wsOrigin, "ws://" + upstreamHost, wsOrigin,
		"//" + upstreamHost, "//" + mainNet,
	}
	// JSON and Flight responses can escape the slashes in absolute URLs.
	for _, host := range []string{upstreamHost, assetsHost, "assets.claude.ai", ucHost, "claudeusercontent.com"} {
		target := mainOrigin
		if strings.Contains(host, "claudeusercontent") {
			target = ucOrigin
		}
		pairs = append(pairs, strings.ReplaceAll("https://"+host, "/", `\/`), strings.ReplaceAll(target, "/", `\/`))
	}
	return []byte(strings.NewReplacer(pairs...).Replace(string(data)))
}

// injectPoolBar 注入账号浮条。
func injectPoolBar(data []byte, email string) []byte {
	text := string(data)
	if !strings.Contains(text, "</body>") {
		return data
	}
	safeEmail := html.EscapeString(email)
	if safeEmail == "" {
		safeEmail = "—"
	}

	bar := `<div id="__pool_bar__" class="pb-card">` +
		`<span class="pb-acct" title="` + safeEmail + `">` +
		`<span class="pb-label">账号</span>` +
		`<b class="pb-email">` + safeEmail + `</b></span>` +
		`<a class="pb-switch" href="/">切换账号</a>` +
		`</div>`

	css := `<style>` +
		`#__pool_bar__.pb-card{position:fixed;right:14px;top:120px;z-index:2147483647;` +
		`display:flex;align-items:center;gap:9px;max-width:360px;box-sizing:border-box;` +
		`padding:9px 11px;` +
		`font:12px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI","Microsoft YaHei",sans-serif;` +
		`color:#3d3a34;background:rgba(252,251,248,.92);` +
		`-webkit-backdrop-filter:saturate(1.4) blur(10px);backdrop-filter:saturate(1.4) blur(10px);` +
		`border:1px solid #e7e3da;border-radius:12px;` +
		`box-shadow:0 6px 24px -6px rgba(60,50,30,.18),0 1px 3px rgba(60,50,30,.08);` +
		`animation:pbin .28s cubic-bezier(.2,.8,.3,1)}` +
		`@keyframes pbin{from{opacity:0;transform:translateY(-8px)}to{opacity:1;transform:none}}` +
		`#__pool_bar__ .pb-acct{display:flex;align-items:baseline;gap:5px;min-width:0}` +
		`#__pool_bar__ .pb-label{color:#9a968c;flex:none}` +
		`#__pool_bar__ .pb-email{font-weight:600;color:#1f1e1c;white-space:nowrap;overflow:hidden;` +
		`text-overflow:ellipsis;min-width:0}` +
		`#__pool_bar__ .pb-switch{flex:none;color:#c96442;font-weight:600;text-decoration:none;` +
		`padding:3px 9px;border-radius:7px;transition:background .15s}` +
		`#__pool_bar__ .pb-switch:hover{background:rgba(201,100,66,.1)}` +
		`</style>`

	text = strings.Replace(text, "</body>", css+bar+"</body>", 1)
	return []byte(text)
}

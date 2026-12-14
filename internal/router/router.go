package router

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"claude2api/internal/adapter"
	"claude2api/internal/config"
	"claude2api/internal/handler"
	"claude2api/internal/middleware"
	"claude2api/internal/repository"
	"claude2api/internal/tunnel"
	"claude2api/web"

	"github.com/gin-gonic/gin"
)

// NewMainEngine 构造主站引擎。
func NewMainEngine() *gin.Engine {
	r := gin.Default()
	r.Use(func(c *gin.Context) {
		p := c.Request.URL.Path
		if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/v1/") || p == "/healthz" || p == "/readyz" {
			c.Header("Cache-Control", "no-store")
		}
		if strings.HasPrefix(p, "/static/") && !strings.HasPrefix(p, "/static/vendor/") {
			c.Header("Cache-Control", "no-cache")
		}
		c.Next()
	})
	r.Use(middleware.APIAudit())
	r.GET("/healthz", func(c *gin.Context) { c.JSON(200, gin.H{"status": "ok"}) })
	r.GET("/readyz", func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
		defer cancel()
		if repository.Ping(ctx) != nil {
			c.JSON(503, gin.H{"status": "unavailable", "component": "database"})
			return
		}
		if probe := tunnel.Probe(ctx); probe.Enabled && probe.Status != "ok" {
			c.JSON(503, gin.H{"status": "unavailable", "component": "tunnel"})
			return
		}
		c.JSON(200, gin.H{"status": "ready"})
	})
	r.GET("/api/version", handler.AppVersion)
	r.GET("/api/changelog", handler.AppChangelog)

	admin := r.Group("/api")
	admin.Use(middleware.AdminAuth())
	admin.POST("/login", handler.AdminLogin)
	admin.POST("/logout", handler.AdminLogout)

	admin.GET("/accounts", handler.AdminAccounts)
	admin.POST("/accounts/batch", handler.AdminChangeAccounts)
	admin.POST("/accounts/export", handler.AdminExportAccounts)
	admin.POST("/accounts/import", handler.AdminImportAccounts)
	admin.POST("/accounts/refresh", handler.AdminRefreshAccount)
	admin.GET("/config", handler.AdminGetConfig)
	admin.GET("/diagnostics", handler.AdminDiagnostics)
	admin.GET("/native/recoveries/:session", handler.AdminNativeRecovery)
	admin.POST("/config", handler.AdminUpdateConfig)
	admin.POST("/delete", handler.AdminDeleteAccount)
	admin.POST("/delete-expired", handler.AdminDeleteExpired)

	admin.GET("/keys", handler.AdminListKeys)
	admin.POST("/keys", handler.AdminCreateKey)
	admin.POST("/keys/delete", handler.AdminDeleteKey)

	admin.GET("/logs", handler.AdminListLogs)
	admin.GET("/logs/live", adapter.AdminLiveNativeStreams)
	admin.GET("/usage", handler.AdminUsage)
	admin.GET("/logs/:id", handler.AdminGetLog)
	admin.GET("/logs/:id/conversation", handler.AdminReadConversation)
	admin.POST("/logs/delete", handler.AdminDeleteLogs)

	pool := r.Group("/pool")
	pool.Use(middleware.PoolAuth())
	pool.GET("/api/list", handler.PoolList)
	pool.GET("/api/select", handler.PoolSelect)

	// 2api 必须早于 NoRoute 反代。
	api := r.Group("/v1")
	api.Use(middleware.APIKey())
	api.Use(func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, adapter.MaxAPIBodyBytes)
		c.Next()
	})
	api.GET("/models", adapter.ListModels)
	api.GET("/models/:model", adapter.GetModel)
	api.GET("/native/capabilities", adapter.NativeCapabilities)
	api.GET("/usage", adapter.UnsupportedBillingUsage)
	api.POST("/chat/completions", adapter.OpenAIChat)
	api.POST("/responses", adapter.OpenAIResponses)
	api.POST("/messages", adapter.AnthropicMessages)
	api.POST("/messages/count_tokens", adapter.CountTokens)
	api.DELETE("/native/sessions/:id", adapter.DeleteNativeSession)
	// New-API balance probing must never fall into selected-account mirror auth.
	r.GET("/api/usage/token", middleware.APIKey(), adapter.UnsupportedBillingUsage)

	r.StaticFS("/static", http.FS(web.FS))
	r.Match([]string{http.MethodGet, http.MethodHead}, "/favicon.ico", func(c *gin.Context) {
		c.Header("Cache-Control", "public, max-age=86400")
		c.Header("Content-Type", "image/svg+xml")
		c.FileFromFS("/claude.svg", http.FS(web.FS))
	})
	r.GET("/", page("index.html"))
	r.HEAD("/", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.Status(http.StatusOK)
	})

	r.NoRoute(func(c *gin.Context) {
		// An already open dashboard can still call these retired local routes.
		switch c.Request.URL.Path {
		case "/api/accounts/live-usage", "/api/accounts/usage":
			c.JSON(http.StatusNotFound, gin.H{"error": "此用量查询入口已移除，请刷新管理页面"})
			return
		}
		// Codex treats 426 on the Responses WebSocket handshake as a
		// signal to send a fresh HTTP/SSE request.
		if c.Request.Method == http.MethodGet && c.Request.URL.Path == "/v1/responses" &&
			strings.EqualFold(c.GetHeader("Upgrade"), "websocket") {
			c.Set("responses_websocket_fallback", true)
			c.JSON(http.StatusUpgradeRequired, gin.H{"type": "error", "request_id": c.GetString("request_id"), "error": gin.H{
				"type": "invalid_request_error", "code": "responses_websocket_unsupported", "message": "Use POST /v1/responses with stream=true for HTTP/SSE",
			}})
			return
		}
		if (c.Request.URL.Path == "/v1" || strings.HasPrefix(c.Request.URL.Path, "/v1/")) && !middleware.MirrorRequest(c.Request) {
			c.JSON(http.StatusNotFound, gin.H{"type": "error", "request_id": c.GetString("request_id"), "error": gin.H{"type": "not_found_error", "message": "Unknown API endpoint"}})
			return
		}
		handler.ServeMainProxy(c)
	})
	return r
}

func newSinglePortHandler() http.Handler {
	mainEngine := NewMainEngine()
	ucEngine := gin.Default()
	ucEngine.NoRoute(handler.ServeUCProxy)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handler.IsUCHost(r.Host) {
			ucEngine.ServeHTTP(w, r)
			return
		}
		mainEngine.ServeHTTP(w, r)
	})
}

func page(name string) gin.HandlerFunc {
	data, err := web.FS.ReadFile(name)
	if err != nil {
		panic(err)
	}
	data = []byte(strings.ReplaceAll(string(data), "{{WEB_REVISION}}", web.Revision))
	return func(c *gin.Context) {
		// A missing attachment URL can resolve to /. Never let fetch/XHR save
		// the dashboard HTML as context.txt (or consume it as an API response).
		accept := c.GetHeader("Accept")
		if c.GetHeader("Sec-Fetch-Dest") == "empty" || (accept != "" && !strings.Contains(accept, "text/html")) {
			c.JSON(http.StatusNotFound, gin.H{"type": "error", "error": gin.H{"type": "not_found_error", "message": "This is the dashboard URL, not an attachment or API endpoint"}})
			return
		}
		c.Header("Cache-Control", "no-store")
		c.Data(http.StatusOK, "text/html; charset=utf-8", data)
	}
}

// RunServer 启动 Web 服务。
func RunServer() error {
	opts, err := tunnel.FromEnvironment()
	if err != nil {
		return err
	}
	s := config.Get()
	if opts.Enabled() && s.WebPort == 20241 {
		return fmt.Errorf("PORT 20241 is reserved for local cloudflared readiness when the tunnel is enabled")
	}
	gin.SetMode(gin.ReleaseMode)

	addr := net.JoinHostPort(s.WebHost, fmt.Sprint(s.WebPort))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer listener.Close()
	shutdown, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	stopTunnel, err := tunnel.Start(opts)
	if err != nil {
		return err
	}
	defer stopTunnel()
	fmt.Printf("[web] 镜像 + 管理已启动: http://%s\n", addr)
	fmt.Printf("[web]   管理与号池入口:        http://%s/\n", addr)
	fmt.Printf("[web]   镜像站(claude.ai):     选择账号后进入\n")
	fmt.Printf("[web]   artifact 沙箱与主站共用端口\n")
	fmt.Println("[web] 按 Ctrl+C 停止")
	server := http.Server{Addr: addr, Handler: newSinglePortHandler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	serverErrors := make(chan error, 1)
	go func() { serverErrors <- server.Serve(listener) }()
	select {
	case err := <-serverErrors:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-shutdown.Done():
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if server.Shutdown(ctx) != nil {
			_ = server.Close()
		}
	}
	return nil
}

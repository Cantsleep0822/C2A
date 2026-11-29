package handler

import (
	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/internal/service"
	"claude2api/internal/tunnel"
	"context"
	"github.com/gin-gonic/gin"
	"strings"
	"time"
)

func AdminDiagnostics(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 25*time.Second)
	defer cancel()
	ingress := tunnel.Probe(ctx)
	dbctx, dbcancel := context.WithTimeout(ctx, 3*time.Second)
	db := service.ConnectionProbe{Status: "ok", Message: "数据库连接正常"}
	started := time.Now()
	if repository.Ping(dbctx) != nil {
		db.Status = "error"
		db.Message = "数据库连接失败或超时"
	}
	db.DurationMs = time.Since(started).Milliseconds()
	dbcancel()
	upstream := service.ConnectionProbe{Status: "skipped", Message: "数据库不可用，无法读取账号"}
	if db.Status == "ok" {
		upstream = service.ProbeClaude(ctx)
	}
	s := config.Get()
	artifact := "使用官方隔离沙箱；如需代理私有 Artifacts，请配置独立沙箱域名"
	if host := strings.TrimSpace(s.WebUCHost); host != "" && host != "localhost" {
		artifact = "已配置独立沙箱域名，请确认其 DNS 和 TLS 均连接到此服务"
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, gin.H{"database": db, "upstream": upstream, "tunnel": ingress, "proxy_configured": s.Proxy != "", "artifacts": artifact})
}

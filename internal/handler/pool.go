package handler

import (
	"log/slog"
	"net/http"

	"claude2api/internal/repository"
	"claude2api/internal/service"

	"github.com/gin-gonic/gin"
)

func PoolList(c *gin.Context) {
	current, _ := c.Cookie("pool_acct")
	items := []gin.H{}
	accounts, err := repository.LoadAccountsContext(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "账号数据库读取失败或超时"})
		return
	}
	for _, account := range accounts {
		if !service.AccountUsable(&account) {
			continue
		}
		status := account.Status
		if status == "" {
			status = "unknown"
		}
		items = append(items, gin.H{"email": account.Email, "status": status, "subscription_plan": account.SubscriptionPlan, "usage": account.Usage, "usage_updated_at": account.UsageUpdatedAt})
	}
	c.JSON(http.StatusOK, gin.H{"accounts": items, "current": current})
}

func PoolSelect(c *gin.Context) {
	email := c.Query("email")
	if account := service.AccountByEmail(email); account != nil {
		c.SetCookie("pool_acct", email, 31536000, "/", "", false, false)
		c.SetCookie("mirror", "claude", 31536000, "/", "", false, false)
		// The web bootstrap reads the selected organization from the browser.
		// A stale value from another pool account can break a valid session.
		if account.OrgUUID != "" {
			c.SetCookie("lastActiveOrg", account.OrgUUID, 31536000, "/", "", c.Request.TLS != nil || c.GetHeader("X-Forwarded-Proto") == "https", false)
		} else {
			c.SetCookie("lastActiveOrg", "", -1, "/", "", false, false)
		}
		slog.Info("[号池] 切换当前账号", "email", email)
	} else {
		c.SetCookie("pool_acct", "", -1, "/", "", false, false)
		slog.Info("[号池] 切换为自动轮询")
	}
	c.Redirect(http.StatusFound, "/new")
}

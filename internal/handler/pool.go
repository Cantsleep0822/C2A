package handler

import (
	"crypto/rand"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"time"

	"claude2api/internal/repository"
	"claude2api/internal/service"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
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
		view := service.PublicAccountView(&account)
		status := view.Status
		if status == "" {
			status = "unknown"
		}
		items = append(items, gin.H{"email": view.Email, "status": status, "credential_status": view.CredentialStatus, "subscription_plan": view.SubscriptionPlan, "usage": view.Usage, "usage_updated_at": view.UsageUpdatedAt, "rate_limits": view.RateLimits})
	}
	c.JSON(http.StatusOK, gin.H{"accounts": items, "current": current})
}

func PoolSelect(c *gin.Context) {
	redirect := "/new"
	if conversation := c.Query("conversation"); conversation != "" {
		id, err := uuid.Parse(conversation)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "会话标识无效"})
			return
		}
		redirect = "/chat/" + id.String()
	}
	email := c.Query("email")
	if email == "" {
		accounts, err := repository.LoadAccountsContext(c.Request.Context())
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "账号数据库读取失败或超时，请重试"})
			return
		}
		var candidates []string
		var earliest time.Time
		model := c.Query("model")
		for i := range accounts {
			account := &accounts[i]
			if !service.AccountUsable(account) || (model != "" && !service.AccountSupportsModel(account, model)) {
				continue
			}
			if until := service.AccountSelectionLimit(account, model); !until.IsZero() {
				if earliest.IsZero() || until.Before(earliest) {
					earliest = until
				}
				continue
			}
			candidates = append(candidates, account.Email)
		}
		if len(candidates) == 0 {
			if !earliest.IsZero() {
				c.Header("Retry-After", fmt.Sprint(max(1, int(time.Until(earliest).Seconds()+0.999))))
				c.JSON(http.StatusTooManyRequests, gin.H{"error": "账号暂时限额，请等待恢复；仍可手动选择账号查看历史会话"})
				return
			}
			c.JSON(http.StatusNotFound, gin.H{"error": "没有可用账号，请先导入或刷新账号"})
			return
		}
		index, err := rand.Int(rand.Reader, big.NewInt(int64(len(candidates))))
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "暂时无法选择账号，请重试"})
			return
		}
		email = candidates[index.Int64()]
	}
	account, err := service.AccountByEmailContext(c.Request.Context(), email)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "账号数据库读取失败或超时，请重试"})
		return
	}
	if account != nil {
		secure := c.Request.TLS != nil || c.GetHeader("X-Forwarded-Proto") == "https"
		c.SetSameSite(http.SameSiteLaxMode)
		c.SetCookie("pool_acct", email, 31536000, "/", "", secure, true)
		c.SetCookie("mirror", "claude", 31536000, "/", "", secure, true)
		// The web bootstrap reads the selected organization from the browser.
		// A stale value from another pool account can break a valid session.
		if account.OrgUUID != "" {
			c.SetCookie("lastActiveOrg", account.OrgUUID, 31536000, "/", "", c.Request.TLS != nil || c.GetHeader("X-Forwarded-Proto") == "https", false)
		} else {
			c.SetCookie("lastActiveOrg", "", -1, "/", "", false, false)
		}
		slog.Info("[号池] 切换当前账号", "email", email)
	} else {
		c.JSON(http.StatusNotFound, gin.H{"error": "所选账号不可用，请重新选择"})
		return
	}
	c.Header("Cache-Control", "no-store")
	if strings.Contains(c.GetHeader("Accept"), "application/json") {
		c.JSON(http.StatusOK, gin.H{"redirect": redirect})
		return
	}
	c.Redirect(http.StatusFound, redirect)
}

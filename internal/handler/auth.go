package handler

import (
	"net/http"

	"claude2api/internal/config"
	"claude2api/internal/middleware"
	"claude2api/internal/repository"

	"github.com/gin-gonic/gin"
)

func AdminLogin(c *gin.Context) {
	var body struct {
		Credential string `json:"credential"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	if body.Credential == config.Get().AdminPassword && body.Credential != "" {
		middleware.SetAuthCookie(c, body.Credential)
		c.JSON(http.StatusOK, gin.H{"role": "admin"})
		return
	}
	valid, err := repository.ValidateAPIKeyContext(c.Request.Context(), body.Credential)
	if err != nil {
		c.Header("Retry-After", "2")
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "密钥数据库暂时不可用，请稍后重试"})
	} else if valid {
		middleware.SetAuthCookie(c, body.Credential)
		c.JSON(http.StatusOK, gin.H{"role": "pool"})
	} else {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "密码或密钥错误"})
	}
}

func AdminLogout(c *gin.Context) {
	middleware.ClearAuthCookie(c)
	c.Status(http.StatusNoContent)
}

package middleware

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"claude2api/internal/config"
	"claude2api/internal/repository"

	"github.com/gin-gonic/gin"
)

const AuthCookieName = "claude2api_auth"

// An explicit API credential always selects the API surface. Unmatched browser
// requests with a selected pool account belong to the mirror, including /v1/*
// notification streams. ServeReverseProxy still validates the cookie/account.
func MirrorRequest(r *http.Request) bool {
	if r.Header.Get("Authorization") != "" || r.Header.Get("x-api-key") != "" {
		return false
	}
	for _, prefix := range []string{"/v1/messages", "/v1/chat/completions", "/v1/responses", "/v1/models", "/v1/native"} {
		if r.URL.Path == prefix || strings.HasPrefix(r.URL.Path, prefix+"/") {
			return false
		}
	}
	if cookie, err := r.Cookie("pool_acct"); err == nil && cookie.Value != "" {
		return true
	}
	// Preserve mirror routing if selection expired: its handler can return a
	// useful authentication error rather than an unrelated API-route 404.
	cookie, err := r.Cookie("mirror")
	return err == nil && cookie.Value == "claude"
}

// AdminAuth 保护管理 API。
func AdminAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		p := c.Request.URL.Path
		if p == "/api/login" || p == "/api/logout" {
			c.Next()
			return
		}
		credential := bearerToken(c.GetHeader("Authorization"))
		// Only the read-only conversation document supports navigation with
		// the existing admin cookie. Other admin endpoints retain Bearer auth.
		if c.Request.Method == http.MethodGet && c.FullPath() == "/api/logs/:id/conversation" {
			credential = RequestCredential(c.Request)
		}
		if AdminCredentialValid(credential) {
			if bearerToken(c.GetHeader("Authorization")) != "" {
				SetAuthCookie(c, credential)
			}
			c.Next()
			return
		}
		if !strings.Contains(p, "/api/") {
			c.Redirect(http.StatusFound, "/")
			c.Abort()
			return
		}
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "未登录或密码错误"})
	}
}

// PoolAuth 保护号池页面和接口。
func PoolAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		credential := RequestCredential(c.Request)
		valid, err := PoolCredentialValidContext(c.Request.Context(), credential)
		if err != nil {
			authDatabaseFailure(c)
			return
		}
		if valid {
			if bearerToken(c.GetHeader("Authorization")) != "" {
				SetAuthCookie(c, credential)
			}
			c.Next()
			return
		}
		if !strings.Contains(c.Request.URL.Path, "/api/") {
			c.Redirect(http.StatusFound, "/")
			c.Abort()
			return
		}
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid or missing pool key"})
	}
}

// SetAuthCookie 保存登录凭据。
func SetAuthCookie(c *gin.Context, credential string) {
	secure := c.Request.TLS != nil || c.GetHeader("X-Forwarded-Proto") == "https"
	c.SetCookie(AuthCookieName, credential, 86400, "/", "", secure, true)
}

func ClearAuthCookie(c *gin.Context) {
	secure := c.Request.TLS != nil || c.GetHeader("X-Forwarded-Proto") == "https"
	c.SetCookie(AuthCookieName, "", -1, "/", "", secure, true)
}

// SetAuthResponseCookie 同步 artifact 登录凭据。
func SetAuthResponseCookie(w http.ResponseWriter, r *http.Request, credential string) {
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	http.SetCookie(w, &http.Cookie{
		Name: AuthCookieName, Value: url.QueryEscape(credential), Path: "/", MaxAge: 86400,
		Secure: secure, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
}

// RequestCredential 读取 Bearer 或 Cookie。
func RequestCredential(r *http.Request) string {
	if credential := bearerToken(r.Header.Get("Authorization")); credential != "" {
		return credential
	}
	cookie, err := r.Cookie(AuthCookieName)
	if err != nil {
		return ""
	}
	// Gin SetCookie URL-encodes values. Match Gin Cookie's decoding here;
	// passwords containing +, /, %, spaces or non-ASCII otherwise fail only
	// after navigation drops the dashboard's Authorization header.
	credential, err := url.QueryUnescape(cookie.Value)
	if err != nil {
		return ""
	}
	return credential
}

func AdminCredentialValid(credential string) bool {
	pw := config.Get().AdminPassword
	return pw != "" && credential == pw
}

func PoolCredentialValid(credential string) bool {
	valid, _ := PoolCredentialValidContext(context.Background(), credential)
	return valid
}

func PoolCredentialValidContext(ctx context.Context, credential string) (bool, error) {
	if AdminCredentialValid(credential) {
		return true, nil
	}
	return repository.ValidateAPIKeyContext(ctx, credential)
}

func authDatabaseFailure(c *gin.Context) {
	c.Header("Retry-After", "2")
	c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
		"type": "error", "request_id": c.GetString("request_id"),
		"error": gin.H{"type": "api_error", "code": "auth_database_unavailable", "message": "Cannot verify credentials while the database is unavailable; retry shortly"},
	})
}

// APIKey 保护 2api。
func APIKey() gin.HandlerFunc {
	return func(c *gin.Context) {
		token := bearerToken(c.GetHeader("Authorization"))
		if token == "" {
			token = strings.TrimSpace(c.GetHeader("x-api-key"))
		}
		// 后台在线测试可复用管理密码。
		if pw := config.Get().AdminPassword; pw != "" && token == pw {
			c.Next()
			return
		}
		valid, err := repository.ValidateAPIKeyContext(c.Request.Context(), token)
		if err != nil {
			authDatabaseFailure(c)
			return
		}
		if valid {
			c.Next()
			return
		}
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
			"type": "error", "request_id": c.GetString("request_id"),
			"error": gin.H{"message": "无效的 API 密钥", "type": "authentication_error"},
		})
	}
}

// bearerToken 解析 Bearer token。
func bearerToken(h string) string {
	h = strings.TrimSpace(h)
	if len(h) >= 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return h
}

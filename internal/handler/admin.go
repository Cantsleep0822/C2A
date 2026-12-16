package handler

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"claude2api/internal/config"
	"claude2api/internal/repository"
	"claude2api/internal/service"
	"claude2api/web"

	"github.com/gin-gonic/gin"
)

func AdminAccounts(c *gin.Context) {
	accounts, err := repository.LoadAccountsContext(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "账号数据库读取失败或超时，请检查 Turso 连接"})
		return
	}
	capacity := service.DefaultNativeManager().Status()
	public := make([]service.PublicAccount, 0, len(accounts))
	for i := range accounts {
		public = append(public, *service.PublicAccountView(&accounts[i]))
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"accounts": public, "native": capacity, "web_revision": web.Revision})
}

// AdminExportAccounts 导出所选账号的 sessionKey，每行一个。
func AdminExportAccounts(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var body struct {
		IDs []uint `json:"ids" binding:"required,min=1,unique,dive,gt=0"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请选择要导出的账号"})
		return
	}
	accounts, err := repository.LoadAccountsContext(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "账号数据库读取失败或超时，请检查 Turso 连接"})
		return
	}
	selected := make(map[uint]struct{}, len(body.IDs))
	for _, id := range body.IDs {
		selected[id] = struct{}{}
	}
	keys := make([]string, 0, len(body.IDs))
	for i := range accounts {
		if _, ok := selected[accounts[i].ID]; !ok {
			continue
		}
		key := strings.TrimSpace(service.SessionKey(&accounts[i]))
		if key != "" && !strings.ContainsFunc(key, unicode.IsSpace) {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "所选账号没有可导出的 sessionKey"})
		return
	}
	c.Header("Content-Disposition", `attachment; filename="claude2api-session-keys.txt"`)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("X-Exported-Count", strconv.Itoa(len(keys)))
	c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(strings.Join(keys, "\n")+"\n"))
}

// AdminImportAccounts 批量导入账号。
func AdminImportAccounts(c *gin.Context) {
	var body struct {
		SessionKeys string `json:"session_keys"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}

	items := parseImportSessionKeys(body.SessionKeys)
	if len(items) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "没有可导入的 sessionKey"})
		return
	}
	h := c.Writer.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-store, no-transform")
	h.Set("X-Accel-Buffering", "no")
	send := func(event string, data any) {
		b, _ := json.Marshal(data)
		fmt.Fprintf(c.Writer, "event: %s\ndata: %s\n\n", event, b)
		c.Writer.Flush()
	}
	imported, failed := 0, 0
	send("progress", gin.H{"total": len(items), "completed": 0, "imported": 0, "failed": 0})
	for result := range importAccounts(c.Request.Context(), items) {
		if result.err != "" {
			failed++
		} else {
			imported++
		}
		send("progress", gin.H{"total": len(items), "completed": imported + failed, "imported": imported, "failed": failed, "email": result.email, "error": result.err})
	}
	send("done", gin.H{"done": true, "total": len(items), "imported": imported, "failed": failed})
	slog.Info("[导入] 批量导入完成", "total", len(items), "imported", imported, "failed", failed)
}

func parseImportSessionKeys(text string) []string {
	seen := map[string]bool{}
	items := []string{}
	for _, key := range strings.Fields(text) {
		if !seen[key] {
			seen[key] = true
			items = append(items, key)
		}
	}
	return items
}

type importResult struct{ email, err string }

func importAccounts(ctx context.Context, items []string) <-chan importResult {
	results := make(chan importResult, len(items))
	go func() {
		defer close(results)
		var wg sync.WaitGroup
		// ponytail: 固定 10 并发，上游限流变化时再改为配置项。
		sem := make(chan struct{}, 10)
		slog.Info("[导入] 批量导入开始", "total", len(items))
		for _, key := range items {
			select {
			case <-ctx.Done():
				wg.Wait()
				return
			case sem <- struct{}{}:
			}
			wg.Go(func() {
				defer func() { <-sem }()
				info, err := service.LookupImportAccount(ctx, key)
				if err != nil || info == nil || info.Email == "" || info.OrgUUID == "" {
					slog.Warn("[导入] 查询账号信息失败", "err", err)
					message := "查询账号信息失败"
					if service.IsRejectedAccountSession(err) {
						message = "sessionKey 已失效或格式错误"
					} else if err == nil && info != nil && info.Email != "" {
						message = "账号未返回可确认的组织"
					}
					results <- importResult{err: message}
					return
				}
				now := time.Now().UTC()
				if err := repository.UpsertAccount(&repository.Account{Email: info.Email, OrgUUID: info.OrgUUID, Cookies: map[string]string{"sessionKey": key}, Status: "active", SubscriptionPlan: info.SubscriptionPlan, Models: info.Models, ModelsUpdatedAt: &now}); err != nil {
					slog.Warn("[导入] 保存账号失败", "email", info.Email, "err", err)
					results <- importResult{email: info.Email, err: "保存账号失败"}
					return
				}
				results <- importResult{email: info.Email}
			})
		}
		wg.Wait()
	}()
	return results
}

// AdminRefreshAccount 刷新账号。
func AdminRefreshAccount(c *gin.Context) {
	var body struct {
		Email string `json:"email"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || strings.TrimSpace(body.Email) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请选择要刷新的账号"})
		return
	}
	account, removed, err := service.RefreshAccount(c.Request.Context(), strings.TrimSpace(body.Email))
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "未能确认校验结果已保存，请刷新列表核对"})
		return
	}
	if removed {
		c.JSON(http.StatusOK, gin.H{"removed": 1})
		return
	}
	if account == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "账号不存在或缺少 sessionKey"})
		return
	}
	if account.Disabled {
		c.JSON(http.StatusConflict, gin.H{"error": "账号已禁用，未执行刷新"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"account": service.PublicAccountView(account)})
}

func AdminGetConfig(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"config": config.Get()})
}

func AdminUpdateConfig(c *gin.Context) {
	var patch map[string]any
	if err := c.ShouldBindJSON(&patch); err != nil || patch == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "配置必须是 JSON 对象"})
		return
	}
	cfg, err := config.Update(patch)
	if errors.Is(err, config.ErrInvalidSetting) || errors.Is(err, config.ErrInvalidStatusCheckInterval) || errors.Is(err, config.ErrInvalidTaskSetting) {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "配置保存失败"})
		return
	}
	slog.Info("[配置] 已更新配置项", "keys", configKeys(patch))
	c.JSON(http.StatusOK, gin.H{"config": cfg})
}

func AdminDeleteAccount(c *gin.Context) {
	var body struct {
		Email string `json:"email"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || strings.TrimSpace(body.Email) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供账号邮箱"})
		return
	}
	removed := repository.DeleteAccount(body.Email)
	slog.Info("[删除] 账号已删除", "email", body.Email, "removed", removed)
	c.JSON(http.StatusOK, gin.H{"removed": removed})
}

func AdminChangeAccounts(c *gin.Context) {
	var body struct {
		Action string `json:"action" binding:"required,oneof=disable restore delete delete_expired"`
		IDs    []uint `json:"ids" binding:"required,min=1,max=900,unique,dive,gt=0"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请选择有效操作和 1 至 900 个不同账号"})
		return
	}
	changed, err := repository.ChangeAccounts(c.Request.Context(), body.IDs, body.Action)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "账号操作未能确认，请刷新列表核对"})
		return
	}
	slog.Info("[账号] 批量操作", "action", body.Action, "selected", len(body.IDs), "changed", changed)
	c.JSON(http.StatusOK, gin.H{"changed": changed})
}

func AdminDeleteExpired(c *gin.Context) {
	emails, err := repository.DeleteExpiredAccounts(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "清理未能确认，请刷新列表核对"})
		return
	}
	slog.Info("[删除] 一键删除失效账号", "count", len(emails))
	c.JSON(http.StatusOK, gin.H{"removed": len(emails), "emails": emails})
}

func AdminListKeys(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	keys, err := repository.ListAPIKeysContext(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "密钥列表读取失败或超时，请检查数据库连接"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"keys": keys})
}

func AdminCreateKey(c *gin.Context) {
	var body struct {
		Name string `json:"name"`
		Key  string `json:"key"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	k, err := repository.CreateAPIKey(strings.TrimSpace(body.Name), strings.TrimSpace(body.Key))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	slog.Info("[密钥] 新建 API 密钥", "name", k.Name)
	c.JSON(http.StatusOK, gin.H{"key": k})
}

func AdminDeleteKey(c *gin.Context) {
	var body struct {
		ID int64 `json:"id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.ID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请提供有效的密钥 ID"})
		return
	}
	removed := repository.DeleteAPIKey(body.ID)
	slog.Info("[密钥] 删除 API 密钥", "id", body.ID, "removed", removed)
	c.JSON(http.StatusOK, gin.H{"removed": removed})
}

func AdminListLogs(c *gin.Context) {
	limit := atoiDefault(c.Query("limit"), 50)
	offset := atoiDefault(c.Query("offset"), 0)
	filter := repository.APILogFilter{
		Account: strings.TrimSpace(c.Query("account")),
		Model:   strings.TrimSpace(c.Query("model")),
	}
	if len(filter.Account) > 512 || len(filter.Model) > 512 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "筛选条件过长"})
		return
	}
	if raw := strings.TrimSpace(c.Query("status")); raw != "" {
		code, err := strconv.Atoi(raw)
		if err != nil || len(raw) != 3 || code < 100 || code > 599 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请输入 100 至 599 之间的状态码"})
			return
		}
		filter.StatusCode = code
	}
	if raw := c.Query("errors_only"); raw != "" {
		value, err := strconv.ParseBool(raw)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "失败筛选参数无效"})
			return
		}
		filter.ErrorsOnly = value
	}
	// Sample before reading. A write racing this query must still invalidate it.
	revision := repository.APILogRevision()
	logs, total, err := repository.LoadAPILogs(c.Request.Context(), limit, offset, filter)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "调用日志读取失败或超时，请检查 Turso 连接"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"logs": logs, "total": total, "revision": revision})
}

func AdminGetLog(c *gin.Context) {
	key := strings.TrimSpace(c.Param("id"))
	var log repository.APILog
	var ok bool
	var err error
	if suffix, found := strings.CutPrefix(key, "req_"); found {
		if len(suffix) != 32 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请输入完整的请求 ID"})
			return
		}
		if _, invalid := hex.DecodeString(suffix); invalid != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请求 ID 格式错误"})
			return
		}
		log, ok, err = repository.GetAPILogByRequestID(c.Request.Context(), strings.ToLower(key))
	} else {
		id, parseErr := strconv.ParseInt(key, 10, 64)
		if parseErr != nil || id <= 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "请输入日志编号或完整的请求 ID"})
			return
		}
		log, ok, err = repository.GetAPILog(c.Request.Context(), id)
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "调用详情读取失败或超时，请稍后重试"})
		return
	}
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "日志不存在"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"log": log})
}

func AdminDeleteLogs(c *gin.Context) {
	var body struct {
		IDs  []int64 `json:"ids"`
		Keep *int    `json:"keep"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.Keep != nil && len(body.IDs) > 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请指定保留条数或要删除的日志 ID"})
		return
	}
	if body.Keep != nil {
		if *body.Keep < 0 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "保留条数不能小于 0"})
			return
		}
		removed := repository.TrimAPILogs(*body.Keep)
		slog.Info("[日志] 清理调用日志", "keep", *body.Keep, "removed", removed)
		c.JSON(http.StatusOK, gin.H{"removed": removed})
		return
	}
	if len(body.IDs) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请选择要删除的日志"})
		return
	}
	removed := repository.DeleteAPILogs(body.IDs)
	slog.Info("[日志] 批量删除调用日志", "removed", removed)
	c.JSON(http.StatusOK, gin.H{"removed": removed})
}

// configKeys 只记录配置键名。
func configKeys(patch map[string]any) []string {
	keys := make([]string, 0, len(patch))
	for k := range patch {
		keys = append(keys, k)
	}
	return keys
}

// atoiDefault 解析整数。
func atoiDefault(s string, def int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
		return n
	}
	return def
}

package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"html/template"
	"strconv"

	"claude2api/internal/repository"
	"claude2api/internal/service"
	"github.com/gin-gonic/gin"
)

var readLogConversation = service.ReadConversation

// The log supplies the account and UUID. Query parameters cannot switch the
// account; AdminAuth protects the route and no pool cookie is changed.
func AdminReadConversation(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		c.JSON(400, gin.H{"error": "调用编号无效"})
		return
	}
	log, ok, err := repository.GetAPILog(c.Request.Context(), id)
	if err != nil {
		c.JSON(503, gin.H{"error": "调用详情读取失败或超时，请稍后重试"})
		return
	}
	if !ok || log.Account == "" || log.ConversationID == "" {
		c.JSON(404, gin.H{"error": "这条日志未记录账号或网页会话"})
		return
	}
	account, err := service.AccountByEmailContext(c.Request.Context(), log.Account)
	if err != nil {
		c.JSON(503, gin.H{"error": "账号数据库暂时不可用，请稍后重试"})
		return
	}
	value, err := readLogConversation(c.Request.Context(), account, log.ConversationID)
	if err != nil {
		status, message := 502, "读取上游会话失败"
		var failure *service.NativeError
		if errors.As(err, &failure) {
			status, message = failure.Status, failure.Message
		}
		c.JSON(status, gin.H{"error": message})
		return
	}
	type row struct{ Role, Time, Stop, Content string }
	rows := []row{}
	if messages, ok := value["chat_messages"].([]any); ok {
		for _, message := range messages {
			if item, ok := message.(map[string]any); ok {
				role, _ := item["sender"].(string)
				at, _ := item["created_at"].(string)
				stop, _ := item["stop_reason"].(string)
				content, _ := json.MarshalIndent(item, "", "  ")
				rows = append(rows, row{role, at, stop, string(content)})
			}
		}
	}
	data := struct {
		ID                    int64
		Account, Conversation string
		TerminalTool          string
		TerminalWaitSeconds   int64
		Rows                  []row
	}{ID: id, Account: log.Account, Conversation: log.ConversationID, Rows: rows}
	if log.NativeDiagnostics != nil {
		data.TerminalTool = log.NativeDiagnostics.TerminalTool
		data.TerminalWaitSeconds = log.NativeDiagnostics.TerminalWaitMs / 1000
	}
	var body bytes.Buffer
	if err := conversationPage.Execute(&body, data); err != nil {
		c.JSON(500, gin.H{"error": "无法显示会话"})
		return
	}
	c.Data(200, "text/html; charset=utf-8", body.Bytes())
}

var conversationPage = template.Must(template.New("conversation").Parse(`<!doctype html><html lang="zh-CN">
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>会话记录 · #{{.ID}}</title>
<style>body{max-width:1100px;margin:32px auto;padding:0 20px;color:#292723;background:#faf9f5;font:15px/1.65 system-ui,sans-serif}h1{font-size:24px}header,article{padding:20px;margin-bottom:18px;border:1px solid #dedbd3;border-radius:12px;background:white}p{overflow-wrap:anywhere}pre{white-space:pre-wrap;overflow-wrap:anywhere;font:13px/1.6 ui-monospace,monospace}summary{cursor:pointer}small{color:#716d65}a{color:#9e482e}</style>
<header>
  <a href="/">返回后台</a><h1>会话记录 · 调用 #{{.ID}}</h1>
  <p>{{.Account}}<br><small>{{.Conversation}}</small></p>
  <p>这是本次读取的上游会话快照。刷新页面可读取最新记录。</p>
  {{if .TerminalTool}}<p><strong>本次调用已向客户端交付终止型工具 {{.TerminalTool}}。</strong>
    网关等待回执{{if .TerminalWaitSeconds}} {{.TerminalWaitSeconds}} 秒{{end}}后可回收上游流。客户端的工具执行结果以本地记录为准。</p>{{end}}
</header>
{{range .Rows}}<article><details open><summary><b>{{.Role}}</b> <small>{{.Time}}{{if .Stop}} · 上游结束原因 {{.Stop}}{{end}}</small></summary><pre>{{.Content}}</pre></details></article>
{{else}}<p>上游暂未返回消息。</p>{{end}}</html>`))

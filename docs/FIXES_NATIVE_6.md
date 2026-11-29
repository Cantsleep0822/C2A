# 工具续接、网页事件与镜像修复

版本：`v1.3.4-native.6`；日期：2026-11-29。修改位于当前源码目录，重新构建部署后生效。

## 原因与修复

### 图一的“空回”

这是没有正文的工具调用回合。上游内容中有 `Bash(command=pwd)`，图三又带回了对应 ID 的 `/d/Test` 结果，说明客户端确实收到并执行了调用。旧后台 `renderLogResponse` 只显示 `text`，工具调用只藏在诊断 JSON 中，因此显示空白。现在直接展示工具名、ID、参数；没有正文时说明当前内容类型，失败后的 `null` 也有明确说明。

这不代表所有空内容都成功：如果上游以 `end_turn` 完成，却只有网页思考/内部沙箱活动，没有正文或公开工具内容，现在返回 `native_empty_response`，不再记成成功空回。真实的客户端 `tool_use` 回合仍正常交付。

### 图二的 502 与标题偏离任务

`applyNativeDelta` 未处理 `tool_use_block_update_delta`，因此 `server_tool_use(create_file)` 一出现该事件就报协议错误。现在将该类网页更新保存在诊断中，不发给严格的 API SDK；内部沙箱的进度文本和扩展事件同样不打断客户端工具流。客户端执行参数仍要求合法 JSON，进度更新不能替换工具 ID、名称或可执行参数。

样本未给出失败 delta 的完整 payload，公开官方 API 文档也未定义这个网页私有事件；兼容测试使用了字段更新样本，不能据此声称穷尽所有未来格式。未知客户端参数更新仍明确失败。

标题请求是独立任务，却开始执行 `<session>` 中引用的绘图任务。这与网页模型自身指令/工具环境干扰相符；不能仅凭摘要证明请求串线。代码中无工具历史的新请求会创建独立会话，本次未把它们合并。旧版仅通过 `personalized_styles.prompt` 传递系统指令，无法保证网页默认样式被当成 API system；现在首轮还明确携带 API 指令上下文，说明引用会话是待处理材料，并保留客户端工具的工作区说明。没有添加伪附件，工具 schema 始终通过结构化 `tools` 字段发送。

这一改动改善指令可见性，但网页接口仍没有官方 API system 角色，真实标题质量需要部署验证，不能保证模型永远遵循输出格式。

### 图三和后续重复 409

旧版三种适配器只提取请求最后一条消息或末尾连续的工具结果。Claude Code 会在结果后追加用户角色的 `system-reminder`；结果不再位于末尾，于是 `Results` 为空，而会话仍有待处理调用，反复触发 `native_result_required`。这是结果提取错误，不是 `pwd` 未执行，也不是账号 sessionKey 失效。

现在仅扫描当前连续 user/tool 尾部，遇到上一条 assistant/调用项即停止，避免重新提交历史结果；保持结果 ID、内容和 `is_error`。支持结果与附加文本处于同一消息或连续消息。普通续接也合并连续用户文本及其图片。

网页保持中的 completion 只有 `/tool_result` 可供提交：附加文本作为有明确标签的内容块，追加到最后一个工具结果，原始请求和原结果保持用于校验/日志；响应标记 `X-Tool-Compatibility: gateway-bridge`。这不是官方 API 同级 user 文本的完整语义。结果内部多模态块继续保留，额外同级图片/文档则明确拒绝，避免静默丢内容。真正缺少结果、重复 ID、跨密钥、会话过期仍会报错。

### 镜像 401 与“Claude 暂时无法使用”

sessionKey 有效与镜像入口能否正常工作是两件事。本次修复了以下已确认的代码缺陷：

- Gin 写入登录 Cookie 时 URL 编码，但反代使用 `http.Request.Cookie` 原样读取。密码含 `+`、`/`、`%`、空格或中文时，后台带 Bearer 的请求成功，跳转后的镜像 Cookie 却校验失败。读取现在按相同规则解码，主站和 Artifacts Cookie 写入统一。
- 旧反代对公开 JS/CSS 也先要求登录与选中账号。本次不带账号访问用户列出的四个 JS URL，全部返回 200，确认它们是公开资源。现在仅允许 `GET/HEAD /claude-ai/v2/assets/*` 与 `/_next/static/*` 公开反代，检查路径穿越，且不向资源域发送浏览器或账号 Cookie。`/api/assets/*`、遥测、会话及其他私有接口仍鉴权。
- 对照所列资源及其直接依赖的公开网页代码，补全 `x-service-name`、`x-organization-uuid`、Connect、客户端 build/capabilities、语言、文件与会话相关请求头。静态资源 Origin/Referer 使用网页主站。上游不能覆写网关控制 Cookie，HTTPS 不再剥掉上游 Cookie 的 Secure。
- 切换账号时同步浏览器 `lastActiveOrg`；上游 Cookie 和已有组织请求头与选中的账号组织对齐，避免残留另一个账号的组织上下文。

公开网页代码中，“Claude is temporarily unavailable. Try again in a moment.” 对应 `5xx`，初始化失败也会使用类似提示。这不是专门的 sessionKey 失效提示。现有日志只有方法/路径/401，不能证明每次 401 来自哪一层，也不能据此保证所有线上故障已消失。

现在日志和 `X-Mirror-Error` 区分：`mirror_auth_required`（本地登录）、`mirror_account_required`（账号选择）、`upstream_http_401/403/5xx`（上游状态）、`upstream_connection_error`（连接）、`upstream_session_expired`（上游登录跳转）。镜像 completion 即使先返回 HTTP 200，之后 SSE 错误或断流也会写失败日志；原流字节不改写，不记录原始错误正文中的敏感内容。

## 验证

- 真正的 NativeManager + 本地 HTTP handler + Anthropic 官方 Go SDK，JSON/SSE 两种方式：网页 thinking → create_file 更新事件/结果 → Bash pwd → 工具结果与独立尾随提醒 → 最终回答。调用 ID 和参数保留；completion 仅一次，工具结果仅提交一次。
- 三种 API 的尾部结果提取，包括旧调用历史、当前调用、尾随提醒；原结果中的 `is_error` 保留。
- 客户端参数篡改/未知 delta 继续拒绝；纯思考的成功空回转换为错误并释放会话。
- 镜像模拟浏览器登录/选账号/初始化/遥测，通过真实鉴权入口、反代和 SQLite 日志；包含特殊字符密码、原始 sessionKey、旧组织信息和上游 503 来源。
- 用户列出的四个公开 JS 在无登录 Cookie 时通过反代；私有 API 和路径穿越不放行；校验请求头、Cookie 和 URL 改写。
- 镜像 SSE 内错误的捕获与字节不变检查；原有下载、服务端工具、MCP、API 与数据库测试继续执行。
- 全量 `go test -race ./... -count=1 -timeout 120s`、`go vet ./...`、`node --check web/app.js`、已有 Python 离线测试通过。
- 后台工具调用/空内容提示及 HTML 转义检查通过；Linux/Windows amd64 无 CGO 构建通过。Windows 实际进程验证版本、健康/就绪、特殊字符 Cookie 登录、镜像错误来源、API 鉴权与空账号池错误；进程已停止。

未使用用户真实 sessionKey，未连接用户 Render 服务或 Turso Cloud。公开资源下载、模拟上游测试不能替代线上模型生成与完整网页初始化验收。

## 部署与清理

部署 `v1.3.4-native.6` 后，确认后台版本；退出并重新登录网关、重新选择账号，再强制刷新镜像页面。无需因为本地 Cookie 缺陷而更换仍有效的 sessionKey。新建 Claude Code 会话进行验证：进程重启无法恢复旧的 completion TCP/SSE 连接。

若仍显示暂时不可用，查看同一时间的镜像失败路径和新错误码：`mirror_*` 指向网关入口，`upstream_http_5xx` 或流中 `upstream_overloaded` 指向真实上游，不能通过静态资源放行消除。

交付源码包位于 `artifacts/`，Linux/Windows amd64 二进制位于 `dist/`，SHA-256 见 `artifacts/SHA256SUMS.txt`。本次临时 `native6_tmp_test.go` / `mirror6_tmp_test.go`、公开参考下载和独立工作缓存在验证后删除；原有测试保留并更新相关断言。

## 资料

- [Anthropic 工具调用结果格式](https://platform.claude.com/docs/en/agents-and-tools/tool-use/handle-tool-calls)：工具结果在前，附加文本在后。
- [Anthropic Messages API](https://platform.claude.com/docs/en/api/messages/create)：连续 user/assistant 消息合并规则。
- [Anthropic 流式协议](https://platform.claude.com/docs/en/build-with-claude/streaming)：工具参数增量与流中错误。
- [Gin v1.10.0 Cookie 实现](https://github.com/gin-gonic/gin/blob/v1.10.0/context.go)：SetCookie 的 QueryEscape 与 Cookie 的 QueryUnescape。
- [Clove 固定版本传输](https://github.com/mirrorange/clove/blob/0bdbbb4867d0b619cfabc8d04dad2afb714f80dc/app/core/external/claude_client.py)：completion 与 tool_result 两条请求链路。
- [用户报错的公开网页 JS](https://assets-proxy.anthropic.com/claude-ai/v2/assets/v1/shared-39-BDTjaVU9.js)、[遥测请求实现](https://assets-proxy.anthropic.com/claude-ai/v2/assets/v1/shared-l-p-m-w-1-BfVeRckb.js)：本次读取的实际前端资源，仅用作私有网页协议观察，不代表官方 API 契约。

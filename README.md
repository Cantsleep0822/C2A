# claude2api

当前版本 `v1.3.9-native.11`：增加可选的容器内 Cloudflare Tunnel，让自有域名经隧道直接连接本地服务，避开 Render 公网入口；补齐隧道进程管理、连接诊断、流式防压缩和入口验收。详见 [Cloudflare Tunnel 配置](docs/DEPLOY_CLOUDFLARE_TUNNEL.md) 和 [本次修改记录](docs/FIXES_NATIVE_11.md)。此前工具调用与失败清理修复见 [native.10 记录](docs/FIXES_NATIVE_10.md)。

将 Claude.ai 免费账号池与 Clove 网页结构化工具协议融合为单个 Go 服务，提供 Anthropic Messages、OpenAI Chat Completions 和 OpenAI Responses 接口。面向 **Render 免费 Web Service + Turso libSQL 数据库** 部署。

**这一版已完成本地实现与模拟上游验证；真实免费账号是否接受当前网页工具协议，由部署后的端到端测试确认。** 不包含 chat2work，不需要 Claude Desktop，也未引入 OAuth 付费账号路径。

## 本次融合内容

- 保留原项目账号导入、模型目录、后台、密钥、日志与用量管理。
- 默认 `TOOL_MODE=native`，工具 schema 通过上游 `tools` 字段发送，接收上游 `tool_use` 和 JSON 参数增量。
- 客户端执行工具后，结果通过同一 Claude.ai 会话的 `/tool_result` 回传，继续读取原 completion 连接。
- 账号与会话绑定，按 API 密钥隔离，校验调用 ID、重复结果、模型与工具集合；过期、取消和协议失败明确返回错误。
- 只有首次连接失败且尚未输出时才可尝试其他账号。工具执行后不换号重放，不自动退回文本工具协议。
- Turso 持久化账号、密钥、UI 配置和日志；环境变量覆盖部署配置。`/healthz` 与 `/readyz` 分别检查进程和数据库。
- 扩展网页搜索、抓取和代码执行的配置与事件通路，保留云端结果和引用；支持远程 MCP 与自由文本工具兼容。具体成熟度与配置见 [工具能力说明](docs/NATIVE_TOOLS.md)。

原生工具定义仍占用模型上下文。此处的“原生”指使用上游结构化工具协议，不意味着具备官方付费 API 的所有控制参数。

## 部署与验收

完整步骤见 **[Render + Turso + Cloudflare Tunnel 部署教程](docs/DEPLOY_RENDER.md)**，已包含隧道创建、环境变量、域名回源、WAF 设置和验收。根目录的 `render.yaml` 可作为 Render Blueprint 使用。

已有 Render + Turso 部署遇到入口 WAF 误拦截时，重新部署此版本并设置 `CLOUDFLARE_TUNNEL_TOKEN`，在 Cloudflare 将域名路由到 **`http://127.0.0.1:10000`**（容器 `PORT`）。无需额外容器或 Render 自定义域名绑定；没有令牌时保持原部署方式。域名自身的 Cloudflare WAF / Access 规则仍然适用；具体操作见上面的隧道配置文档。

必需环境变量：

| 名称 | 用途 |
| --- | --- |
| `ADMIN_PASSWORD` | 后台密码，Blueprint 自动生成 |
| `TURSO_DATABASE_URL` | Turso **libSQL** 数据库地址 |
| `TURSO_AUTH_TOKEN` | 数据库读写令牌 |

部署后导入免费账号、创建网关 API 密钥，使用 `/v1/models` 返回的模型 ID。用 Python 3 运行闭环验收：

```sh
python scripts/verify_native.py
python scripts/verify_native.py --stream
```

脚本读取 `GATEWAY_BASE_URL`、`GATEWAY_API_KEY`、`GATEWAY_MODEL`，检查结构化调用、工具结果续接和最终回答。密钥不应放入仓库。

## 能力边界

- 客户端工具完整验证后逐个交付，大参数按 UTF-8 分片；不承诺同轮并行批次。`tool_choice` 目前只接受 `auto`，不支持严格 schema 强制约束或 JSON 结构化输出格式，相关请求明确拒绝。服务端工具会继续读取同一条上游连接。
- 工具结果回传时允许新增工具、调整顺序与描述/缓存提示；新增定义在下一次上游 completion 生效。当前 completion 的 schema 和执行器保持原定义，删除或改变它们仍明确报错。新 completion 可替换或清空工具集合；省略 `tools` 继承保存的配置，显式 `[]` 清空。
- 搜索已实现网页 `web_search_v0` 与会话开关转换；抓取和代码执行目前是版本化描述符透传加结果处理，是否需要其他网页配置仍待实测。可在部署环境中提供经验证的类型、会话设置和子工具名覆盖。
- `bash_*`、`text_editor_*`、`computer_*` 由客户端执行。MCP 由网关连接指定远程服务器执行；自由文本工具通过单字符串 JSON 参数桥接，没有语法约束保证。
- 支持 API 请求结果中的原始调用 ID 自动续接。自定义客户端可额外携带响应头提供的 `X-Native-Session-ID`，在同一网页会话内继续普通用户消息。
- system 通过网页 `personalized_styles.prompt` 与首轮显式指令上下文传递，不创建 `context.txt`；网页协议无法提供完整的官方 API 角色语义。旧工具历史无法恢复到原会话时返回 409，不将其转成提示词模拟。
- 工具结果支持同轮附加文本和连续用户消息（包括 Claude Code 的尾随提醒）。网页续接只有 `/tool_result`，附加文本作为有标签的内容块追加到最后一个结果，并返回 `X-Tool-Compatibility: gateway-bridge`；结果 ID、原内容和 `is_error` 保留。附加图片/文档目前明确拒绝，结果内部的多模态块仍保留。
- 已知网页沙箱工具留在上游处理，调用与结果仅保留在诊断记录；客户端同名工具优先按注册定义交付。客户端文件任务增加执行环境说明，但不能保证网页模型完全忽略自身沙箱技能。
- 连接只在当前进程有效，Turso 保存持久数据，不保存或恢复 TCP/SSE 连接。每次 API 生成最多 20 分钟，已成功交付工具后保持上游连接，下一次回传重新计时；空闲会话 5 分钟清理。上游客户端工具等待期限仍独立存在（本次网页记录为 4 分钟）。完成任务可主动 DELETE 会话释放账号。
- Token 数是本地估算；未实现官方 API 的缓存、采样、输出长度等全部参数语义。真实上游模型、额度与网页协议由账号当前权限决定。
- `TOOL_MODE=legacy` 仅用于显式回归旧版功能，使用旧文本协议，不能当作原生调用验收。正常部署保持 `native`。

## 开发验证

```sh
go test ./... -count=1
go test -race ./... -count=1
go vet ./...
CGO_ENABLED=0 go build ./cmd/server
```

测试默认不访问真实 Claude 账号。Turso 协议测试使用本地 HTTP 服务和真实 SQLite，验证 libSQL Go 驱动与 GORM 迁移、事务及序列化；远程 MCP 使用本地 HTTPS 测试服务。真实数据库测试需要显式设置 `RUN_LIVE_TURSO_TESTS=1` 和专用测试库凭据。

验证记录见 [docs/VALIDATION.md](docs/VALIDATION.md)。上游参考和许可见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)；原项目文档保存在 [docs/UPSTREAM_README.md](docs/UPSTREAM_README.md)。

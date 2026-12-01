# claude2api

当前版本为 `v1.3.17-native.19`。新增默认启用的实验性额度续接：使用目标账号的真实身份请求服务端原生分叉，核对历史与异步确认后才切换；未被上游接收的工具结果仅在真实待决状态完整保留时续接。成功普通请求不增加历史查询或数据库写入；迁移有统一超时、候选数量及并发上限，不提供提示词历史回放。跨账号权限及待决状态复制仍需部署实测，不能保证无损恢复隐藏思考或服务器缓存。实现、性能边界和测试方法见 [native.19 说明](docs/FIXES_NATIVE_19.md)。此前修复见 [镜像配额调查](docs/FIXES_2026-12-01_MIRROR_QUOTA.md)、[更新记录](CHANGELOG.md) 和 [工具兼容范围](docs/NATIVE_TOOLS.md)。容器内隧道配置见 [Cloudflare Tunnel 配置](docs/DEPLOY_CLOUDFLARE_TUNNEL.md)。

将 Claude.ai 免费账号池与 Clove 网页结构化工具协议融合为单个 Go 服务，提供 Anthropic Messages、OpenAI Chat Completions 和 OpenAI Responses 接口。面向 **Render 免费 Web Service + Turso libSQL 数据库** 部署。

**这一版已完成本地实现与模拟上游验证；真实免费账号是否接受当前网页工具协议，由部署后的端到端测试确认。** 不包含 chat2work，不需要 Claude Desktop，也未引入 OAuth 付费账号路径。

## 本次融合内容

- 保留原项目账号导入、模型目录、后台、密钥、日志与用量管理。
- 默认 `TOOL_MODE=native`，工具 schema 通过上游 `tools` 字段发送，接收上游 `tool_use` 和 JSON 参数增量。
- 客户端执行工具后，结果通过同一 Claude.ai 会话的 `/tool_result` 回传，继续读取原 completion 连接。
- 账号与会话绑定，按 API 密钥隔离，校验调用 ID、重复结果、模型与工具集合；过期、取消和协议失败明确返回错误。
- 首次连接失败且尚未输出时可换号；额度耗尽时另可尝试经过完整校验的服务端分叉。已经被上游接收的回执不重复提交，不重新执行本地工具，不自动退回文本历史协议。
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

- 客户端工具完整验证后逐个交付，大参数按 UTF-8 分片。同轮交付以单个调用为单位，`tool_choice` 接受 `auto`。独立 JSON 对象输出使用结构化工具和本地 schema 校验。服务端工具会继续读取同一条上游连接。
- 工具结果回传时允许新增工具、调整顺序与描述/缓存提示；新增定义在下一次上游 completion 生效。当前 completion 的 schema 和执行器保持原定义，删除或改变它们仍明确报错。新 completion 可替换或清空工具集合；省略 `tools` 继承保存的配置，显式 `[]` 清空。
- 直接搜索和基础抓取共用 Claude.ai 的原生浏览工具。程序化抓取及其他服务端工具由上游按版本和账号决定。混合请求在指定的上游 400 后可以保留浏览能力重试，并在日志列出省略的可选工具。
- `bash_*`、`text_editor_*`、`computer_*` 由客户端执行。MCP 由网关连接指定远程服务器执行；自由文本工具通过单字符串 JSON 参数桥接，没有语法约束保证。
- 原始调用 ID 自动定位待回传结果。普通追问可使用历史中最近的工具 ID，或带上响应头提供的 `X-Native-Session-ID`。关闭自动删会话后，从空闲回收或重启中恢复也会继续使用原网页会话。
- system 通过网页 `personalized_styles.prompt` 与首轮显式指令上下文传递，不创建 `context.txt`；网页协议无法提供完整的官方 API 角色语义。旧工具历史无法恢复到原会话时返回 422，不将其转成提示词模拟。
- 工具结果的 ID、内容和显式 `is_error` 保持结构化。同轮附加文字以带标签的内容块提交，Claude Code 在成功交接后发来的独立消息会作为新用户轮次处理。结果内部的多模态块保留。
- 网页内置工具留在上游处理，调用与结果保留在诊断记录。来源明确标为 `first_party` 的调用由网页处理，客户端工具按注册的精确名称交付。
- 每次 API 生成最多 20 分钟，待回执/暂停会话空闲回收期限为 60 分钟，普通已完成会话为 5 分钟，并受上游自身等待期限约束。识别出的 Claude Code 结束工具在 45 秒无回执后由清理器停止生成。已完成回合释放生成名额；开启保留网页会话时，SQLite/Turso 保存续接位置。冷恢复时重新发送已使用的工具定义和 system 指令。主动 DELETE 会话会撤销续接绑定。
- 真实额度/容量限制仍返回 429 和 `Retry-After`；不可恢复的工具续接返回 422 或流内错误，携带 `retryable:false` 和原始原因。网关不会将已执行工具换号重放。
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

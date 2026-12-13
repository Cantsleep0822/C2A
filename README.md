# claude2api

当前版本为 `v1.4.13`。[Auto Mode 旧版对照及复测范围](docs/ULTRACODE_1413.md) · [Ultracode 调查](docs/ULTRACODE_1412.md) · [第三轮 905 条调用核对表](docs/ULTRACODE_1412_REQUESTS.md)。简单文本请求直接提交用户内容，工具通过结构化 `tools` 字段声明。调用方省略思考选项时通常沿用网页默认值。独立、无工具的 Claude Code Chat 权限审查按 v1.3.21 使用缺省 `high`。显式档位按原值提交。恢复已保存的会话时，网关核对已交付的系统指令，匹配后只发送本轮新内容。网页后端决定实际生成速度、输出上限和计费口径。[更新记录](CHANGELOG.md) · [工具兼容范围](docs/NATIVE_TOOLS.md) · [Cloudflare Tunnel 配置](docs/DEPLOY_CLOUDFLARE_TUNNEL.md)

将 Claude.ai 免费账号池与 Clove 网页结构化工具协议融合为单个 Go 服务，提供 Anthropic Messages、OpenAI Chat Completions 和 OpenAI Responses 接口。面向 **Render 免费 Web Service + Turso libSQL 数据库** 部署。

在 `v1.4.4` 的实网复测中，Claude Code 单轮正确解出 406 KB 长文本题。Ultracode 雨夜便利店原题记录了 26 次自动分类器放行，主回合结束时场景仍未完工。251 秒 Bash 成功执行一次，网页接收器已在回执送达前关闭。本轮日志和 `v1.4.5` 的本机复测见[验收记录](docs/VALIDATION.md)。

## 本次融合内容

- 保留原项目账号导入、模型目录、后台、密钥、日志与用量管理。
- 默认 `TOOL_MODE=native`，工具 schema 通过上游 `tools` 字段发送，接收上游 `tool_use` 和 JSON 参数增量。
- 客户端执行工具后，结果通过同一 Claude.ai 会话的 `/tool_result` 回传，继续读取原 completion 连接。
- 账号与会话绑定，按 API 密钥隔离，校验调用 ID、重复结果、模型与工具集合；过期、取消和协议失败明确返回错误。
- 明确的生成前失败可按重试配置处理。提交结果未知的上游生成按原请求停止。已结束回合直接核验原会话记录，移除了跨账号分叉。工具结果按调用 ID 去重，无法确认的挂起回执不迁移。
- Chat 和 Responses 实时输出网页公开思考摘要。Messages 保留真实签名；调用详情显示上游、思考、正文及工具的首次到达时间。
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

部署后导入账号并创建网关 API 密钥。使用 `/v1/models` 返回的模型 ID，在 API 客户端验证普通生成、结构化工具结果回传和 SSE 结束事件。[部署验收步骤](docs/DEPLOY_RENDER.md#7-先验证入口再验证模型和工具闭环)

同一逻辑请求可沿用同一个 `Idempotency-Key`，新操作使用新键。显式键冲突或无法补发的重复请求返回 HTTP 422 和 `X-Native-Original-Request-ID`，可用时一并返回原生会话 ID。Claude Code 的自动回退按密钥、端点、转发器保留的会话头和请求内容匹配。普通纯文本回答完成后可以再次发送同样的问题。单进程保留运行中的请求，显式键、失败和待交付工具记录在结束后保留 15 分钟，涉及工具回执等其他完成状态的自动匹配窗口为 90 秒。

## 能力边界

- 客户端工具完整验证后逐个交付，大参数按 UTF-8 分片。同轮交付以单个调用为单位，`tool_choice` 接受 `auto`。独立 JSON 对象输出使用结构化工具和本地 schema 校验。服务端工具会继续读取同一条上游连接。
- 工具结果回传时允许新增工具、调整顺序与描述/缓存提示；新增定义在下一次上游 completion 生效。当前 completion 的 schema 和执行器保持原定义，删除或改变它们仍明确报错。新 completion 可替换或清空工具集合；省略 `tools` 继承保存的配置，显式 `[]` 清空。
- 直接搜索和基础抓取共用 Claude.ai 的原生浏览工具。程序化抓取及其他服务端工具由上游按版本和账号决定。混合请求在指定的上游 400 后可以保留浏览能力重试，并在日志列出省略的可选工具。
- `bash_*`、`text_editor_*`、`computer_*` 由客户端执行。MCP 由网关连接指定远程服务器执行；自由文本工具通过单字符串 JSON 参数桥接，没有语法约束保证。
- 原始调用 ID 自动定位待回传结果。普通追问可使用历史中最近的工具 ID，或带上响应头提供的 `X-Native-Session-ID`。关闭自动删会话后，从空闲回收或重启中恢复也会继续使用原网页会话。
- 网页指令通过会话文本传递。首轮发送一次 system，热会话沿用历史。冷恢复时调用方仍应提供原 system，网关按已保存的摘要检查已交付前缀，只转发需要补交的文本。缺少摘要的旧检查点沿用完整发送行为。旧工具历史无法恢复到原会话时返回 `native_session_lost`，Claude Code 收到 424，其他客户端收到 422。
- 工具结果的 ID、内容和显式 `is_error` 保持结构化。Claude Code 经 Chat Completions 在回执后追加独立用户消息时，网关先确认回执并停止原生成，再提交用户轮次。工具内部的文字、关联图片和独立系统提醒保留原有归属。仅在接入层省略错误标记时识别特定的客户端错误格式。
- 管理后台可用日志编号或完整 `req_` 请求 ID 查看详情。权限审查接口失败时不产生放行决定。凭据状态、操作权限和模型额度分开显示。公网入口可能早于内部生成时限中断长请求，参见 [Railway 公网时限](https://docs.railway.com/networking/public-networking/specs-and-limits)。
- 网页内置工具留在上游处理，调用与结果保留在诊断记录。来源明确标为 `first_party` 的调用由网页处理，客户端工具按注册的精确名称交付。
- 证据续接后若上游选中未注册的网页工具，网关会拦截交付。在确认原生成停止、最近一次调用和回执匹配、已发送正文一致且未记录该网页动作后，可在同一网页会话续接一次。成功时标记为 `same_conversation`。无法核实时保留暂停状态。再次请求若沿用旧失败，可按 `original_request_id` 找到首次中断。[22 条调用核对与验证](docs/ULTRACODE_2026-12-12_424.md)
- 每次 API 生成最多 20 分钟，待回执或暂停会话的空闲回收期限为 60 分钟，普通已完成会话为 5 分钟，上游也有独立等待期限。识别出的 Claude Code 结束工具在 45 秒无回执后由清理器停止生成。已完成回合释放生成名额。开启保留网页会话时，SQLite/Turso 保存续接位置和指令匹配信息。冷恢复时由客户端重新提供工具定义。主动 DELETE 会话会撤销续接绑定。
- 生成前的额度或容量限制返回 429 和 `Retry-After`。不可恢复的工具/额度/空输出续接返回 424，已开始的 SSE 发送错误事件，均保留原始原因和 `retryable:false`。Claude Code 自动降级请求沿用原终止状态；显式幂等键重提保持 422。
- 空 `max_tokens` 会尝试有证据的续接；已有部分答案的 `max_tokens` 保留截断语义。网页自身输出上限不会因客户端降低 `max_tokens` 而延长。
- 恢复时保留原图，每页最多 1 张，合计最多 32 张、解码后 8 MiB。去重后恢复文本最多 4 MiB。跨请求留存原请求最多 8 MiB，单轮最多 512 条回执，另有内容与参数字节上限。超限会明确暂停。接手账号读取恢复记录和图片会消耗额度，后台调用详情显示累计接收页数。
- 最后一页确认后，Chat 可直接显示候选公开摘要。涉及原文重叠或未闭合输出时等待校验，正文和可执行工具仍在验证后交付。没有原图指纹的旧记录仍可能因预览不符而暂停。
- 以下 FORK 变量保留旧名称以兼容现有部署。默认尝试最多 2 个候选。读取恢复记录时若明确遇到额度限制且尚未产生任务输出或交付操作，可逐个增加到最多 4 个。显式设置 `NATIVE_QUOTA_FORK_ATTEMPTS=1` 到 `4` 可指定固定上限。设置 `NATIVE_QUOTA_CONTEXT_RECOVERY=false` 可禁用证据续接，`NATIVE_QUOTA_FORK=false` 可禁用全部此类恢复。
- Token 数是本地估算；图片按尺寸或有界默认值计数，不把 Base64 当文本。未实现官方 API 的缓存、采样、输出长度等全部参数语义。真实上游模型、额度与网页协议由账号当前权限决定。
- `TOOL_MODE=legacy` 仅用于显式回归旧版功能，使用旧文本协议，不能当作原生调用验收。正常部署保持 `native`。

## 开发验证

```sh
go vet ./...
node --check web/app.js
CGO_ENABLED=0 go build ./cmd/server
```

历史验证记录见 [docs/VALIDATION.md](docs/VALIDATION.md)。上游参考和许可见 [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)。[原项目文档](docs/UPSTREAM_README.md)

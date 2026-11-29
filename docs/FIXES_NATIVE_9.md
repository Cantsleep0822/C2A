# native.9 调查与修改记录

版本 `v1.3.7-native.9`，2026-11-29。修改保留现有结构化原生通路：请求 `tools` → 上游 SSE `tool_use` → 客户端执行 → 同一上游会话 `/tool_result`。没有新增提示词封装工具定义、XML 工具解析或自动退回 legacy 模式。

## 本次故障的证据

调查读取了当时后台保留的 106 条调用记录中的失败详情、相关镜像历史、用户截图，以及用户授权的本机 Claude Code 会话 `2fd89452-1476-4a64-9892-01c760a30281`。日志中的用户/模型指令只作为调查材料。

- 后台 05:22:26 的 #1669 开始本次测试；#1670–1679 多轮成功。
- **首个中断是 #1680，05:23:05，HTTP 502 `native_protocol_error`：未注册 `tool_search`。** 网关把网页内部工具搜索当成未知客户端工具，随后关闭活动 completion。
- #1681–1688、#1696、#1706、#1709 是后续重试，返回 409 `native_session_lost`。最终 #1709 的请求 ID 与截图一致。本次链路不能归因于 Render 重启。
- 镜像历史显示 `tool_search` 已在上游成功执行，输入 `{"query":"exa web search","limit":3}`，返回两个 Exa 工具定义。后续 Exa、WebSearch、WebFetch、CronList、Bash 等显示等待客户端结果四分钟后超时，是网关已断开之后的连带结果。
- 本机 Claude Code 2.1.310 的请求结构从第一轮就已有两个 Exa 工具，共 31 个工具，没有声明客户端 `tool_search`。所以这次不是 native.8 所修复的“执行过程中新增工具”问题。
- 本机 Bash、Write、Read、Grep、Edit 等已有成功记录。网页 `view` 访问 `D:\Test` 或 `/d/Test` 失败，是云沙箱与本机文件系统不同；不能把这些路径访问失败当作客户端文件工具失效。

## 镜像 HTTP 错误的分类

| 记录 | 证据与处理 |
| --- | --- |
| `/edge-api/client-health/check` 401 | 当前网页代码明确使用 `credentials: omit`；网关却要求登录 Cookie。现提供不含账号数据的 200 JSON `{"announce":[]}`，表示没有网关发布的网页重载指令。 |
| `HEAD /` 401 | 首页只注册 GET，HEAD 落到镜像鉴权。已注册正确的无响应体 HEAD。 |
| `/api/frame/{types,frames,folders,artifacts}` 404 | 当前网页发送 `X-Frame-CP: go` 及其他 Frame 头；旧白名单全部丢弃。浏览器明确报 `frame type catalog 404 not from Frame: API not_found_error`。已保留路由头，具体账号上的恢复仍需部署后核验。 |
| 哈希 JS chunk 404 | 调查时同一文件在两个官方资产域均能下载。不能证明历史 404 都是域名迁移；增加一次官方 CDN 备用读取，只有匹配资源类型的 2xx 可使用，真实双重缺失继续 404。 |
| `/i18n/s/zh-Hant.json` 404 | 当前网页已有回退 `/i18n/<locale>.json` 的逻辑，说明新旧构建混用会发生此问题。代理实现同样的受限 GET/HEAD 回退，并补齐无歧义的六字符翻译键；不伪造翻译内容。 |
| completion 409 | 这是实际生成接口的冲突，不是静态资源。旧日志没有保存上游具体原因，可能涉及页面续接/重入，尚不能确定全部原因。已增加安全错误分类和只读查看入口，不重放生成、不改写为 200。 |
| `mirror_database_unavailable` 503 | 数据库读取失败，与无效凭据不同。明确瞬时 SELECT 失败最多重试两次；保留总超时与账号选择，不缓存失效凭据。 |
| 账号相关 429 | 上游额度或限流是真实限制，保留错误及退避提示。 |

`/api/claude_code/organizations/.../user_settings`、`ConversationService/StreamTimeline`、`/api/event_logging/v2/batch` 也出现过 404。这些接口的所有上游路由/权限原因尚未证实，未用空成功数据掩盖。新增请求头兼容、缓存策略与诊断有助于部署后进一步定位，不能宣称已保证整个私有镜像永不出现 4xx。

## 实现变更

1. 内部 `tool_search` 作为明确已观察到的网页工具继续在上游执行，结果按调用 ID 关联后继续消费同一 SSE。内部块保留在诊断数据中，从三个公开 API 的 JSON/SSE 中过滤。已注册的同名客户端工具优先；搜索结果不能注册未知执行器。
2. 接受 `tool_search_tool_regex_20251119`、`tool_search_tool_bm25_20251119` 及无日期别名，保持工具 schema、`defer_loading` 和结果块。搜索工具自身不能延迟加载。只是协议适配，不承诺任意网页账号都接受官方服务端工具版本。[官方工具搜索文档](https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool)
3. 内部工具进度不提前创建公开响应流，不计为首字；早期协议错误可保留正确 HTTP 状态。超过心跳间隔后已开始 SSE 的错误仍走 SSE 错误事件。
4. 永久协议/空响应/超时及不可恢复 409 增加 `x-should-retry:false`。活动流失败后保留五分钟错误记录，按 API 密钥隔离，最多 4096 项、每会话最多最近 128 个调用 ID；续接显示 `native_session_failed` 与原始错误类别，不重复执行工具、不恢复已关闭 TCP。
5. 镜像保留 Frame、`X-Expected-Account` 和原网页提供的设备证明头；不伪造签名或覆盖账号校验。公开 CDN 请求剔除账号/证明/登录信息。错误响应及 HTML 入口禁止缓存；新增官方资产域重写。
6. 镜像错误日志增加账号、会话、上游主机/状态与有限分类，如 `generation_already_in_progress`、`account_mismatch`、`not_found_error`。不保存原始错误 HTML、Cookie 或任意服务端错误消息。详细诊断由原“详细日志”设置控制，错误类别始终可见。
7. 调用详情新增“只读查看会话与工具详情”。管理员按该条日志保存的账号和会话发一个上游 GET，展示转义后的快照，不启动完整聊天网页、不提交 completion、不切换当前号池 Cookie。另保留完整镜像聊天链接。Cookie 导航鉴权仅开放给这个只读路由，管理写接口仍使用原 Bearer 鉴权。
8. Turso 账号查询、账号列表与密钥验证仅对网络瞬时错误、连接失效和明确 429/502/503/504 重试，100/200ms 退避，仍受原五秒及调用方取消约束。401/403、查询结构错误及写请求不重试。

## 验证

- `go test -race -p 1 ./... -count=1 -timeout=120s` 全通过。首次并行竞态构建遇到本机 GCC 链接器退出，串行重跑通过；不是隐去失败测试。
- 官方 Anthropic SDK + 本地 HTTP 网关 + 实际会话管理器：内部工具搜索 → 大段中文/转义 Write 参数 → 新发现 MCP 工具 → 结果回传 → 最终回答，JSON/SSE 均成功，completion 只打开一次。
- 三种 API 的内部工具过滤、早期错误 HTTP 状态、同名客户端优先、未知工具拒绝、原始调用 ID/工具结果和失败原因隔离/过期均有回归。
- 镜像测试覆盖 Frame/账号头、健康探测、静态资源访问边界、CDN 备用读取、HTML 假资源拒绝、翻译键冲突、错误状态保留、后台只读页鉴权/转义及固定日志账号。
- 真实 libSQL Go 驱动连接本地 Hrana 协议模拟服务：注入 SELECT 503 后账号与密钥读取恢复；测试取消、永久错误不重试、持久化和序列化。没有连接独立 Turso Cloud 测试库。
- `go vet ./...`、`node --check web/app.js`、原 Python 离线测试通过。Windows amd64 与 Linux amd64 使用 `CGO_ENABLED=0` 构建。
- 新 Windows 二进制在隔离 SQLite 启动：健康/就绪、HEAD 首页、客户端健康探测、版本记录、API 鉴权、只读页面 Cookie 鉴权、嵌入 JS 及能力说明检查通过。摘要保存在 `artifacts/startup-validation-native9.json`。

这些是本地代码及协议验证，不等同于新版本上线后的真实 Haiku xhigh 生成验收。线上调查使用的是 native.8。

## 其他独立问题与部署

Claude Code 的 auto-mode 分类器记录另有 HTTP 403：`CtoA: a web page, not an API reply: “Blocked”`，时间 10:22:56 UTC，模型路由 `ctoa/claude-haiku-5-5[1m]`。它不在本站当时保留的失败日志中，无法确定由 CtoA、外层代理还是上游哪层返回。此次没有伪造分类器允许结果、关闭权限检查或声称已修复该独立链路。[Claude Code auto mode](https://code.claude.com/docs/en/auto-mode)

工作区没有 Git 元数据，也没有可用 Render 部署连接；此次完成本地修改与构建，未推送、未部署。将 `artifacts/claude2api-v1.3.7-native.9-source.zip` 中的项目文件更新到现有部署仓库，再让 Render 重新构建。已有有效 Turso/账号凭据无需更换。当前修改无需新增数据库表或字段。

部署后确认后台版本为 `v1.3.7-native.9`，强制刷新镜像，再新建 Claude Code 会话验证 Bash/Write/Read/Edit → Exa/WebSearch → 结果续接。优先从只读入口检查工具记录。已断开或等待四分钟后超时的旧流无法继续。

可用原脚本 `python scripts/verify_native.py` 与 `--stream` 验证普通原生闭环；模型取实际 `/v1/models` 返回值。若仍出现镜像 completion 409，读取新日志中的账号、会话、`upstream_error`；若分类器仍出现 CtoA 403，则结合该代理的同时间日志定位。

Render 免费服务的空闲休眠、部署重启和网络断开仍会终止内存流，Turso 无法持久化 TCP 连接；账号额度和网页私有协议变化也不由本次修改消除。[Render 免费服务限制](https://render.com/docs/free)

交付前清理本次下载的公开网页分析文件、临时运行数据库/脚本/日志和测试进程；保留永久回归测试、源码包与构建产物。用户原有历史文件和线上调用记录不删除。

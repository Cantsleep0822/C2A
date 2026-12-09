# 本地验证记录

## v1.4.1 · 2026-12-10

- 模拟网页上游验收了 Anthropic Messages、OpenAI Chat Completions 和 OpenAI Responses 的网页搜索与客户端 Write。三种入口的 JSON 和 SSE 共 12 条路径通过，Write 回执只提交一次，续接沿用原上游生成。
- 检查了普通系统指令只发送一份、热会话去重、明确指定的搜索模式、标题任务、纯图片续接、SSE 多行与分块处理、超限请求的 HTTP 413，以及 SQLite 正常关闭时的调用日志与用量写入。临时回归工具通过了 `go test -race ./...`。
- 同一 3072 个正文增量的本机基准中，解析与累计耗时的三组中位数约从 35 ms 降到 5.2 ms，单次内存分配量从约 303 MiB 降到 3.3 MiB。该基准仅覆盖 Go 网关的流处理。
- `go vet`、Windows 和 Linux amd64 构建、双 Compose 配置及前端语法检查通过。Windows 进程用空的本地 SQLite 验证了版本、健康检查、鉴权、用量估算和空账号池响应。真实账号的模型质量、首字延迟和上游消耗待线上验证。

### Claude Code 工具回执 409

- 复核 2026-12-10 凌晨的全部 11 条后台记录。#7638 的标题生成返回 200，#7639 在 01:51:47 返回 `Write`。Claude Code 2.1.310 本地会话随后记录文件创建成功，再记录 `mcp_instructions_delta`。#7640–#7647 和 #7650 共九次回传同一结果，前两次走 SSE，后七次走 JSON，均因 `native_session_mismatch` 被网关拒绝。
- 回执前的请求消息保持一致，新增内容是回执末尾的 MCP 系统消息和更新后的 token 计数。旧代码将历史指令和新增指令拼到一起，再与已打开会话比较。镜像和只读上游快照均显示原始任务，快照中没有保存 Write 回执或最终答复。本地重开后保留了 Write 记录，并出现本地合成的 `No response requested.`。
- 修复后，网关先校验待回传工具 ID、活动工具和已有指令，再将新增系统文本放在最后一份回执的独立文本块中。上游确认回执后才登记新增文本，后续回执重复携带相同说明时去重。只有明确请求的档位变化会触发活动流的档位冲突。 [Anthropic 的会话中途系统消息格式](https://platform.claude.com/docs/en/build-with-claude/mid-conversation-system-messages)
- 临时回归在旧源码复现相同的 409。修复后的三个 API 入口和 JSON/SSE 接续通过，校验了真实旧指令改写、活动档位改动、结构化系统变更及重复提交。模拟 HTTP 网页上游确认了回执、图片、追加文本和下一轮提示词的内容。Windows/Linux 构建、Go 竞态及静态检查、前端语法检查通过。本次临时测试文件已清理，修复尚未接入实际部署验证。

`native.11` 的 Cloudflare Tunnel 进程、入口诊断、Windows/Linux 实际进程、竞态检测及构建验证见 [本次记录](FIXES_NATIVE_11.md)。

`native.10` 的上游显示增量、完整工具交付、停止生成和入口 WAF 调查见 [修复记录](FIXES_NATIVE_10.md)。

`native.9` 的线上日志/本机记录调查、内部工具搜索闭环、镜像兼容、只读会话、Turso 重试与构建验证见 [本次记录](FIXES_NATIVE_9.md)。

`native.8` 的真实历史会话调查、动态工具结果闭环、镜像选择及数据库恢复验证见 [本次记录](FIXES_NATIVE_8.md)。

`native.7` 的后台卡死浏览器复现、可选资源缺失降级、并发名额释放、数据库错误区分及实际服务验证见 [本次记录](FIXES_NATIVE_7.md)。

native.6 的工具结果尾随提醒、网页工具更新、镜像鉴权和错误来源验证见 [本次修复记录](FIXES_NATIVE_6.md)。

native.5 的镜像路由、上下文附件、网页沙箱与客户端工具混合流验证见 [本次修复记录](FIXES_NATIVE_5.md)。

native.4 的思考摘要 502 修复、实际解析器到官方 SDK 的回归、验证和清理范围见 [2026-11-29 修复记录](FIXES_2026-11-29.md)。

native.3（2026-11-28）的新增验证、清理范围与线上未验证项目见 [修复记录](FIXES_2026-11-28.md)。下文 native.2 是历史记录，不代表重新运行了其中所有部署检查。

版本：`v1.3.0-native.2`。日期：2026-11-28。native.2 已重新执行全量竞态测试、静态检查、双平台构建、Compose 配置校验与实际进程启动检查。重启持久化与原自定义工具脚本闭环的记录沿用 native.1。

这一版已完成实现及本地验证。没有使用真实 Claude 免费账号，没有连接 Turso Cloud，也没有部署到 Render。上游是否接受免费账号的自定义工具协议，需要部署后用真实账号验收。

## 已通过

| 检查 | 结果及范围 |
| --- | --- |
| `go test -race ./... -count=1 -timeout 120s` | 全部通过，Windows amd64、Go 1.27.0、GCC 竞态检测 |
| `go vet ./...` | 通过 |
| `CGO_ENABLED=0 go build` | Linux amd64 和 Windows amd64 构建通过，二进制位于 `dist/` |
| `node --check web/app.js` | 通过 |
| 两份 Docker Compose 的 `config --quiet` | 配置解析通过，均构建当前源码 |
| Go 格式检查 | 通过；当前目录没有 `.git`，不再将 Git diff 检查作为本版验证项 |
| Windows 二进制启动检查 | 健康检查、数据库就绪、后台鉴权、API 密钥创建及鉴权通过 |
| 启动后空账号池请求 | 明确返回 `503 native_accounts_busy` 和原生协议响应头 |
| 进程重启 | 本地 SQLite 的配置和 API 密钥正常保留；测试进程已停止 |
| 端到端验收脚本 | JSON 与 SSE 两条路径在本地模拟网关上通过；不代表真实账号测试 |
| native.2 启动检查 | 能力接口鉴权、四类工具定义进入账号池、不可迁移配置拒绝、自由文本桥接响应头通过；测试进程已停止 |
| 云端工具验收脚本离线测试 | 三类工具 × JSON/SSE 共 6 个成功路径，以及 8 个失败路径通过；仅模拟结果，不接触真实账号 |

## 原生协议自动测试

- 三种 API 的 JSON 和 SSE 输出、完整工具 schema 与原始调用 ID、工具参数增量。
- Anthropic 和 OpenAI Chat 官方 Go SDK 的流式解析与聚合。
- 真实本地 HTTP completion 连接保持打开，在单独的 `/tool_result` 请求后继续接收事件。
- 账号绑定、API 密钥隔离、逐次工具调用、后续普通消息续接。
- 重复或错误的结果 ID、过期、断流、客户端取消，以及连接阶段取消后的账号释放。
- 首次输出前的有限重试；工具结果续接失败后不换号重放，不退回文本模拟协议。
- 混合工具结果与新用户输入时返回错误；结果内部内容块和 `is_error` 保留。
- SSE 多行与网络分片，以及单事件和单轮输出大小限制。
- 云端搜索／代码执行完整结果、错误、引用、容器元数据；服务端调用不交给客户端重复执行。
- 服务端与客户端工具混合调用、`pause_turn` 续接及容器隔离。
- 网页搜索 `web_search_v0` 描述符与会话搜索开关；部署级工具覆盖不修改原始工具定义。
- 六类版本化工具定义、OpenAI 别名、自由文本桥接、不可迁移配置的显式拒绝。
- Anthropic 官方 SDK 的搜索服务端事件聚合；三种 API 的云端工具 JSON/SSE。

## MCP 自动测试

本地 HTTPS MCP 服务器验证 initialize、会话头、鉴权、tools/list、允许工具范围、tools/call、SSE 响应、错误标志及结果回传。测试确认 MCP 凭据不进入发给模型的 schema、远程工具只执行一次，并校验私有网络目标会被拒绝。没有连接任何真实第三方 MCP 服务。

## 数据库自动测试

本地 Hrana HTTP 测试服务器使用真实 SQLite 执行 SQL。测试通过实际 libSQL Go 驱动与生产使用的 GORM 初始化/迁移逻辑，验证建表、事务、账号 JSON 字段、日期、API 密钥及配置写入。

测试服务器只监听本机，用 HTTP 避免修改全局 TLS 客户端；生产入口仍要求 HTTPS/libSQL 地址，地址与令牌编码另有测试。此测试没有覆盖 Turso Cloud 的网络、令牌权限或服务限制。

## 尚未验证

- 真实 Claude 免费账号是否接受当前 `tools` / `tool_result` 网页协议及其限额。
- Render 的部署、容器运行与出口网络。本机 Docker 守护进程不可用；Compose 校验和 Linux 构建不能替代容器运行测试。
- 真实 Turso Cloud 的连通性和读写。可使用专用测试库显式运行 `RUN_LIVE_TURSO_TESTS=1`。
- 官方 API 全部语义：例如并行工具批次、强制工具选择、严格 schema、采样参数、缓存和计费 token 数。
- 抓取／代码执行的网页私有配置、动态过滤版本、官方 Files API、真实远程 MCP 服务及自由文本语法约束。已实现程度见 [NATIVE_TOOLS.md](NATIVE_TOOLS.md)。

部署及真实闭环测试步骤见 [DEPLOY_RENDER.md](DEPLOY_RENDER.md)。

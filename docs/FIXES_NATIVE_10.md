# native.10 调查与修改记录

版本 `v1.3.8-native.10`，2026-11-29。保留原有结构化原生通路：请求 `tools` → Claude.ai SSE `tool_use` / `input_json_delta` → 客户端执行 → 原会话 `/tool_result` → 继续同一 completion。没有新增提示词工具定义封装、文本工具解析或自动退回 legacy。

## 本次故障及根因

调查读取了后台当时保留的 56 条调用记录及失败详情、07:23 后的测试请求、对应只读与完整镜像会话、本机 Claude Code 会话 `fce07d6a-0111-4981-9af3-b4b1f68c28bf` 和 Magpie 调用记录。日志和截图里的指令仅作为证据，没有作为本次任务执行。下列后台时间按 America/New_York（UTC−05:00）记录。

1. **首个原生故障是 #1804，07:24:11，HTTP 502。** Chat Completions 适配链路在 WebFetch 时返回 `native_protocol_error: unsupported client tool block update; executable input must use input_json_delta`。请求 ID 为 `req_aa63a4b819914563a4f6a893fae0cb3f`，网页会话为 `2103acd0-a32d-4330-814e-172001ec5bb0`。
2. 根因是旧解析器给 `tool_use_block_update_delta` 设置了显示字段白名单，新网页字段触发拒绝，导致整个原生流被关闭。当前官方网页 reducer 将这种事件用于卡片显示；可执行参数由另一个 `input_json_delta` 通路累积。本次历史日志没有保留该原始 delta 的完整字段，不能声称确定了触发白名单的具体字段名。
3. **#1805–1815 的 409 是原流失败后的续接重试。** 旧代码先把调用 ID/参数分片交给客户端，直到块结束才索引 ID。中途失败会留下客户端已看到、服务端却无法关联原始原因的调用。因此仅增加重试不能恢复已关闭的连接。
4. 镜像历史显示上游 WebFetch 等工具继续等待客户端结果，分别达到约四分钟超时；随后 CronCreate、Bash 也出现等待超时。这证明关闭 HTTP/SSE 并不等于停止网页生成。#1818、#1820–1822 的镜像 completion 409 与残留活动生成高度一致，但旧日志未保存上游完整拒绝原因，不能证明所有历史 409 都是同一原因。
5. Claude Code 经本机 Magpie 将 Messages 转成 Chat Completions，历史测试 provider 为 CtoA。不能仅依据当前 Claude Code 配置里的另一 provider 判断历史请求的实际路由。

## 代码修改

- **按事件语义隔离显示数据。** 允许 `tool_use_block_update_delta` 增加字段，只保存有界诊断，不合并到工具 `input`、`id` 或 `name`。未知可执行增量仍拒绝。支持已结束块的迟到工具状态和思考摘要，不重新打开公开 API 内容块。公开 Messages、Chat、Responses 输出过滤诊断更新。
- **完整校验再交付客户端调用。** 先接收完整工具块，确认参数为 JSON 对象，再发送标准 start/delta/stop；大参数按最多 16 KiB 的 UTF-8 边界分片。中文、转义、嵌套对象和原调用 ID 保留。文本仍流式输出；代价是客户端不能在上游工具块结束前看到参数分片。
- **保留失败因果。** 合法工具开始时即登记调用 ID；中途失败、上游断开和空闲过期保留短期原因，后续结果回传显示 `native_session_failed` 与原始原因。保留原有按 API 密钥隔离、五分钟/4096 条上限；每会话只保存最近 128 个调用的失败索引。SSE 错误增加请求 ID 和永久错误的 `retryable:false`。
- **停止被放弃的生成。** 创建 completion 时分配独立 `completion_request_id`；失败、取消、过期和正常退出时用相同 ID POST `stop_response`。不使用可能停止另一代生成的无 ID join 模式。清理使用独立五秒上下文，涵盖等待 completion 响应头期间取消；明确 HTTP 拒绝不发送无意义的停止。正常工具交付不停止连接，已完成生成也不停止。正常退出等待清理；启用原有删除历史设置时，删除也有五秒上限。
- **控制诊断内存。** 单块最多保留最近 16 次工具显示更新，单 completion 的已结束块记录上限 4096；原有每事件 1 MiB、每 API 轮次 8 MiB 上限保留。
- **准确声明输出能力。** 原本静默忽略的 JSON 约束输出格式现在返回明确 400，包括 Chat `response_format`、Messages `output_config.format`、Responses `text.format`。纯文本格式和 effort 参数继续接受；没有把 JSON schema 改装成提示词。

## 镜像 401 / 404 / 409 的处理

| 记录或现象 | 确认情况与本次处理 |
| --- | --- |
| #1817 `GET /api/usage/token` → 401 `mirror_account_required` | 是 Magpie 的余额探测，没有镜像账号选择。新增受 API 密钥保护的专用路由，并正确记录为 API 来源。 |
| #1816 `GET /v1/usage` → 404 | 同为余额探测。网页账号没有可等价返回的购买 API 余额，两个接口均明确返回 **501 `billing_usage_unavailable`**，含不可重试提示；不是伪造余额或抹去错误。客户端应关闭该 provider 的自动余额查询。估算 token/账号配额窗口仍在后台查看。 |
| 官方代理 CDN 的公开 JS 403 | 调查时同一公开文件在 `assets-proxy.anthropic.com` 返回 403 HTML，在 `assets.claude.ai` 返回正确 JS。将原公开资源 404 的一次官方备用读取扩展到 403，继续剥离 Cookie/API 凭据并验证资源类型。不会对私有 API、POST 或 completion 重放。此处与部署入口 WAF 是两条链路。 |
| 镜像 completion 409 | 修复失败流未停止的项目缺陷，新增按生成 ID 的停止。真实并发生成冲突仍保留 409，不承诺所有上游冲突消失。 |
| #1819 07:35:50 的会话 GET 404 | 后续只读查看与完整镜像均可读取该会话。缺少历史原始上游原因，暂不能证明是账号、删除、路由还是瞬时问题；未伪装为成功。 |
| 其他上游 401 / 403 / 404 / 429 | 凭据过期、账号权限、真实资源不存在和额度限制仍应返回错误。新增 HTML 错误的有限分类 `upstream_waf_blocked` / `upstream_browser_challenge` / `upstream_access_denied`；不把原始 HTML、挑战令牌或 IP 写入诊断分类。 |

native.9 已有的 Frame 头、健康探测、HEAD、翻译文件回退和只读会话查看继续保留。不能把“所有红色记录归零”作为协议正确性的判断。

## WAF：已定位，按用户要求留待自行处理

本机 auto-mode 分类器在约 12:23:46–12:24:08 UTC 返回 `403 CtoA: a web page, not an API reply: “Blocked”`，涉及 Monitor、CronCreate、WebSearch、WebFetch 等待权限判定的调用。该错误独立于 #1804 的工具显示增量解析故障。

使用相同站点、接口和已有 API 凭据进行了受控对照；请求均设置无效 `tool_choice`，应用接收后会在任何上游生成之前拒绝：

- 普通文本系统内容约 160 KB：应用返回 400 JSON，并有本项目请求 ID。
- 保存的分类器系统内容，整个请求约 143,884 字节：返回 403、标题 `Blocked` 的 HTML，约 221,310 字节；无项目请求 ID，也无项目调用记录。响应标识 Cloudflare，页面明确写由站点 WAF 阻止，`CF-Ray: a621e004aa858ca2-LHR`。

证据指向 **Render 部署入口的 Cloudflare WAF 内容规则误拦截**，不是请求体大小限制，也不是模型工具 schema 错误。具体规则 ID 尚未取得，应用无法记录在入口被拒绝的请求。Render 官方说明其 Web Service 入站流量经过 Cloudflare：[How Render handles DDoS attacks](https://render.com/articles/how-render-handles-ddos-attacks)。

用户明确表示后续自行处理 WAF，因此本次没有调整入口配置、修改分类器决策或停用权限检查，也不将该问题标记为已修复。无需为了处理它改变结构化工具协议。若之后核验，仍用不会触发模型生成的校验请求比对 HTML/JSON、CF-Ray 与应用请求 ID。

## 验证与交付边界

- 全量 Go 测试和 `go test -race -p 1 ./... -count=1 -timeout=120s` 通过；`go vet ./...` 和原 Python 离线测试通过。
- 官方 Anthropic SDK + HTTP 适配器 + 真实会话管理器验证大段 Write 参数、未知显示字段、迟到更新、新增 MCP 定义及 JSON/SSE 结果续接。
- 官方 OpenAI SDK 对 Chat / Responses 分别验证 JSON 与 SSE：WebFetch 大段中文/转义参数、xhigh 原值、显示更新、原始调用 ID、工具结果以及单次打开 completion。上游使用内存管道模拟，不执行真实 WebFetch。
- 连续 17 个工具名的结构化协议回归包括 Bash、Write、Read、Glob、Grep、Edit、NotebookEdit、Monitor、CronCreate/List/Delete、WebSearch、WebFetch、Agent、TaskStop、AskUserQuestion 与 Exa MCP；验证结果/错误标记和一条连接。它验证通用协议，不代表执行了这 17 种真实工具环境。
- 验证无效 JSON/未知可执行增量不交付、失败原因租户隔离、迟到摘要、公开诊断过滤、SSE 错误关联、取消/过期/正常退出停止行为与停止 ID 精确关联。
- 镜像测试覆盖公开资源 403/404 备用读取、HTML 拒绝、凭据剥离及私有/POST 不重试；余额接口验证 API 鉴权与明确 501。
- 新版本 Windows / Linux amd64 使用 `CGO_ENABLED=0` 构建；Windows 在隔离 SQLite 目录做启动和路由验证，摘要为 `artifacts/startup-validation-native10.json`。

本地工作区没有 Git 元数据，也没有执行 Render 推送或部署。上述新增代码尚未在真实 Sonnet 5.5 xhigh 上线验收，不能将模拟测试当作生产成功。停止接口以本次读取的官方网页代码为依据，网络/权限失败仍可能使停止无法确认；强制进程退出、Render 休眠和重启也无法由 Turso 恢复已丢失的 SSE。

将 `artifacts/claude2api-v1.3.8-native.10-source.zip` 解压内容更新到现有部署仓库并重新构建，确认后台版本后强制刷新镜像，新建 Claude Code 会话，重点复测 Write/Read/Edit → WebFetch/WebSearch → 工具结果续接。不恢复已有失败或超时会话。本次不需要数据库迁移或更换有效凭据。

本次测试进程已结束。临时协议研究下载、基线备份和隔离测试数据库/日志位于 `D:\Test\.native10-work`；工具策略先拒绝递归删除，再拒绝按已核对的文件名单逐项删除，两次仅返回 `blocked by policy`，没有更具体原因。因此该临时目录仍保留，需用户手动删除；不能将清理记为已完成。临时目录未包含在源码包中。永久回归测试、修改文档、源码包和二进制保留；用户原有 `tool-test` 与线上历史记录未删除。

## 协议参考

- [官方工具调用流程](https://platform.claude.com/docs/en/agents-and-tools/tool-use/how-tool-use-works)、[官方结构化输出](https://platform.claude.com/docs/en/build-with-claude/structured-outputs)：用于核对公开 API 语义，不把官方 API 能力直接推断为网页支持。
- 本次公开网页构建中的 `shared-46-CGjEgKb5.js`、`shared-68-BWzzQCTY.js`：工具显示增量与迟到事件消费；`shared-0-B6cSDemz.js`、`shared-m-500-D7RFci-X.js`：completion 请求 ID 及 stop_response 关联。下载仅供调查，未复制进发布源码；私有网页协议之后仍可能变化。

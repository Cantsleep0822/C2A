# native.19 原生额度续接实现与验收

日期：2026-12-01。版本：`v1.3.17-native.19`。

这版实现了可以部署验证的服务端原生分叉路径。它使用已有免费账号池，没有付费 API/OAuth 后端，也没有把历史拼进 prompt、summary、`context.txt`、`hidden_context` 或虚构的“继续”消息。**跨账号授权和待决工具复制仍未通过真实 Claude.ai 账号验证，不能声称已经实现无限额度下的无损连续思考。**

## 实际流程

### 已完成回合，下一次生成遇到额度限制

1. 保持已有普通请求路径。只有调度器已知原账号限额，或上游明确拒绝本次生成为 `upstream_rate_limited`，才启动迁移。
2. 从原账号读取真实会话树，按已知父消息向根追溯完整分支。确认末尾是已完成的助手消息。
3. 选择支持原模型、未限额、不在冷却且有并发名额的账号。保留同一个逻辑 session 和 API 密钥归属。
4. 用目标账号自己的 cookie 和组织请求：

   ```text
   POST /claudeai-rpc/anthropic.bard.api.v1alpha.ConversationService/PerformAction
   action: continueBranchAsNewChat {sourceConversationId, throughMessageId}
   header.conversationId: 新候选 UUID
   ```

5. HTTP 200 仅视为已接受。检查该 mutation 的 `applied` 确认；必要时从 `StreamTimeline` 等待匹配的 `sessionId/version`。读连接因 cadence 结束时重连，不重复 PerformAction。
6. 有界读取目标完整会话，等待异步复制完成。比较消息数量、父子分支、角色、正文、thinking、signature、redacted 数据、工具 ID/参数/结果、附件引用、设置和 project。JSON 比较保留大整数，未知消息/内容字段也比较。只允许顶层路由和显示元数据变化。
7. 用原模型、真正的新用户消息和原生 tools 打开候选 completion。读取并回放 SSE 前导事件，只有收到有效 `message_start` 才正式切换。不存在把整段旧历史作为新 user 消息发送的路径。
8. 失败恢复原检查点、释放候选名额；原会话保护优先于自动删会话配置。目标创建状态不确定时不抢跑删除，候选账号和会话 ID 写入服务日志供管理员定位。

### 工具结果尚未被上游接收

该路径处理明确的 `/tool_result` 429 拒绝，或读连接因额度关闭但客户端尚未交回结果的情况。原回合和工具必须仍能被服务器证明为待决状态；读取会话树缺少该未完成回合时就不能通过验证。

- `StreamTimeline` 必须提供完整快照，状态为 `STATUS_WAITING_FOR_INPUT`，模型与原模型一致。
- 真实 elicitation 必须包含相同工具 ID、工具名和完整原始 JSON 参数；不按工具名或近似参数猜测匹配。
- 工具块若已有 `resultJson`，即使另一个投影仍声称 pending，也拒绝再次提交。
- 分叉后必须通过完整历史检查，并在目标验证相同 pending 状态；提交前再核对源状态未推进。
- 只发送真实的 `respondToElicitation`（必要时）和 `submitClientToolResult`。结果保留内容类型及 `isError`，等待对应 mutation ack；一旦尝试提交，确认不明时不向第二个候选继续提交。
- 附着目标的现存 Timeline，按 ID 合并原生内容更新、重连快照和文本增量。thinking 等到原始签名到齐后输出，新工具参数验证完成后才交付给原调用客户端执行。重连不重跑工具、不重发结果。2026-12-02 修订将换绑推迟到目标确实产生新正文或完整的新工具，成功日志推迟到首个续接回合返回。 [本次修订与验收](NATIVE_CONTINUATION_2026-12-02.md)
- 当前实现每次恢复一个已交付客户端工具。托管 MCP 已执行后的中途故障、额外用户 followup、容器/未完成服务器工具、未知结构化 Timeline 输出不做猜测迁移。

**若原 `/tool_result` 已成功返回，而后生成因额度终止，本版不重新提交回执。** 成功提交是比可能滞后的 pending 快照更强的证据。没有经过验证的“从已消费结果继续”服务器操作时，继续返回带原始 cause 的不可重试 422，并保留现场。这一情况很可能仍覆盖此前的部分 ultracode 报错。

## 保真与能力边界

| 状态 | 本版处理 |
| --- | --- |
| 原生历史角色、消息顺序、正文和未知内容字段 | 服务端复制后严格比较，不文字重建 |
| 空 thinking、signature、redacted 数据 | 保留并比较实际可见字段，不造签名、不删思考后再试 |
| 工具参数与结果 | 保留结构，核对真实 ID；本地工具不为迁移重新执行 |
| 消息 UUID | 允许服务端重新分配，通过完整父子链位置对应 |
| 文件/附件 UUID 重映射 | 尚无文件字节或内容哈希验证；发生时拒绝迁移，不凭文件名判等 |
| 服务器隐藏上下文、完整内部思考、KV/prompt cache | 无公开完整导出/验证能力，无法宣称原样保留 |
| 已升级的网页会话 | 原生分叉或旧 completion 兼容性不足时明确失败 |
| 跨账号读取/分叉权限 | 由 Claude.ai 决定，可能拒绝；不修改 actor、源组织或分享权限 |
| 跨进程活动工具流恢复 | 不承诺；恢复记录是证据，不是自动执行队列 |

跨账号 private RPC 返回拒绝时，网关无法凭自身修改制造服务端迁移权限。没有成功证据就保留失败状态，不能用网页上显示了相似内容替代验证。

## 性能与资源上限

- 成功普通调用没有新增上游历史读取、能力探测或数据库写入。原有会话检查点保存仍按原逻辑进行。
- 保留当前入站 JSON 的引用，最多 4 MiB；超出记录 omitted。只保留当前 completion 的实际回执，最多 128 条/估算 4 MiB；大回执采用原对象引用，成功结束后释放。
- 本机基准（Windows amd64、Go 1.27、Core Ultra 7 255HX）：256 KiB 字符串回执保留约 **6.266 ns/op、0 B/op、0 allocs/op**；账号额度内存查询约 **54.35 ns/op**。这是微基准，不是端到端延迟保证；嵌套对象需要遍历计量。
- 默认一次迁移总预算 8000 ms，包含账号读取、分叉、确认、验证和候选建立连接。最多 2 个候选；同一管理器同时最多 2 个迁移，超出快速返回原配额错误。
- 失败缓存按源账号、会话和模型/待决模式区分，5 分钟内避免重复探测，最多 1024 项。
- 接管后的流不受这 8 秒预算限制，沿用每轮 20 分钟/工具空闲 60 分钟。迁移期和活动流的取消上下文独立，已测试不会在 8 秒后错误断流。
- HTTP 树及 Connect 帧有 16 MiB 上限；SSE 前导 1 MiB；Timeline 内容数量和保留字节有界。复制范围超过限制会失败，不截断后宣称成功。
- 已开始的生成或工具阶段因额度失败时，保存证据的数据库等待上限为 2 秒。原检查点认领和还原仍受已有的 5 秒数据库超时约束。

环境变量（默认启用，无需新增才能测试）：

```dotenv
NATIVE_QUOTA_FORK=true
NATIVE_QUOTA_FORK_TIMEOUT_MS=8000
NATIVE_QUOTA_FORK_ATTEMPTS=2
```

超时有效范围 250–30000 ms；候选数 1–3。关闭时设 `NATIVE_QUOTA_FORK=false` 并重启。配置在管理器初始化时读取。普通模型调用不会为了此功能购买额度或调用收费 API。

## 恢复证据与诊断

数据库新增 `native_recoveries`，完成位置新增 `ProtectedAfterQuota` 字段，启动自动迁移。额度失败现场保留到期时间 24 小时，最多 64 条，每条序列化后最多 16 MiB；容量达到上限时淘汰较旧记录。每小时和启动时清理过期记录，读取已过期记录返回 404。原网页会话单独保留，不随证据 TTL 自动删除。

管理员 Bearer 凭据可调用：

```text
GET /api/native/recoveries/{X-Native-Session-ID}
```

返回原账号/会话/父消息、实际回执、待决工具信息、部分已观察输出块及 `original_request_base64`。该字段保存本次 API 入站 JSON 字节，包含历史时也保持原始字节；它不含 HTTP 鉴权头，不会发送给模型。内容可能包括用户自己的工具密钥或其他私密输出，因此只允许管理员 Bearer 访问，设置 `Cache-Control: no-store`，不放进普通日志列表。

超过上限会记录 omitted/truncated 或保存失败。恢复记录仅提供观察到的状态。`delivery=unknown_verify_upstream_before_resubmit` 表示回执接收状态需要上游证据，`delivery=accepted` 表示上游已确认接收。记录使用 `automatically_replayable=false`。

日志关键字：

- `verified server-side branch fork`：完成分支验证并确认新生成开始。
- `verified pending tool fork`：待决状态验证及真实结果确认完成。
- `source retained after unavailable native fork` / `pending tool fork unavailable`：包含原因、尝试数和耗时；原错误保留 `native_fork_attempts/native_fork_elapsed_ms`。
- `fork candidate not committed`：供管理员定位未接管的候选网页会话。

常见原因包括 `native_fork_permission`、`native_fork_unsupported`、`native_fork_mutation_rejected`、`native_fork_incomplete`、`native_fork_state_mismatch`、`native_fork_pending_unavailable`、`native_fork_receipt_consumed`。这些是网关的分类，不把任意上游错误文本、cookie 或用户内容写进诊断。

## 部署测试建议

部署后先保留网页会话，进行普通对话及真实工具回合；确认一般请求耗时、原工具 ID 和结果都维持正常。随后让原账号真实遇到 quota，观察是“新回合生成前拒绝”“回执被明确拒绝”还是“回执已接收后额度终止”。三者不能混为同一种恢复状态。

如分叉被权限拒绝，保存 `native_fork_*` 原因和候选会话日志；如能创建目标但校验失败，比较源/目标真实消息树及 Timeline。不要仅凭 HTTP 200 判断成功。成功路径还要验证新产生的额度归属于 B、模型未变、签名/工具结果完整、文件确实可用、工具外部动作没有重复。

## 协议依据

私有接口字段和异步行为参考以下固定版本，程序独立实现 JSON/Connect 传输，不执行这些项目代码：

- [Claude-QoL bard-rework](https://github.com/lugia19/Claude-QoL/blob/21cf582029557c8e41bc1b10d41e473f61386a76/docs/bard-rework.md)：服务端分叉、异步复制、工具等待和新版流轮换实验。
- [claude-ext-common bard-schema](https://github.com/lugia19/claude-ext-common/blob/b5aae4c5685b318e8883d49f49467ede479c558a/net/bard-schema.js)：PerformAction、mutation ack、Timeline、client tool result 字段。

上述证据不证明免费 A→B 授权或隐藏状态无损转移。本版本的跨账号成功路径通过本地假上游测试；未消耗真实账号额度做线上验证，仍需部署测试。

## 海陆地图复测和同版本补修

12 月 1 日，调用 `#2513` 的 Sonnet 首轮在生成约 998.30 秒后以网页 `usage_limit` 结束。镜像只保存用户消息和包含 162 条公开思考摘要的助手消息，未产生正文或工具调用。复测命中了进行中的首轮生成，缺少已完成的助手检查点和待确认的工具回执。现有分叉路径的触发条件在此轮未成立，后台也没有候选账号开始接管的记录。

网关在 2.27 秒送出第一段公开摘要，Magpie 在 5.37 秒记录第一段 reasoning。Claude Code 日志把 162 条摘要保存成一个思考块，记录 `thinkingDurationMs=995725`。后两次请求分别沿用原思考显示选项、去掉该选项，均在网关被短路，调用 `#2514`、`#2515` 的原请求 ID 都指向 `#2513`。当时 Magpie 把流内额度错误转换为通用流错误，终端最终显示第二条重提的 422。

同版本补修在发出终止事件前登记原请求的额度结果，自动重提返回 424，附原请求 ID、原始额度原因和已知恢复时间。去重识别同一流式请求降级成非流式的情况。使用 Claude Code 2.1.310、Magpie 0.1.3929 和本地替代上游复现后，Chat Completions 与 Messages 路径均只启动一次上游生成，各拦住一次客户端重提。后台的原请求详情分别显示调用结果 `429` 与传输状态 `HTTP 200`，重提记录显示「重复提交已拦截」。

管理后台的「调用日志」在请求仍进行时显示计时与网页摘要更新。详细日志开关控制最新摘要正文是否显示，计时和更新次数独立记录。思考块计时以网关收到块起止事件为准，未闭合的块在请求结束时停止计时。Messages 依旧使用上游签名语义，Claude Code 的终端渲染由其本身决定。公开摘要与 API 原生思考的差异参见 [Claude API 流式文档](https://platform.claude.com/docs/en/build-with-claude/streaming)。

本次补修通过整包测试、适配层竞态测试、静态检查和 Windows/Linux amd64 构建。本机 Chrome 验证摘要在进行中刷新、思考计时超过 10 分钟、结束后更新最近的调用日志，以及无权限凭据无法读取进度。已有 SQLite 调用记录在新增计时字段后仍可读取。新源码包用于部署后的线上复验。

## 本地验证

已通过全量 `go test ./...`、`go test -race ./... -count=1 -timeout 120s`、`go vet ./...` 和 Python 的 2 项已有校验；Windows amd64 与 Linux amd64 的 `CGO_ENABLED=0 go build -trimpath` 均通过。覆盖严格分支比较、部分复制、Connect 确认与轮换、原账号配额排除、迁移后长工具生命周期、负缓存、截止时间、源检查点保护、原始大整数/回执、管理员权限、真实工具结果只提交一次、Timeline 文本不重复及后续普通回合回到原传输。

隔离 Windows 启动检查确认 `/healthz`、`/readyz`、版本和原生能力接口正常；恢复接口未鉴权为 401，管理员访问不存在记录为 404；SQLite 自动建立恢复表及保护字段。测试服务器使用临时数据库和临时管理员凭据，已停止，不连接生产账号池。

Docker 守护进程在本机未运行，无法执行 CI 中的容器 build/run 检查。原生分叉测试在同版本流式修复后再运行，当前工作树与发布包随后清理了测试文件。[同版本变更记录](../CHANGELOG.md)

## 限额错误补修

2026-12-01，未发布。

- `#2513` 对应 `during_generation`。检测到已开始的生成被额度终止时，在已有恢复证据开关下保留原网页会话、有界的入站请求和已观测输出，证据保留 24 小时。该产物是部分记录，网关终止此轮并阻止原请求自动重提。
- `#2528` 对应 `after_tool_result_accepted`。正常提交或已有待决工具续接收到上游确认后，标记该回执已接收。终止响应保留原始上游原因，恢复记录保留真实工具回执并标记 `delivery=accepted`。工具提交结果仍待确认时使用 `tool_result_unconfirmed`，工具尚待返回时使用 `awaiting_tool_result`。
- 去重层统一识别直接和嵌套的 `upstream_rate_limited`。自动重提响应携带原请求 ID、`cause`、`quota_phase` 和已知的 `quota_retry_at`。该时间用于账号调度，并继续对旧请求标记 `retryable=false`。已开始的回合在发出 HTTP 或 SSE 终止响应前登记结果，避免正在重提的客户端读到旧状态。
- 原生分叉依赖目标账号的上游授权和可接续的检查点。这两个场景使用保留的现场做诊断，已开始的生成和已消费的工具回执都需要上游提供对应的续跑操作。
- 本地验证覆盖上述两类用例、等待回执、回执提交未确认以及生成前的额度拒绝。模拟客户端在 HTTP 或 SSE 终止错误写出时立即重提，确认响应保留根因且上游只调用一次。Chat Completions、Messages 和 Responses 的流错误字段已核对。全量 `go test`、`go vet` 及适配层和服务层竞态测试通过，临时测试文件已清理。

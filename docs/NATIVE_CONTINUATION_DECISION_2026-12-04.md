# Claude 429 换号续接的验收与现状

**硬性验收要求是 Claude.ai 账号 A 遇到额度 429 后，由同一个 `claude2api` 号池中的另一 Claude.ai 账号 B 接手原请求。** B 需获得上游明确的续接授权，继承原会话或其原生分支的状态，实际产生后续输出，并保留已消费工具回执的状态。此前的约束继续适用，包括使用原 Claude 模型、保留原生历史和工具状态、无需付费官方 API。

**当前状态为未达标。** `#2548` 的原账号已接收 `Write` 回执，随后以 `usage_limit` 终止生成。该场景需要上游授予目标账号接续已消费工具回执后的运行能力。Claude 官方的个人账号导出不提供账号间导入或迁移，定向分享只给接收者只读访问。现有分叉路径对此场景缺少可验证的授权及成功续接证据。 [数据导出与迁移](https://support.claude.com/en/articles/9450526-export-your-claude-data) [定向分享](https://support.claude.com/en/articles/16762496-share-a-chat-with-specific-people) [12 月 1 日研究](../CLAUDE_NATIVE_CONTINUATION_RESEARCH_2026-12-01.md) [12 月 2 日复测与修订](NATIVE_CONTINUATION_2026-12-02.md)

## 近期公开能力核查

| 路径 | 能保留的内容与适用条件 |
| --- | --- |
| Claude.ai 分享和数据导出 | 公开链接与定向邀请展示只读快照。导出说明明确写明个人账号之间不支持导入或迁移，导出也不包含原始上传文件。这个限制直接否定了以分享或导出作为独立个人账号接管会话的入口。 [公开分享](https://support.claude.com/en/articles/16762437-public-links-for-shared-chats) [定向分享](https://support.claude.com/en/articles/16762496-share-a-chat-with-specific-people) [数据导出与迁移](https://support.claude.com/en/articles/9450526-export-your-claude-data) |
| 个人账号迁入组织、共享项目 | 同邮箱可以在合资格的 Team 或 Enterprise 环境中做一次组织迁移。部分聊天和附件能移动，Claude Code 云会话与云 Cowork 任务明确不随迁，迁移会关闭个人账号。共享项目的访问和共享聊天的快照权限另行控制。 [组织迁移范围](https://support.claude.com/en/articles/9267400-move-your-personal-claude-account-to-a-team-or-enterprise-organization) [项目分享](https://support.claude.com/en/articles/9519189-manage-project-visibility-and-sharing) |
| 原账号的额度恢复 | 已获发合适额度重置的账号可从 Claude 网页、桌面或移动端恢复该额度，额度同样适用于该账号的 Claude Code。发放有资格条件，已查到的 Fable 5.2 发放要求符合付费资格。普通 Free 账号按自己的额度窗口等待。重置改变账号能否发起后续请求，已有生成是否存活仍需单独核验。 [额度重置](https://support.claude.com/en/articles/17007452-what-is-a-limit-reset) [Fable 额度重置资格](https://support.claude.com/en/articles/17506494-claude-fable-5-2-launch-offers) |
| Claude Code 本地 `--resume` 和 SDK 分支 | 本地 JSONL 包含消息、工具调用和结果。`--resume` 重新打开同一客户端会话，SDK 分支则复制 transcript 并分配新 ID。官方迁移文档还说明，更换后端后如果上游拒绝早先的思考签名，客户端可丢弃早期思考块再试。客户端续聊与上游运行状态是两项独立的证据。 [Claude Code 会话](https://code.claude.com/docs/en/how-claude-code-works) [SDK 分支实现说明](https://platform.claude.com/cookbook/claude-agent-sdk-05-building-a-session-browser) [CLI 迁移状态说明](https://support.claude.com/en/articles/18466061-move-claude-code-cli-users) |
| Claude Code Remote Control 和 `--teleport` | Remote Control 让另一个界面连接仍在原机运行的本地进程，工作目录和执行器可继续留在原机。它要求合资格的 Claude.ai 订阅登录，官方明确排除使用自定义 API 地址的网关配置。`--teleport` 针对 Claude Code 云会话生成一份本地副本，如果云端做过上下文压缩，早期原消息不会一起复制。 [Remote Control 前提](https://code.claude.com/docs/en/remote-control#requirements) [云会话与 Teleport](https://code.claude.com/docs/en/claude-code-on-the-web) |
| Agent Client Protocol 与 `claude-agent-acp` | `session/load` 将历史作为结构化事件送给界面。v1 有可选的 `session/resume` 用于客户端重接。该开源适配器使用 Claude Agent SDK，v2 预览提供读取会话、分支及新输入的幂等键。其自定义外部 Claude Code 可执行文件在有关 MCP 或会话设置路径上要求至少 2.1.328。本机核对为 2.1.310，这些资料可用于设计，不是对本机兼容性的实测。 [ACP 会话规范](https://agentclientprotocol.com/protocol/v1/session-setup) [适配器源码与版本要求](https://github.com/agentclientprotocol/claude-agent-acp/blob/main/README.md) |
| 提供方明确支持的运行暂停 | Claude Managed Agents 有正式的会话预算暂停，发生在下一次模型请求前，调整既有会话预算可恢复运行。Messages API 也为 `pause_turn` 定义了继续流程。它们作用于各自 API 创建的会话或回合。当前的 Claude.ai 网页 `usage_limit` 终止缺少对应的公开恢复契约。 [Managed Agents 预算行为](https://platform.claude.com/docs/en/managed-agents/session-observability) [Managed Agents 恢复操作](https://platform.claude.com/docs/en/managed-agents/session-operations) [Messages `pause_turn`](https://platform.claude.com/docs/en/agents-and-tools/tool-use/server-tools) |

聊天搜索、记忆和自动上下文压缩为后续推理提供语境，参与推理的内容可能只是检索结果或摘要。跨账号续接仍需要上游证明目标获得原运行或原生分支的继续权限，并验证思考、工具调用和真实回执等状态是否完整保留。 [聊天搜索和记忆](https://support.claude.com/en/articles/11817273-use-claude-s-chat-search-and-memory-to-build-on-previous-context) [自动上下文管理](https://support.claude.com/en/articles/11647753-how-do-usage-and-length-limits-work)

## 同账号路径的保全能力

| 当前状态 | 继续的前提与动作 |
| --- | --- |
| 下游展示连接断开，原网关运行和上游流仍在线 | 在支持重接的客户端上，按原租户和逻辑会话只读附着；按事件序号补读，历史工具事件只展示，工具执行权仍属原执行器。明确取消应结束运行。当前兼容 API 会在写入失败时取消请求，独立的附着入口需要明确实现和适配客户端。 |
| 上游连接断开，生成结果未知 | 查询同一个原会话或运行在受支持的状态接口中是否仍存在，只有获得仍存活且允许接入的证据才重连。重新打开生成属于新操作，未知结果时保留现场。 |
| 下一轮确认被拒、生成从未开始，且上一轮有已完成检查点 | 保留原账号、组织、模型、会话和已确认父消息。额度恢复后，凭原会话提交仍未执行的新用户轮次一次。历史由服务端原生保存，网关只取客户端请求末尾的当轮输入，不倒退到更早的工具前。 |
| 客户端工具已执行，上游仍明确等待同一个未接收的回执 | 在原运行依然存在并提供授权提交能力时，用记录中的真实回执完成待决调用。执行、提交尝试和上游确认分别记账。提交结果未知时先核对。 |
| 上游已接收回执，原运行仍活跃 | 观察同一个运行的继续输出。回执和工具都保持已消费状态。 |
| 上游以 `usage_limit` 明确终止了生成 | 保全原会话、已观察的结构化内容及实际回执，将该次运行标为终止。额度恢复后只有上游认可的后续原生轮次才可从原会话开始。缺少已完成检查点或恢复入口时，保留终止记录。 |

### 原会话保全参考

1. **把保全能力从分叉开关解耦。** 现有 `NativeContinuation` 已记原账号、组织、会话、模型和父消息，并对已完成检查点作单次认领；恢复拒绝携带工具回执的冷启动请求。当前限额取证仍依赖分叉开关，默认自动删除配置还会阻止部分检查点保存或恢复。为选中的原会话记录独立保留策略，停止使用分叉也能保全安全的恢复边界。 [检查点字段与认领](../internal/repository/native_continuation.go#L11) [已完成轮次恢复](../internal/service/native_continuation.go#L13) [取证的分叉依赖](../internal/service/native_recovery.go#L85)
2. **持久化工具消费状态。** 以租户、逻辑会话、原会话、原工具调用 ID 记录已执行、回执内容及尝试和确认状态。Claude Code 的 `PostToolUse` 可记录执行结果，原上游确认由网关独立记账。`StopFailure` 可记录终止，但在本项目应核对错误体的 `cause` 和 `quota_phase`，因为外层可能是 422 或 424。现有 24 小时、最多 64 条的记录适合取证，跨额度窗口或重启的最小检查点和回执状态需要独立保留。真实副作用已经发生但客户端来不及记录时，按文件实际状态或外部系统的幂等键核对。v2.1.328 新增一个能阻止无交互恢复自动运行被 hook 推迟的工具的开关，它适用于这类待执行调用。已执行工具的防重仍取决于原调用 ID 与真实回执。 [Claude Code hooks](https://code.claude.com/docs/en/hooks#posttooluse) [StopFailure](https://code.claude.com/docs/en/hooks#stopfailure) [v2.1.328 发行说明](https://github.com/anthropics/claude-code/releases/tag/v2.1.328) [取证保留](../internal/repository/native_recovery.go#L25) [去重错误](../internal/adapter/native_admission.go#L159)
3. **仅对仍存活的运行提供重接。** 可在现有网关内让一次上游运行拥有独立、有限的寿命，客户端只读连接按事件序号补读。记录事件是否已交付给原执行器；读端重接不能触发新的工具命令或原请求提交。上游已终止、执行器去向不明或权限失效时结束附着。2026-07-28 的 MCP 传输规范移除了通用 SSE 续读机制；需要恢复单个长工具时，可由明确支持 Tasks 的自有工具服务保留任务 ID 和结果。 [当前流取消行为](../internal/adapter/native_response.go#L223) [ACP 会话读取](https://agentclientprotocol.com/protocol/v1/session-setup) [MCP Go SDK 兼容说明](https://go.sdk.modelcontextprotocol.io/protocol/#resumability-and-redelivery) [MCP Tasks 扩展](https://tasks.extensions.modelcontextprotocol.io/specification/draft/tasks)
4. **用上游稳定检查点提交下一轮。** 让客户端会话与网关会话保持有鉴权、可校验的关联。经过转发后如果无法匹配原会话 ID 或可信工具历史，先报告恢复定位失败，维持原记录。定位后再以同一身份、组织和模型核验最新父消息、工具是否已消费及入站幂等键。额度解除只触发已明确未执行的新轮次，原 `tool_result` 和原始取证请求保持不可重放。保留观察到的思考块和签名字节，上游未导出的状态及远端容器寿命仍由它管理。 [原账号与组织检查](../internal/service/native_transport.go#L270) [只提取当轮新增输入](../internal/adapter/native_request.go#L258) [终止状态保护](../internal/service/native_failure.go#L26)

### 原会话保全的验证方式

- 下游断开重接前后，原模型请求发起次数为 1，原逻辑会话和上游运行 ID 一致，事件只在界面补读。同一个工具 ID 的执行次数和上游已接收次数各至多 1。
- 未开始的显式额度拒绝在额度解除前发起次数为 0，解除后已确认未执行的新输入至多发起一次。校验实际发送内容只包含当轮输入和相应原生字段，历史仍由原会话提供。
- `#2513` 的在途首轮和 `#2548` 的已消费 `Write` 都应保留原记录。`#2549` 的同一请求重提保持终止拦截。两例都要求新发起次数为 0、已执行工具重跑次数为 0。 [已有测试记录](FIXES_NATIVE_19.md#海陆地图复测和同版本补修) [429 分阶段复盘](NATIVE_CONTINUATION_2026-12-02.md#429-的覆盖范围)
- 候选授权、容量恢复、响应正文和首个完成回合以各自的真实证据记录。如果未来上游公开支持跨身份续接，必须同时验证目标有权延续、使用的是同一运行或服务端明确授权的继承运行、工具回执不会被再消费。当前这条能力未获验证。

当前真实案例证明了原账号会话留存、回执已接收和重提拦截。实现强制换号接续仍取决于目标账号实际取得上游授权，并通过首轮限额及已接收工具回执后限额两类验证。

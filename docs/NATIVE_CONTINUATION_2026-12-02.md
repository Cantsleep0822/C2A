# 429 会话恢复边界与待决工具接续修订

复核日期为 2026-12-02。前次研究已梳理 `claude2api` 项目、网页会话分叉与既有历史导入。此次补查重点是调用中断时的检查点、免订阅推理后端与工具副作用恢复。 [前次研究](../CLAUDE_NATIVE_CONTINUATION_RESEARCH_2026-12-01.md)

## 429 的覆盖范围

**网关可以为各类 429 保存状态和给出后续处理，无法保证每种 429 都原生续跑。** 完整续跑依赖上游仍保有该次生成的检查点，并向该恢复方授予继续执行的能力。已结束的流中可能存在未导出的思考、推理缓存、服务器工具或容器状态。读取或复制可见分支也不足以取得这些状态。Claude 的公开分享和定向分享提供只读快照。 [公开分享](https://support.claude.com/en/articles/16762437-public-links-for-shared-chats) [定向分享](https://support.claude.com/en/articles/16762496-share-a-chat-with-specific-people) [Claude 思考块与签名](https://platform.claude.com/docs/en/build-with-claude/thinking)

| 限额出现的时点 | 能可靠保留的状态 | 处理 |
| --- | --- | --- |
| 本地容量拦截或确认请求尚未被上游接收 | 规范化前的请求、身份和已有检查点 | 等待可用容量或额度。只有确认未产生新副作用时才能重新发起。 |
| 已向上游发起，接收状态未知 | 请求标识和实际观测到的事件 | 先核实接收状态。超时或缺少首字不能证明上游未接收。 |
| 新一轮明确被拒绝，已有完整历史检查点 | 最近一次已完成的上游回合 | 从上游明确授权的稳定边界继续。检查点也可用于等待原账号恢复后的后续回合。 |
| 生成途中终止，尚无工具回执 | 已收到的正文、公开思考摘要、结构化块与附件 | 记录部分输出。原生续跑需要上游提供该生成的恢复能力。 |
| 单个客户端工具已交付，回执尚未提交或明确未收 | 工具 ID、输入及真实执行结果 | 仅当上游仍确认该工具处于待决且具有接续授权时才接续。使用已保存的真实结果，回执提交受去重保护。 |
| 回执提交结果未知 | 原始回执及提交尝试记录 | 暂停并核对。重新建立连接或更换候选不能确认此前有没有接收。 |
| 已接收回执，随后生成终止 | 已消费的真实回执、最后的输出和原会话 | 保存证据并阻止重提。后续任务从已确认状态开始，原回合的继续执行依赖上游能力。 |

此前 `#2513` 在首轮生成了约 16 分 38 秒后终止，缺少完整的助手检查点。`#2548` 的上游快照已保存 `Write` 回执，随后以 `usage_limit` 结束，`#2549` 拦截了同一个请求的重提。这两个常见断点均不满足现有服务端分叉条件，不能计入分叉成功。 [旧版复测记录](FIXES_NATIVE_19.md#海陆地图复测和同版本补修)

## 新资料与能保留的状态

| 来源 | 可用能力及边界 |
| --- | --- |
| Claude Code 官方会话 | 本地 JSONL 记录消息、工具调用和回执，`--resume` 可恢复客户端会话。官方文件检查点对本地编辑有用，外部数据库、API 和部署的副作用需单独核对。 [会话与检查点](https://code.claude.com/docs/en/how-claude-code-works) |
| `simonw/claude-code-transcripts` | 从用户授权的本地 JSONL 生成可审计记录。会话导出提供了可观测历史，服务端在途运行仍由原后端管理。 [项目源码](https://github.com/simonw/claude-code-transcripts) |
| Ollama | 本机模型可接收 Anthropic Messages 形状的消息、流和工具结果。部分工具选择选项、延迟工具与托管网页搜索有兼容性限制。 [兼容能力](https://docs.ollama.com/api/anthropic-compatibility) [项目集成](https://github.com/ollama/ollama/blob/main/docs/integrations/claude-code.mdx) |
| vLLM | 自托管模型可通过 Messages 接口供 Claude Code 使用。Anthropic 托管的网页搜索等服务端工具需要另行适配，实际能力取决于运行的模型和配置。 [集成文档](https://docs.vllm.ai/en/latest/serving/integrations/claude_code/) |
| `llama.cpp` | 自托管端支持 Messages 接口。自己部署的服务器还能保存和恢复其 prompt cache slot。这项能力适用于自己的推理缓存，Claude.ai 的缓存与在途状态由 Claude.ai 持有。 [服务端文档](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md) |
| LangGraph、Temporal | LangGraph 的检查点保存已完成任务的输出。Temporal 的重试模型要求用稳定的幂等键保护外部副作用。两者都说明了任务状态与外部执行回执需要分别记录。 [LangGraph 检查点](https://github.com/langchain-ai/langgraph/tree/main/libs/checkpoint) [Temporal Activity](https://docs.temporal.io/activity-definition) |

## 最接近的免订阅实现

对于已经开始的 Claude 会话，优先保留身份、原会话和本地客户端记录，等待原账号恢复后仅在可验证的边界继续。对于必须不中断工作的长任务，从第一轮就使用自托管的 Messages 后端，并在本地持久化每轮进度。这样可以把原有角色和内容块、工具调用 ID 与参数、真实回执、已写文件及可访问附件按结构交给兼容后端，保留已完成的任务工作。此路径不需要购买 Claude API 用量。 [Claude Code 会话记录](https://code.claude.com/docs/en/how-claude-code-works) [自托管 Messages 集成](https://docs.vllm.ai/en/latest/serving/integrations/claude_code/)

1. 网关在接受请求时记录原始消息和事件，另保存用于恢复的结构化检查点。附件在有读取权限时保存原字节、哈希和引用关系。原始签名按字节留档，新后端只接收它明确支持的内容。Claude 专有的思考签名、未导出的推理状态和远端容器仍留在其来源。 [Claude 思考块与签名](https://platform.claude.com/docs/en/build-with-claude/thinking)
2. 工具执行器以租户、逻辑会话和工具调用 ID 标识一次执行。执行结果先持久化，再提交回执。执行完成和模型已收回执分别记录。出现不确定状态时，用外部系统的幂等键或可核对记录确认结果后再推进。仅凭新 ID 或相同参数无法确定两次调用是否对应同一外部副作用。 [LangGraph 检查点](https://github.com/langchain-ai/langgraph/tree/main/libs/checkpoint) [Temporal Activity](https://docs.temporal.io/activity-definition)
3. 新后端从最后一个完整的消息或工具边界继续。用角色、顺序、原始参数、工具 ID 对应、真实回执和文件哈希做验收。既有模型、服务端工具和未完成的生成是不同的依赖，恢复时应记录具体可用范围。 [Ollama 兼容能力](https://docs.ollama.com/api/anthropic-compatibility) [vLLM Claude Code 集成](https://docs.vllm.ai/en/latest/serving/integrations/claude_code/)

## 本次源码改动与验证

- 删除收到候选回执确认后立即换绑和提前记成功的行为。提交后先在现有探测预算内观察目标，只有收到非空新正文或完整、已声明、未交付过的客户端工具，才替换原绑定。最多暂存 512 个事件或 1 MiB，确认后把前缀按原顺序交给既有读取器一次。元数据、仅有思考、空终止、失配或回执确认无法单独触发换绑。探测预算用尽时仍归属原会话。 [候选输出校验](../internal/service/native_fork_pending_stream.go) [换绑逻辑](../internal/service/native_fork_pending_manager.go)
- 新流首个回合成功返回正文或新工具时才记 `verified pending tool fork`。首段正文之后若发生 429 或传输失败，该回合仍按失败处理。新流确认后沿用独立的活动流寿命，探测计时结束不会关闭它。 [成功记录位置](../internal/service/native_fork_pending_manager.go)
- 候选回执一旦尝试提交，读取失败、超时、取消或提交结果不明均保留终止保护。释放候选资源，保留已尝试提交回执的候选会话作为证据。恢复记录可按 `candidate_tool_result` 单独记录候选身份及 `accepted` 或 `unconfirmed`，保留源会话归属和真实回执，`automatically_replayable` 仍为 `false`。 [恢复记录](../internal/service/native_recovery.go)
- 临时离线回归覆盖 17 个场景，包括用尽额度、断流、空终止、无输出超时、取消、助手身份失配、只有元数据或思考、重复工具 ID、无效工具、正常新工具及候选回执落库。验证了原工具回执已接收时不会探测候选，目标收到回执后不会再提交给第二个候选，合法的新工具只交付一次。通过了 `go test -race`（临时覆盖测试）、`go vet ./...` 及 Windows、Linux amd64 构建。测试使用合成流和临时 SQLite，测试文件和覆盖配置已删除。

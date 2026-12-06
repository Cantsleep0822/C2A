# 429 跨账号接续研究 · 2026-12-04

验收以 Claude.ai 账号 A 遇到额度 429 后，由同一个 `claude2api` 号池中的另一 Claude.ai 账号 B 接手原请求并产生后续有效输出为准。目标是接续同一服务端运行或上游原生授权的继承运行，尽量保存全部原生状态，免付费 API，已执行的工具不得重跑。当前实现没有覆盖全部阶段。最难覆盖的是 `usage_limit` 已结束生成，以及服务器已接收工具回执后才耗尽额度。已有记录和本次离线重现均未观察到这两种情况下同池账号 B 接手。 [号池加载](../internal/service/native_session.go#L148) [真实调用和待决工具修复](NATIVE_CONTINUATION_2026-12-02.md)

## v1.3.17 的覆盖范围

| A 遇到 429 时 | 可以继承的状态与当前行为 |
| --- | --- |
| 新会话尚未开始生成 | 尚无需要迁移的上游状态。网关在重试条件满足且有可用账号时可换号开始。 |
| 上一轮已有稳定检查点，当轮尚未开始 | 网关会尝试验证目标原生分支和历史，确认生成后切换绑定。能否成功取决于 B 能否得到该分支的上游授权。 |
| 真正的待决工具还在等待同一回执 | 仅在回执尚未提交或被明确拒收、两端待决状态可验证时尝试。B 使用已有回执推进，且必须提供新输出。 |
| 生成中途终止，或回执已被接收后终止 | 已确认的检查点或浏览器快照可以保存用于调查。现行代码在该阶段没有可验证的目标运行可以接管。 |
| 回执提交结果待确认 | 已发生的外部副作用和上游是否已经消费回执要分别核对。当前保留证据并拦截重放。 |

`#2548` 的 Write 回执已被原账号接收，随后 `usage_limit` 终止了生成。`#2549` 是客户端对同一回执的重提，网关在选择账号之前拦截。将该案例加入离线集成回归后，仍得到上游 429 根因、`after_tool_result_accepted` 和候选探测次数 0。它复现了缺口，不能作为跨账号成功证据。 [阶段和错误处理](../internal/service/native_session.go#L661) [重提拦截](../internal/adapter/native_admission.go#L159)

## 新资料与验证

### Claude Agent SDK 的原始记录往返

`SessionStore` 可以直接保存客户端写出的结构化 JSONL。公开 Python SDK 的 `import_session_to_store()` 按原顺序把每条 JSON 传给存储，支持附带子代理记录。恢复端加载存储记录，重新写成本地 JSONL，再由调用方启动 Claude Code 子进程。存储与推理身份分开，恢复入口使用调用方自己的配置和授权。SDK 的本地 fork 则重新分配会话和消息 UUID，适合客户端分支。 [官方存储文档](https://code.claude.com/docs/en/agent-sdk/session-storage.md) [导入源码](https://github.com/anthropics/claude-agent-sdk-python/blob/6a1d71ee3c28fb5d01bd4a8fe5e6fdcf41ba4981/src/claude_agent_sdk/_internal/session_import.py#L29) [恢复源码](https://github.com/anthropics/claude-agent-sdk-python/blob/6a1d71ee3c28fb5d01bd4a8fe5e6fdcf41ba4981/src/claude_agent_sdk/_internal/session_resume.py#L130) [本地分支源码](https://github.com/anthropics/claude-agent-sdk-python/blob/6a1d71ee3c28fb5d01bd4a8fe5e6fdcf41ba4981/src/claude_agent_sdk/_internal/session_mutations.py#L240)

实测选用上述源码提交中的本地导入与写回函数，使用内存存储处理本次海陆地图的 Claude Code JSONL。57 条记录经 12 个批次往返后，解析结果逐条相等。Bash 的调用和成功回执在源文件第 29、30 行，Write 在第 43、45 行，调用参数、回执内容与对应 ID 均保留。源文件中的 2 个思考块没有非空签名，导入后仍然如此。试验只执行存储函数，没有启动推理子进程或调用工具。该结果验证了客户端状态的可搬运范围。 [导入时的逐条写入](https://github.com/anthropics/claude-agent-sdk-python/blob/6a1d71ee3c28fb5d01bd4a8fe5e6fdcf41ba4981/src/claude_agent_sdk/_internal/session_import.py#L121) [恢复时的 JSONL 写入](https://github.com/anthropics/claude-agent-sdk-python/blob/6a1d71ee3c28fb5d01bd4a8fe5e6fdcf41ba4981/src/claude_agent_sdk/_internal/session_resume.py#L315)

### 本机 Claude Code 换身份的回环实测

使用本机 Claude Code 2.1.310 和合成会话，请求仅发给回环假服务器。A 和 B 使用独立配置目录和不同测试凭据。假服务器在 A 的首次请求中返回一个 `Read`，第二次收到真实的本地工具回执后返回 429，Claude Code 以错误结束。只把 JSONL 复制到 B 的配置目录，再用 `--resume` 发送简短的继续指令。B 的首个请求携带与 A 完全相同的 `tool_use` 对应关系和结构化 `tool_result`，回执内容没有复制进文字提示，B 收到了测试回复。A 发了两个模型请求，B 发了一个，Read 总共执行一次。该试验验证了当前客户端版本的请求结构和工具行为，真实 Claude.ai 授权与签名接收需独立验证。 [Claude Code 恢复参数](https://code.claude.com/docs/en/cli-reference) [本地会话与恢复行为](https://code.claude.com/docs/en/how-claude-code-works)

### 服务端接续边界

Claude Code 新版会话分享可以展示思考、工具调用和结果，链接的访问权限用于查看。云端 `--teleport` 要求使用原账号，`--fork-session` 不支持云会话。官方还说明切换后端时，旧思考签名若被拒绝，Claude Code 可能丢弃早期思考块后继续。因此，能展示完整记录、能加载本地记录和能以 B 的身份继续原服务端运行需要分别验收。已查到的公开接口没有提供网页 `usage_limit` 后把该运行委托给另一身份的能力。 [Claude Code 会话分享](https://code.claude.com/docs/en/share-sessions.md) [Claude Code 云会话](https://code.claude.com/docs/en/claude-code-on-the-web) [签名与后端迁移](https://support.claude.com/en/articles/18466061-move-claude-code-cli-users)

### 其他实现与费用条件

| 路径 | 能做到的部分与条件 |
| --- | --- |
| Claude Code 客户端复原 | 独立登录的 Claude Code 可以尝试用同一工作目录和结构化本地记录继续任务。登录资格取决于 Claude Code 的订阅或 Console 权益。本机假后端试验验证了客户端能发出原回执。项目实际接续仍须由网关选中同池 B 并取得上游授权。 [订阅内使用 Claude Code](https://support.claude.com/en/articles/11145838-use-claude-code-with-your-pro-max-or-ultra-plan) [Claude Code 资格](https://support.claude.com/en/articles/14554922-claude-code-user-faq) [第三方凭据使用范围](https://code.claude.com/docs/en/legal-and-compliance) |
| Puter 的免费用量 | `puter.ai.chat()` 的公开接口支持结构化工具调用和按原 ID 配对的结果，模型目录有 Claude Sonnet 5.5。该服务使用独立 Puter 账号的额度，Anthropic 兼容 HTTP 入口要求付费方案。公开文档将推理附加数据限定在原模型和原提供方。 [模型目录](https://developer.puter.com/ai/anthropic/claude-sonnet-5-5/) [工具回执](https://docs.puter.com/recipes/let-ai-use-your-apps-functions/) [推理数据与请求格式](https://docs.puter.com/AI/chat/) [免费与兼容端点限制](https://docs.puter.com/rate-limits-and-quotas/) |
| OpenCode | 开源 CLI 提供自身会话的 JSON 导入、导出和已登录集成的账号切换。可参考它把会话存储与账号选择分开的设计。命令文档只覆盖 OpenCode 自身会话格式，未给出承接 Claude.ai 网页运行的接口。 [OpenCode CLI 源文档](https://github.com/anomalyco/opencode/blob/dev/services/site/src/docs/content/cli/commands.mdx) |

## 客户端结构化恢复试验

回环试验在两个隔离配置间搬运客户端记录，沿用原工作目录和工具执行器。已有的 `tool_use` 和 `tool_result` 仍以结构化历史提交。对 `#2548` 的真实验收，网关必须从同一个 `claude2api` 号池选中 B，由上游确认 B 获得原运行或其原生分支的继续权限，再观察后续输出。Write 的回执应保留，工具实际执行次数应为 1。

工具在调用前应获取作用域内稳定的逻辑操作 ID，执行器以该 ID 保存副作用和真实回执。执行成功、回执已尝试提交、上游确认接收分别记录。对于任意 Bash 或外部写入，单凭工具名、参数或供应商重分配的 ID 无法判断两条命令的副作用是否相同。需要工具支持幂等操作或能核对实际状态。确认不到的旧操作不得自动再执行。

## 网关防重改动

同一待决接续中的客户端和网关托管工具现在按名称及结构化 JSON 参数留有界指纹。候选提交已有回执后，首个工具及后续完整工具都在交付或执行前校验。原工具即使用新 ID 重发，只要工具名和参数对象相同，就会被拦截。对象键顺序和空白不影响匹配，数字字面表示保留。超过记录容量时停止该待决换号路径。普通同账号工具调用仍可以重复执行，新的独立完成轮次从空记录开始。该改动核对的是当前这次 completion 中已交付的工具，任意语义等价操作的防重仍取决于执行器。 [有界指纹](../internal/service/native_fork_tool_history.go) [换绑前检查](../internal/service/native_fork_pending_stream.go#L103) [换绑后的交付检查](../internal/service/native_session.go#L1204)

离线回归及竞态检测覆盖候选换绑前重发 Write、先出正文再重发 Bash、合法新工具后再次重发、网关托管工具阻断、正常同账号重复调用、参数键序、数字精度和有界历史。待决工具用假后端验证切换成功与失败，并确认重提已接收的回执不产生新的上游调用。另有一项复现 `#2548` 对应的回执接收后 429 缺口。临时测试、回环配置与日志、JSONL 往返副本均已清理。本次未部署或启动真实账号流量。

## 自动切换验证

在真实 `POST /v1/messages` 处理器中注入本地假上游，支持携带结构化工具回执的请求。已发正文后耗尽额度时，处理器发出 HTTP 200 内的 SSE `error`，其中逻辑状态为 422，`cause` 为 `upstream_rate_limited` / 429，阶段为 `after_tool_result_accepted`。同一会话把请求改为非流式重提时，处理器返回 424，保留 429 根因、阶段和原请求 ID。假上游调用数保持为 1。该回归通过 `go test -race`。 [Messages 入口](../internal/adapter/anthropic_messages.go#L33) [流内错误字段](../internal/adapter/native_response.go#L783) [重提拦截](../internal/adapter/native_admission.go#L159)

Claude Code 2.1.310 的回环实测对照了这两种错误。CLI 最终结果和实测 `StopFailure` hook 都未保留 `cause` 或 `quota_phase`，两例的 hook 类型均为 `unknown`。A 和 B 的请求均发送同一个 `X-Claude-Code-Session-ID`。自动切换原型使用网关原始响应中的结构化额度根因和会话 ID，等待 A 结束后，才把 JSONL 导入 B 的独立配置并以 `--resume` 继续。带其他根因的 424 没有启动 B。 [Claude Code StopFailure](https://code.claude.com/docs/en/hooks#stopfailure)

两种额度错误都自动进入了模拟 B。B 继续携带 A 的原工具回执，SSE 例中还携带 A 在错误前已经发送的正文。让 B 刻意用新 ID 请求相同的 `Read` 时，客户端 `PreToolUse` 在执行前拒绝，B 收到结构化错误回执，随后能发出参数不同的 `Read` 并完成回复。实际 `PostToolUse` 记录只包含 A 的原调用和 B 的新调用，重复执行数为 0。该验证覆盖同名同参的重发。任意命令的语义等价仍需要执行器核对真实副作用。 [Claude Code PreToolUse](https://code.claude.com/docs/en/hooks#pretooluse) [Claude Code PostToolUse](https://code.claude.com/docs/en/hooks#posttooluse)

## 同型号的授权及免费资格

真实 Claude Code 日志中，工具回执前的 5 条助手记录标注 `cta/claude-sonnet-5-5`。Anthropic 对 Sonnet 5.5 的 `preserved thinking` 指定了账号边界。原账号或正式关联的账号才能使用该模型之前的思考块，迁到其他账号时 API 可以返回正常答案，同时丢弃这些块。Bedrock 还明确会丢弃由 Claude.ai 或 Claude Code 应用签发的这类块。官方 `input_transformations` 可以报告 `organization_binding_mismatch` 或 `end_user_binding_mismatch`，在流式 Bedrock 响应中从 `message_start` 读取。B 的成功输出与原思考是否参与推理需要分别核验。项目中的真实记录原本也缺失非空思考签名。 [Anthropic 账号绑定](https://platform.claude.com/docs/en/build-with-claude/preserved-thinking#accounts-and-cloud-platforms) [Anthropic 丢弃诊断](https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/fix-bound-to-a-different-conversation) [Bedrock 绑定及输入变换](https://docs.aws.amazon.com/bedrock/latest/userguide/claude-messages-thinking-block-binding.html)

| 路径 | 本轮核查结果 |
| --- | --- |
| Vercel AI Gateway | Anthropic Messages 入口和 Sonnet 5.5 均存在。公开模型目录中该型号的 `availableToFreeTier` 值为 `false`。定价页的每月 $5 仅适用于有免费资格的型号，不能把模型页面显示的通用额度说明当作该型号的免费授权。 [当前定价](https://vercel.com/docs/ai-gateway/pricing) [免费资格筛选](https://vercel.com/ai-gateway/models?freeTier=true) [型号目录](https://vercel.com/ai-gateway/models/anthropic/claude-sonnet-5.5) |
| Copilot、Antigravity | Copilot 的 Sonnet 5.5 发布说明列出付费计划。Antigravity 的型号说明也把 Sonnet 5.5 列在付费 Pro 等适用范围内。Google Cloud 的通用试用额度排除以托管 API 提供的第三方生成模型。 [Copilot 型号发布](https://github.blog/changelog/2026-09-28-claude-sonnet-5-5-in-github-copilot/) [Antigravity 型号](https://antigravity.google/docs/overview?app=antigravity) [Google Cloud 试用范围](https://docs.cloud.google.com/free/docs/free-cloud-features) |
| AWS Bedrock | 可通过 Anthropic Messages 入口请求同型号。AWS 的型号卡将其标为 Marketplace 计费，通用 AWS 推广额度默认排除 Marketplace，除非 AWS 另行授权。 [型号与计费](https://docs.aws.amazon.com/bedrock/latest/userguide/model-card-anthropic-claude-sonnet-5-5.html) [额度条款](https://aws.amazon.com/awscredits/) |
| Puter | 独立的 Puter 账号可使用公开 SDK 提供的免费额度，兼容 Messages HTTP 端点要求付费。SDK 默认可在 Sonnet 5.5 拒答时改用 Sonnet 5，`refusalFallback: false` 可关闭此行为。 [SDK 型号](https://developer.puter.com/ai/anthropic/claude-sonnet-5-5/) [回退控制](https://docs.puter.com/AI/chat/) [兼容端点费用](https://docs.puter.com/rate-limits-and-quotas/) |

回环验证了自动触发、客户端会话搬运和既有动作拦截。实际验收要求网关在服务端 429 后选中同池账号 B，并验证 B 取得接续权限和产生后续输出。`#2548` 在已消费回执后终止，网关没有发起号池内候选尝试。官方 Linked Billing 是 Claude API 账单关联机制，要求参与方具有合格的 API 账单。回环配置、测试脚本、日志与 Go overlay 均已清理。 [官方 Linked Billing 资格](https://platform.claude.com/docs/en/manage-claude/oauth-apps/linked-billing)

## 冷恢复后的工具防重

数据库检查点恢复时，只把最近的客户端工具 ID 和服务端工具 ID 加回内存索引。候选在复制分支后如果重发更早的 ID，旧校验可能无法识别。现在从已经核验一致的原生分支中提取调用 ID 和回执引用，只保留本分支内可识别的结构化工具 ID。普通输出交付前和待决候选首个工具确认前均进行检查。换号后的待决轮次仍沿用已有的同名同参校验。独立新轮次里，合法的新工具 ID 可以使用以前的参数。 [历史 ID 提取](../internal/service/native_fork_tool_history.go) [快照核验](../internal/service/native_fork_snapshot.go) [输出交付](../internal/service/native_session.go)

稳定分叉原先收到有效 `message_start` 就会记成功。现在成功日志在网关实际收到有效正文或工具输出，且首个回合通过校验之后记录。离线回归覆盖冷恢复后重发已执行的旧 ID、仅有回执引用的旧 ID、分支外 ID 不误伤、同参的新 ID、待决候选换绑前阻断，以及候选发出 `message_start` 后再次遇到 429 时不记成功。普通回归和竞态检测使用临时 Go overlay。 [候选连接](../internal/service/native_fork.go) [回合与成功日志](../internal/service/native_session.go)

此前把外部服务也作为换号候选，扩大了用户设定的号池范围。Puter 的公开试用只提交了合成短句，随后打开登录或创建免费账号的窗口。项目账号、API 密钥和真实会话没有发给 Puter。该试用只反映 Puter 的登录门槛。项目实际的 `#2548` 缺口发生在同池候选选择之前。 [Puter 公开试用](https://developer.puter.com/ai/anthropic/claude-sonnet-5-5/) [网关回执后失败分支](../internal/service/native_session.go#L665)

## 生成前 SSE 限额的同池续接

2026-12-05 的离线复现确认，已有稳定检查点时，如果 A 返回 HTTP 200，首个业务事件是额度错误，旧代码直接返回 429，候选选择次数为零。现在网关读取流开头，识别生成前的明确额度错误或 `usage_limit` 终止。在当前请求没有提交工具回执时，网关保留原检查点，使用已有的原生分支校验从同池选择 B。B 若同样在生成开始前明确耗尽额度，网关在配置的尝试上限内选择下一账号。A 返回的额度时间仍记在 A 名下。 [开流检查](../internal/service/native_fork_stream.go) [同池入口](../internal/service/native_session.go#L862)

临时回归覆盖 A 到 B、B 也限额时接续到 C、普通正文流、非额度错误和已经发出 `message_start` 后的额度错误。普通流逐字节交给原有解析器，底层读错误保留。另用可选的同池 B 复现 `#2548` 对应的阶段，A 已接收 `Write` 回执后才终止，回执提交和工具交付各一次，候选尝试仍为零。该次回归使用本地假后端，没有连接生产数据库或验证真实账号授权。临时 Go overlay 已清理。

上述修复覆盖上一轮已完成且新一轮尚未生成的边界。真实 `#2548` 的上游原生接续仍需同池 B 获得对已终止运行或其原生分支的继续权限，并实际产生输出。Claude.ai 目前公开的定向共享只会向收件人提供只读快照。 [Claude.ai 定向共享](https://support.claude.com/en/articles/16762496-share-a-chat-with-specific-people)

## 回执接收证据跨重启保留

`#2548` 对应的是先收到工具回执、后以 `usage_limit` 终止的情况。一次运行可能在额度耗尽前完成多个工具，也可能先在 A 提交、再由取得待决分支授权的同池 B 接收。恢复档案现在在每条真实回执上分别保留提交账号、原生会话 ID 和送达状态。`not_submitted` 表示已持有回执且尚未发送，`unconfirmed` 表示提交未得到确认，`accepted` 表示该账号的提交返回成功。同一回执的 `source_delivery` 和 `candidate_delivery` 分别记录两端。原回执字段及档案格式可继续读取，恢复档案仍不可自动重放。 [档案生成](../internal/service/native_recovery.go) [候选确认](../internal/service/native_fork_pending_manager.go)

离线回归使用模拟的同池账号和独立 SQLite，关闭数据库并重开后核对三种情况。A 已接收 Bash 和 Write 后触发额度终止，A 只确认接收 Bash 且 Write 提交结果未知，以及 A 的 Write 提交结果未知、经待决分支确认后由 B 接收真实 Write 回执。三种情况下重提均未再次递交已执行的工具，也未新增回执提交。回归通过竞态检测，临时 Go overlay 和测试数据库已清理。

共享项目可以授权成员使用项目的内容和指令，项目中的聊天默认对创建者私有，单独共享聊天也只提供查看权限。真实 `#2548` 仍缺少同池 B 获得原运行或其原生分支接续授权并产出后续输出的证据。 [Claude.ai 项目权限](https://support.claude.com/en/articles/9519189-manage-project-visibility-and-sharing) [Claude.ai 定向共享](https://support.claude.com/en/articles/16762496-share-a-chat-with-specific-people)

## 生成前的限额终止和同池换号

此前的流开头检查漏掉了 `message_delta` 携带 `usage_limit`、随后由 `message_stop` 确认终止的写法。有稳定检查点时，A 以这种顺序报告限额会直接返回错误。候选 B 以这种顺序报告限额则会被标记为生成状态无法核实，停止继续选号。现在只有在生成开始前看到配套的 `message_stop` 或明确限额错误，且事件不携带容器或已输出 token 等生成状态，才把这种序列识别为明确的生成前拒绝。A、B 各自的额度状态归到实际发出错误的账号，下一候选仍走原生分支验证。 [流开头检查](../internal/service/native_fork_stream.go)

全新会话确认在生成前被限额时，即使 `retry_count=0` 也会尝试另一个符合模型和额度条件的同池账号。此时直接把原请求的当前轮送给候选，无需复制已存在的历史。额度拒绝使用 `retry_count`、`NATIVE_QUOTA_FORK_ATTEMPTS` 和 1 中的较大值作为重试上限。普通连接错误和过载继续使用 `retry_count`。存在生成、待决工具或已提交回执的会话沿用各自的续接条件。 [同池重试入口](../internal/service/native_session.go)

离线竞态回归通过 14 项，覆盖稳定检查点和全新会话两条路径的 A 到 B、B 限额后到 C，以及结束原因矛盾、缺少终止确认、返回容器、已输出 token、已收到 `message_start` 等情形。另重新运行 3 项回执和 SQLite 重开回归，确认已执行的 Bash 与 Write 不会再次交付或追加回执。临时测试文件和数据库已删除。

## 新版项目及跨账号迁移工具

Claude Code 的新版项目支持在原用户名下把现有网页聊天移为项目中的子会话，保留聊天消息和文件并归档原聊天。该操作在 Pro 和 Max 逐步开放。项目及其子会话归创建者所有，Team 和 Enterprise 的新版项目也沿用此权限范围。独立的云端会话和 Remote Control 共享链接只向收件人提供会话阅读权限。 [移入新版项目](https://code.claude.com/docs/en/claude-projects#move-a-chat-or-cloud-session-into-a-project) [新版项目的组织权限](https://support.claude.com/en/articles/18672918-turn-on-the-new-version-of-projects-for-your-team-or-enterprise-organization) [Code 会话共享](https://code.claude.com/docs/en/share-sessions)

补查的 `claude-migrate` 用附件传递原记录和最终产物，目标账号新建聊天并生成续接摘要。`claude-sync` 给目标项目写入知识文件，聊天以 Markdown 文档保存。这两种工具可以把可观察材料交给目标账号，上游运行、思考状态和工具回执仍需另外取得继续权限。对 `#2548`，仍需真实同池 B 获得对原运行或分支的继续权限，并实际输出后续内容。 [claude-migrate 的网页续接](https://github.com/mspringsits/claude-migrate#continuing-chats-you-paste-the-tool-does-the-rest) [claude-sync 的迁移范围](https://github.com/ossmalaysia/claude-sync#limitations)

## 同池账号通过只读工具接收回执证据

在回环中复现了 `#2548` 的关键顺序。A 接收 Bash 和 Write 回执后才因 `usage_limit` 终止。随后用同一个网关账号池打开 B 的新会话，只注册一个只读工具用于读取当前请求所属的档案。B 的新工具结果携带原调用 ID、参数、回执内容和送达状态。B 的用户输入里没有原历史，A 的旧回执也没有向 B 重新提交。模拟 B 用读到的值生成后续正文。另一组让 B 读取后用新 ID 请求旧 Write，网关在交给执行器前拒绝。两组测试中，原工具交付和 A 的回执提交各一次。 [现有工具执行与交付入口](../internal/service/native_session.go)

为使这条路径保留精确的证据，恢复档案给回执附上同 ID 的 `tool_call` 快照。客户端回执和网关托管工具回执均使用这套字段。已接收的调用会从待决集合移除。附加调用证据有独立的 2 MiB 保留上限，档案超过整体上限时先舍弃附加调用快照，优先保存原有回执。MCP 的 `structuredContent` 作为原 JSON 写入兼容文本块，客户端回执的解析和附加用户上下文时也保留数字原写法。回归确认 `9007199254740993` 与 `1.0` 未被改写。 [回执档案](../internal/service/native_recovery.go) [MCP 返回转换](../internal/service/native_mcp.go) [请求回执解析](../internal/adapter/native_results.go) [MCP 结构化结果](https://modelcontextprotocol.io/specification/2026-07-28/server/tools#structured-content)

这条路径在 B 的新会话中保留可观察的结构化工具记录。隐藏思考和已消费工具槽位的继承仍需要上游原生支持。现有 Claude.ai 网页传输只支持 `tool_choice=auto`。真实验收需要核对 B 发起并接收正确的只读工具结果后继续输出，再验证后续合法工具满足原执行器的防重条件。原型阶段的验证仅使用本地回环。 [网页工具选择校验](../internal/adapter/native_request.go#L142)

通过 25 项竞态回归，覆盖只读接续、重复工具拦截、档案容量、跨重启证据、三种 API 回执格式及生成前同池换号。临时测试文件和数据库已清理。

## 网关自动用工具证据换号

回退最早接入时覆盖了 A 已确认接收原工具回执、本次响应尚无内容块的额度终止。网关先保存 A 的原会话与证据，再从同池选择同模型的可用账号，用现有 Claude.ai 网页传输开启候选自己的会话。候选的提示词只有读取记录和继续任务的指令，原任务、可见上下文和已消费回执经单独的只读工具结果交付。旧回执没有重新提交，原工具也没有注册到候选。这个回退不需要付费 API。 [同池换号入口](../internal/service/native_session.go) [只读接续实现](../internal/service/native_quota_context.go)

网关在候选完成读取、确认接收新回执并给出后续文本后，才保留原网关会话 ID 并绑定目标会话。候选在读档案前输出的内容留在候选内部。失败时先保留 A 的错误根因。B 再遇到限额时，可在现有候选上限内尝试 C。恢复后的会话可在当前进程内继续纯文本对话，后续工具调用保持禁用。HTTP 响应在响应头尚未发送时标记为 `X-Native-Continuation-Mode: tool_evidence`，调用日志记录目标账号和恢复模式。 [响应与日志](../internal/adapter/native_response.go)

该回退默认随 `NATIVE_QUOTA_FORK` 启用。`NATIVE_QUOTA_CONTEXT_RECOVERY=false` 可以仅停用工具证据回退。回执接收状态未知，或会话依赖无法搬运的容器时，网关保留各自原有的处理方式。候选采用新原生会话，A 的隐藏思考、运行和已消费工具状态仍需上游授权才能原生继承。真实 `#2548` 和其他 429 阶段仍待验收。

离线验证使用正常网关入口和模拟的 Claude.ai A、B、C。覆盖 A 到 B、B 在开始前或确认读取后限额时到 C，拒绝未读取就回答、读取后无新正文、以及换 ID 重提旧 Write。流式和非流式接口都保留了原网关会话 ID 并标出了恢复模式。原 Bash、Write 和各自的回执始终只交付一次，A 的证据独立保留。

Claude Code 2.1.310 连接回环网关，实际在隔离目录执行一次 `Write`。模拟 A 收到一个真实客户端回执后，经 `message_delta` 和 `message_stop` 报告 `usage_limit`。模拟 B 收到一个新只读工具回执后，Claude Code 显示了 B 的正文。加入 `container: null` 的回归先复现了旧行为，修复后确认空值表示无容器，实际存在的容器仍阻止不安全的续接。临时 Go 测试、CLI 配置、SQLite 和实际写入的测试文件均已清理。当前工作区无本地或已配置的远程号池数据库，新代码未部署。

## 保留已输出内容并从末尾继续

只读回退现可处理 A 已开始生成或在确认工具回执后继续生成、随后因额度终止的情况。B 通过新的只读工具结果读取已有内容块、未结束的块位置及原回执。存在已发布正文时，记录带上末尾最多 256 字节的完整 UTF-8 文本。B 确认读取后须先逐字返回该片段，再生成后续文字。网关校验并移除这段确认文本，保留 A 的原输出。片段不匹配或没有新正文时，网关保留 A 的 429 和已有输出。该校验覆盖确切的文本边界，语义重复仍取决于候选生成。 [正文定位与校验](../internal/service/native_quota_context.go)

候选通过校验后，网关结束 A 尚未关闭的正文或思考块，再在原响应中追加 B 的新正文。未结束的思考签名留在证据中，客户端收到的思考块保持原有签名校验要求。没有未决工具的生成中额度终止也可走同池回退。尚未完成的工具、未确认的回执、远端容器和依赖工具返回的 JSON Schema 请求保留原有处理。B 会话继续保持只读。 [原流状态](../internal/service/native_session.go) [Messages 正文事件](../internal/adapter/native_content.go)

本机 Claude Code 2.1.310 在回环测试中只执行一次 `Write`，收到 A 的中文前缀后，继续收到模拟同池 B 的新正文。B 返回的重复确认片段没有交付给客户端。流式 Messages、Chat Completions 和 Responses 分别核对了 A、B 正文的顺序和结束事件，非流式接口核对了各自的标准正文位置。真实账号池的 `#2548`、`#2513` 与上游原生接续仍待部署后的验证。

## 客户端工具接续与暂停

额度终止后，证据回退会为候选重新声明原请求的客户端工具。候选需先调用 `read_recovery_record` 并成功接收结果。新请求仍由同一个 Claude Code 进程执行本地工具。旧回执保留为历史数据，原 ID 不会在候选上重新提交。网关在交付新工具前核对 ID、工具定义及同一完成轮次内已执行的工具参数。网关内部的读取工具和回执不进入客户端消息。

候选发出的新调用通过原逻辑会话接收回执。该回执只提交到发出新调用的账号。若候选无法验证、复述后就结束、尝试重复已执行的工具或无法接续，网关返回 `native_quota_paused`、`continuation_status: paused` 和 `retryable: false`。响应在可用时携带原额度原因、阶段及恢复时间。响应头已经送达时使用标准 SSE 错误事件。成功切换可以通过 `X-Native-Continuation-Mode` 或流中的 `native_continuation` 注释识别。

回环用 Claude Code 2.1.310 执行隔离目录内的真实工具调用。模拟 A 接收第一次 `Write` 后以 `usage_limit` 结束，模拟 B 读取真实回执后发出新 ID 的第二次 `Write` 和一次 `Read`，客户端分别执行并返回回执。另用三个模拟账号验证两次换号和回执防重，核对 Messages、Chat Completions 和 Responses 的暂停与流式标记。

此次实现通过新的网页会话与可验证的记录继续客户端任务。上游隐藏思考、原运行和远端容器的跨账号迁移仍依赖提供方支持。真实号池用原 prompt 的验收在手动部署后进行。

## PNG 回执失败与上游暂停

2026-12-06 核对用户新部署后的调用 #2637–#2654、Claude Code 会话 `e2ec6c1b-5d62-40e7-9b27-c6c937b481c9` 及对应镜像快照。原逻辑会话为 `ns_cae86cdef1704c6dbd5c1ce0eb4c2478`。源镜像会话 `65b89b6c-5caa-44e3-9889-7ecfc074f7fa` 在北京时间 15:53:53 以 `usage_limit` 结束，此前的 Bash、Write、Bash 已各收到一次真实回执。候选会话 `9ca92444-990d-43de-b49c-fb5740858204` 成功读取恢复记录，随后返回新的 Bash 和 Read。

| 调用 | 核对结果 |
| --- | --- |
| #2643 | 真实 429 换号后，新账号发出 Bash `toolu_0157Yu7wd65CkoEaQm1r2a9X`。 |
| #2645 | 新账号收到 Bash 回执一次，继续发出 Read `toolu_01Cco6o81WsTcNDx3tr4j4t7` 读取 PNG。 |
| #2646、#2647 | Magpie 将图片拆成工具占位文本与后续 user 图片消息，网关在提交上游前返回本地 400。 |
| #2648、#2650、#2653 | 镜像可选功能的 `HEAD /edge-api/kept-page/new` 探测收到上游 404。 |
| #2649、#2651、#2652、#2654 | 同一镜像会话的原 completion 仍在等待回执，新的 completion 返回上游 409。 |

Read 未收到回执后，上游等待约四分钟并记录 `client_tool_timeout`，随后再次请求 Read、Bash、Bash，这些调用也超时，直到北京时间 16:12:03 才自行结束。API 本地 400 没有停止原 completion，因而出现客户端已失败、镜像仍在运行的现象。

修复将 Magpie 的 `[From the result of NAME (tool call ID):]` 与当前 assistant 工具声明及本轮结果后缀匹配，再把后续图片合入相应工具回执。独立文本和 reminder 继续进入附加上下文。三个 API 入口统一转换行内图片格式，数字值继续使用 `json.Number` 保留原写法。 [回执解析](../internal/adapter/native_results.go)

直连 Messages 的隔离原 prompt 复测 #2660 还发现第二个校验失败。真实镜像返回 `ClaudeAiToolResultRequest.content.0.image.file_name` 缺失。网页接口接受原有的 base64 `source`，同时要求图片块包含 `file_name`。传输层现在复制回执外层块并补入与 MIME 对应的文件名，原回执证据和图片字节继续保留。另建真实诊断会话提交带文件名的图片，Read 回执返回 200，模型正确识别红色方块、蓝色圆形和文字 `SAFFRON 683`，随后发出 Write，Write 回执也返回 200。 [网页回执传输](../internal/service/native_transport.go)

解析失败可定位到同认证主体、同会话的当前待决工具时，网关保存未提交回执并暂停任务。提交回执或执行托管工具后遇到无法恢复的错误，也保留已确认和待确认回执，返回 HTTP 424 或流内错误，携带 `native_tool_result_paused`、`continuation_status=paused`、`retryable=false` 及原始 cause。失败状态在响应送出前登记，重提继续返回原暂停结果。会话释放对原 completion 发出有界的 `stop_response`，停止失败会写入服务日志。停止请求的实际结果仍受上游响应影响。暂停匹配会检查 owner、session 和全部已识别的工具 ID，并避开正在处理回执的并发请求。 [解析失败暂停](../internal/service/native_result_rejection.go) [提交与失败处理](../internal/service/native_session.go) [重提拦截](../internal/adapter/native_admission.go)

镜像 400 的诊断增加固定校验句解析，仅保存白名单字段路径和固定错误代码。后台将普通回执失败标为“工具回执暂停”。经确认的可选页面 HEAD 404 沿用读探测过滤，实际 completion 409 继续进入调用日志。 [校验字段诊断](../internal/utils/mirror_diagnostics.go) [镜像审计](../internal/middleware/audit.go)

北京时间 17:00:11 至 17:06:10，本机 Claude Code 2.1.310 通过仅用于测试的本地修复版网关，连接真实镜像会话 `22d2d64d-a034-468d-b531-8228981b81ac` 完成原 prompt。网关使用正常 Messages handler、NativeManager 和网页回执传输，只把账号工厂接到测试密钥可访问的镜像。工具链为 Write `toolu_01GFjXQYf7YTUfPxSbbJV8LE`、Bash `toolu_01Wr7TQTgQkFghK8YvRdjuaX`、Read `toolu_01EFWdixadaBr1EmshfBrq6i`，各确认接收一次。Read 返回 PNG 后模型给出最终回答，CLI 以 0 退出，上游快照以 `end_turn` 结束。这次使用固定账号，覆盖了真实图片回执及完整原任务执行。

临时 Go overlay 的竞态回归覆盖三个端点的图片格式、Magpie 多图片合并和关联边界、SDK 系统元数据、暂停与重复提交、同 owner 的精确停止及并发保护。模拟 A 接收图片回执后触发 429，B 读取上下文后发出新的 Write，该 Write 回执只提交到 B 一次。补充回归通过正常会话入口先接收 Write，再让后续 Read 在解析或上游提交阶段失败，数据库保留先前 `accepted` 及本次 `not_submitted` 或 `unconfirmed` 状态，两条回执重提均被阻断。全项目编译检查、`go vet`、前端语法检查和 Windows/Linux 构建通过。

本轮源码尚待用户手动部署。真实账号池发生 429 后，由新账号发出下一次 Write 并确认接收回执的原 prompt 验收，将在用户确认本次部署完成后继续。

交付前已确认临时 CLI 和网关正常退出、网关端口关闭，并删除整个 `.claude429-media-20261206` 测试目录，涵盖临时脚本、Go overlay、独立配置、测试地图、日志、测试数据库、构建二进制与编译缓存。调查结论和验证标识保留在本文。镜像中的诊断会话及服务端调用日志继续保留，便于部署后对照。

## 两次真实换号后的新版图片复读

2026-12-06 的 #2687 和 #2699 在同一个 Claude Code 工具会话中各完成一次 `tool_evidence` 换号。#2705 的第二次 `Read` 出自已接手的账号，使用新工具 ID 读取重新生成的同一路径 PNG。旧规则用工具名和参数指纹把它拦成 424。对比第一次回执和最终文件，原始图变化 1 个采样格。 [工具动作校验](../internal/service/native_fork_tool_history.go)

修复后，符合 Claude Code 原生工具定义的 `Read` 可用新 ID 读取当前文件。旧 ID 和已消费回执继续按原归属校验，写入类动作保留防重。候选确认恢复记录和已有文本末尾后，可以提交合法的新工具，也可以给出非空最终正文。接手后的校验失败使用 `native_continuation_paused`，调用详情记录底层原因与工具交付状态。 [候选确认](../internal/service/native_quota_context.go) [错误处理](../internal/service/native_session.go)

本机 Claude Code 连接回环网关，在两次模拟 `usage_limit` 后读取了同一路径的两个 PNG 版本。两个不同的回执分别由发出调用的模拟账号接收一次，CLI 收到最终正文。经 Chat Completions 转译的图片回执也通过了同一场景的回归。#2706 对应当前组织的可选订阅状态读取，浏览器继续收到该接口实际返回的权限状态，调用日志只收录需要处理的失败。 [镜像审计](../internal/middleware/audit.go)

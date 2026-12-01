**Claude 免费账号之间原生会话接续：源码研究与建议方案**

研究日期：2026-12-01。对象：当前 `D:\Test\claude2api`、GitHub 同名项目及相关原生协议实现。

本次是资料检索、公开源码审查和本地代码只读核对，没有修改、运行或部署项目，没有用真实账号执行跨账号迁移。第三方仓库作者的实验与本次亲自验证的内容分别说明。以下所有“未发现”都指本次公开资料与所查版本，不代表证明世界上不存在其他实现。

**结论与推荐方向**

没有查到一个经过证明、可以同时满足“免费账号、无需付费 API、不把历史包装成提示词、额度耗尽立即换到独立账号、完整保留原会话全部原生状态”的现成项目。发现了几个有价值的原生接口和实现，但不能把它们组合起来后，直接宣称已经解决了跨账号接续。

对当前项目，建议采用：原会话优先接续；独立保存所有实际能观测到的原始状态；通过能力验证后才允许切换；不支持时保留状态并暂停。真正值得优先验证的是服务器端原生分叉或授权接续，而不是客户端制作更长的历史提示词。

这套架构能显著提高状态保存、重连与工具调用的可靠性，但它本身不创造上游欠缺的导入权限。若“立即换到独立免费账号 B”不可妥协，目前还缺少经过验证的关键能力，不能将等待 A 恢复冒充满足该要求的方案。

**先明确到底要保存什么**

| 状态 | 能保存的内容 | 跨账号继续使用的条件 |
| --- | --- | --- |
| 用户与助手消息 | 原始角色、内容块、顺序、分支关系、未知字段 | B 接受完整原生历史，或者服务器为 B 复制真实会话 |
| 工具调用 | 工具名称、原始参数、调用 ID、并行关系 | B 识别历史调用，不能把文本标签误作真正工具块 |
| 工具结果 | 实际返回值、图片、错误标志、文件、执行回执 | 与已有调用正确配对；无需重复执行外部操作 |
| 思考块 | 实际收到的 `thinking`、`signature`、`redacted_thinking` 数据 | 目标模型及身份允许读取，完整前缀符合相应规则 |
| 网页思考摘要 | 页面展示的摘要与估算 | 可以归档，但不能冒充完整可回放思考 |
| 客户端文件与环境 | 本地文件、工具执行目录、进程相关记录 | 尽量由同一工具执行器持有；进程和外部副作用另行核对 |
| 网页沙箱 | 能下载到的文件和可观察元数据 | 不能仅凭文件拷贝声称恢复了远程容器、进程和全部运行状态 |
| 服务端缓存 | 可见的缓存用量统计 | 未发现跨独立账号导出、导入 KV 缓存的公开接口 |
| 服务端未导出状态 | 通常没有完整客户端表示 | 需要服务端保留或复制，客户端无法从摘要补回 |

这里的三个动作必须分开验收：**保存下来、目标接收、目标实际保留并用于推理**。本地数据库有完整 JSON，只证明第一步。

缓存命中与语义连续性也应分开。完整原生上下文仍然可用时，缓存未命中主要影响延迟和消耗；丢掉思考块或真实工具结果，则是上下文信息发生了损失。不能用本地“缓存命中”统计代替上游实际缓存证据。[官方缓存文档](https://platform.claude.com/docs/en/build-with-claude/prompt-caching)

**重点补查：GitHub 上的 claude2api 项目确实怎样续接**

这部分直接回应补充的搜索方向。表中的链接指向本次查看的固定提交，便于后续复核。

| 项目 | 沿代码确认的机制 | 对本需求的判断 |
| --- | --- | --- |
| [Peteroooooooo/claude2api](https://github.com/Peteroooooooo/claude2api/tree/583abca42542b8d667e7aa6de648954e5270ce55) | 有持久会话、真实父消息 UUID、历史前缀匹配、原账号增量续聊、额度耗尽换号重建 | 调度和会话管理值得借鉴；换号历史仍变成文本或附件 |
| [Slince-L/claude2api](https://github.com/Slince-L/claude2api/tree/5b737e25748ee50d75c9ce9786870336064bbbdb) | 保存结构化历史、图片、候选迁移绑定；发送前调用 Render 转成文本 | 保存层较完整，网页发送层仍不满足原生历史导入 |
| [aurora-develop/Claude2api](https://github.com/aurora-develop/Claude2api/tree/6a9ea135f41626cd335950c97ba290f42fa7dd64) | conversation_id 持久模式；状态以账号和会话共同索引；请求仍经提示词构建函数 | 支持同账号会话复用；不是跨账号完整状态搬迁 |
| [basketikun/claude2api](https://github.com/basketikun/claude2api/tree/66340b782f1e80384267e85ab932825931c0e552) | 将消息和工具协议渲染为文本，超长历史放入 context.txt | 不符合不包装历史的要求 |
| [sakmiko/claude2api](https://github.com/sakmiko/claude2api/tree/7282d066276268ba6b2cfc58edd63decb05ab375) | 历史文本、工具结果文本标签、长上下文附件 | 同样不符合 |
| [JeffYu55/claude2api](https://github.com/JeffYu55/claude2api/tree/9dac681583a63e8583ab81edf631e9b2888ce772)、[preauthn1/claude2api](https://github.com/preauthn1/claude2api/tree/2b7e3830f996e535d3403e86aea8952e63f0dcc9) | 检查的核心路径仍有工具结果文本包装和 context.txt | 未发现新的原生迁移机制 |
| [yushangxiao/claude2api](https://github.com/yushangxiao/claude2api/tree/c387010d9a102754a3d64a8cf9dc0ae82e958d1e)、[chukwuemekawisdom/claude2api](https://github.com/chukwuemekawisdom/claude2api/tree/253a1f2439a0cd078df5135dff3f23b3e370170e) | 消息转字符串，再创建网页会话请求 completion | 不支持所需的原生跨账号历史导入 |
| [Thinh2655/claude2api](https://github.com/Thinh2655/claude2api/tree/77677e725af23c4d388d49e3d3f1f292ef6cdb4a) | 账号调度与网页请求改进；主路径仍生成 Prompt，长内容转文件 | 不能据此认定有原生状态接续 |
| [dofastted/claude2api](https://github.com/dofastted/claude2api/tree/b8f23c58315bff52398b07174a14c89deec0a05a) | 多提供商网关；Claude OAuth 池有错误分类、兼容候选选择、CAS 迁移绑定 | 原生 Messages 转发与调度有参考价值；不提供免费网页会话导入能力 |
| [realnoob007/claude2api-deploy](https://github.com/realnoob007/claude2api-deploy/tree/c748fbba7f0578a391c4077da82e377bf1a0eb9e) | 本仓库主要是部署说明和编排 | 不能凭说明中的兼容性宣称验证底层迁移实现 |
| [Cantsleep0822/C2A](https://github.com/Cantsleep0822/C2A/tree/30f33fb4d8979bbdff676562137f788634d45496) | 原生工具流、原账号续接位置、已完成回合恢复 | 五个关键文件与当前工作区一致；不是另一个独立解决方案 |

另外检查了 [yuanfangwa](https://github.com/yuanfangwa/claude2api/tree/fb1b190ff6678c65214a142eac5f47f9b117ba81)、[DEADSEA789](https://github.com/DEADSEA789/claude2api/tree/b10233ce2934a5d814db5d4e409148f8d1e5c096)、[ProdanCristian](https://github.com/ProdanCristian/claude2api/tree/c7a6945336e5e571227a6d51fc158d89970676a4) 的相关发送路径，仍是文本/附件历史。geekyouth 和 KingMark-Liu 本次取得的默认分支提交与 basketikun 相同，不重复计算为技术突破。`oyxe666/Claude2api` 有搜索索引，但本次 GitHub API 返回 404，未将其索引描述当作已审查源码。

Peteroooooooo 这一分支最容易产生误解，需要具体解释。`internal/service/session.go` 的复用分支只发增量，是真正利用原网页会话；换号时则创建新 conversation、把 parent 置为根、清空旧锚点、关闭 reuse，再发完整 prompt。超过长度阈值就改为附件。因此，它实现的是“同账号复用原生历史，换账号重建文本历史”。`internal/adapter/tool.go` 的工具结果也被渲染为文本，而非送入既有原生工具调用的结果槽位。[会话实现](https://github.com/Peteroooooooo/claude2api/blob/583abca42542b8d667e7aa6de648954e5270ce55/internal/service/session.go#L468)、[工具渲染](https://github.com/Peteroooooooo/claude2api/blob/583abca42542b8d667e7aa6de648954e5270ce55/internal/adapter/tool.go#L19)

Slince-L 更接近一个可靠的“保存与恢复框架”：结构化历史、图片引用、请求指纹、候选账号与正式绑定分离均有价值。但 `internal/adapter/session.go` 的 Render 闭包会将保存的 messages 再转成角色文本或工具提示词；`session_flow.go` 将结果赋给请求的 Text。不能因为存储结构完整，就跳过检查最后的上游请求。[结构化归档](https://github.com/Slince-L/claude2api/blob/5b737e25748ee50d75c9ce9786870336064bbbdb/internal/service/session_history.go#L17)、[发送前渲染](https://github.com/Slince-L/claude2api/blob/5b737e25748ee50d75c9ce9786870336064bbbdb/internal/adapter/session.go#L92)

dofastted 的 `MigrateBindingCAS` 迁移的是路由归属。其 Claude 主路径指向 `api.anthropic.com/v1/messages`，有原生结构转发基础，但需要相应上游凭据与使用资格；“本地 simple 模式不检查余额”不是上游推理免费。签名报错后的过滤/整流策略，也不能作为思考完整保留的证据。[迁移代码](https://github.com/dofastted/claude2api/blob/b8f23c58315bff52398b07174a14c89deec0a05a/backend/internal/service/claude_oauth_migration.go#L83)、[上游与过滤路径](https://github.com/dofastted/claude2api/blob/b8f23c58315bff52398b07174a14c89deec0a05a/backend/internal/service/gateway_service.go#L5148)

**新版网页协议中的真正线索**

不能只根据旧的 `/completion` 路径判断 claude.ai 的全部能力。`lugia19/Claude-QoL` 与 `claude-ext-common` 记录了新版 ConversationService，并有相应客户端实现。这是非公开稳定 API 的社区研究证据，不能自动套到每个账号、镜像站或部署版本。

服务路径是：

```text
POST https://claude.ai/claudeai-rpc/anthropic.bard.api.v1alpha.ConversationService/PerformAction
POST https://claude.ai/claudeai-rpc/anthropic.bard.api.v1alpha.ConversationService/StreamTimeline
POST https://claude.ai/claudeai-rpc/anthropic.bard.api.v1alpha.ConversationService/ReadConversation
POST https://claude.ai/claudeai-rpc/anthropic.bard.api.v1alpha.ConversationService/ReadConversationHistory
```

| 接口或动作 | 证据支持的用途 | 尚不能据此推导的能力 |
| --- | --- | --- |
| PerformAction / sendMessage | 发送新消息、工具声明、附件等 | 没有看到通用的完整历史 messages 导入字段 |
| StreamTimeline | 观察状态快照、增量、工具等待请求与操作确认 | 读到展示数据不代表取得全部推理状态 |
| ReadConversation / ReadConversationHistory | 读取会话或历史分页 | 不是写入接口 |
| continue_branch_as_new_chat | 作者实验中由服务器复制已有会话分支 | 跨独立账号使用、免费账号可用、待决工具状态完整复制均未验证 |
| submit_client_tool_result | 向原会话中的客户端工具调用提交结果 | 不能凭另一个会话的工具 ID 创建历史调用 |
| respond_to_elicitation | 响应待处理工具/交互请求 | 不是通用会话迁移入口 |

[实际客户端调用](https://github.com/lugia19/Claude-QoL/blob/21cf582029557c8e41bc1b10d41e473f61386a76/content/helpers/claude-api.js#L312)、[协议结构](https://github.com/lugia19/claude-ext-common/blob/b5aae4c5685b318e8883d49f49467ede479c558a/net/bard-schema.js)

其中最值得做可行性验证的是原生分叉。动作引用源 conversation 和截止 message，目标 conversation 使用新 ID。作者报告真实历史与附件由服务端复制，但模型选择需要另行核对，复制结果可能延后才完整，部分升级后的会话会拒绝该操作。该实验没有证明账号 B 可以复制账号 A 的会话，也没有证明内部思考、待决工具运行和容器被完整迁移。[原生分叉实验记录](https://github.com/lugia19/Claude-QoL/blob/21cf582029557c8e41bc1b10d41e473f61386a76/docs/bard-rework.md#L121)

源码 schema 还出现 `add_member`、`send_message_as_member`、`seed_cowork_continuation`。这些是**待研究的字段**：没有找到免费跨账号调用成功、额度归属改变、原思考完整保留的证据。名称存在不等于能力开放。尤其不能将 `actor_account_uuid` 或组织头的值当作可自行切换的授权身份。[字段来源](https://github.com/lugia19/claude-ext-common/blob/b5aae4c5685b318e8883d49f49467ede479c558a/net/bard-schema.js)

“共享链接后由 B 接着聊”也没有现成支持。官方说明当前公开链接与定向共享都是查看快照，接收者不能继续对话或复制到自己的账号。[公开共享](https://support.claude.com/en/articles/16762437-public-links-for-shared-chats)、[定向共享](https://support.claude.com/en/articles/16762496-share-a-chat-with-specific-people)

新版流协议还带来一个可独立落地的改进：**监听连接结束与模型回合结束必须区分**。QoL 的实现会重开 StreamTimeline，并从新快照继续观察；请求返回 200 也可能只表示操作收下，实际成功要看确认事件及最终状态。这意味着当前项目若将来适配新版协议，不能照搬旧 completion 流的全部终止判断。[监听实现](https://github.com/lugia19/Claude-QoL/blob/21cf582029557c8e41bc1b10d41e473f61386a76/content/helpers/claude-api.js#L415)

但是，已经得到明确终止错误的旧工具回合，不能因为发现了新版重连机制，就宣称可以恢复。必须确认实际使用哪种协议，以及服务器是否仍保存了可继续的待决调用。

还有两个应排除的表面“原生”方案。QoL 自己的 fork 功能实际使用聊天记录附件，并把历史注入本地 UI 作为 phantom messages；这不是上面那个服务器原生分叉。`hidden_context` 虽然不显示在界面中，仍是额外文本上下文，不能满足不包装历史的要求。[fork 的真实发送代码](https://github.com/lugia19/Claude-QoL/blob/21cf582029557c8e41bc1b10d41e473f61386a76/content/main/forking.js#L554)

**官方确实有导入，但目标不同**

官方现在提供 claude.ai 历史导入 Claude Desktop 第三方模式的流程。因此，“Claude 完全没有历史导入”这个绝对说法不准确。它把网页历史复制到桌面本地会话存储，后续回复由配置的推理服务生成；这是一次性导入，不能等同于 A 的网页会话搬到 B 的免费网页账号。[官方桌面导入文档](https://claude.com/docs/third-party/claude-desktop/import)

该文档没有保证原网页思考签名、全部原生工具运行状态、缓存和沙箱都能在目标后端继续使用。它可以充当官方导入行为的参考或实验入口；如果桌面后端仍然配置成当前 claude2api，最终仍要解决 claude2api 的网页上游不能写入完整原生历史的问题。

官方 Messages 的线程功能也不是网页 conversation_id 的通行证。它有自己的创建/继续标识、权限范围与短期保存机制，不能拿网页 UUID 直接续上。[Messages threads 文档](https://platform.claude.com/docs/en/build-with-claude/message-threads)

**其他开源项目中值得借鉴与应该排除的部分**

| 项目 | 可借鉴部分 | 关键限制 |
| --- | --- | --- |
| [mirrorange/clove](https://github.com/mirrorange/clove/tree/0bdbbb4867d0b619cfabc8d04dad2afb714f80dc) 及 Huan-zhaojun、Cognitohazard 分支 | 网页原生工具调用、在原 session 上提交工具结果 | 首轮或新会话历史合并为文本附件；不是跨账号完整原生回放 |
| [zlexdev/claude-webapi](https://github.com/zlexdev/claude-webapi/tree/e546cd10e7c2d6cf59d7ee1175d1e044caed18d3) | 账号与会话调度、原网页方法封装 | 重新选择账号不等于复制该账号原本无权拥有的服务器会话 |
| [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI/tree/5a7bc06238d87b834ea1ff7b9e54e725daafd409) | 原生 thinking 回放、完整 assistant content、来源隔离、完整流结束后提交缓存 | 专门的 Claude replay 路径受凭据/模型条件约束；本地 replay cache 不是服务端 KV |
| [Alishahryar1/free-claude-code](https://github.com/Alishahryar1/free-claude-code/tree/63490e560fa1439b8297bfab8a8d22256c92708c) | 原生协议透传、回放数据来源标记、完整流与损坏状态处理 | 免费可用其他模型不代表免费 Claude；README 明确 Anthropic 使用单独计费的 API key |
| [deadlydiamond/claude-buddy](https://github.com/deadlydiamond/claude-buddy/tree/6095ae331b394bb7cdfb1663ece9888ed9d191a5) | 本地 Code 会话 JSONL/关联文件迁移 | 网页聊天转 Markdown；本地复制不证明目标接受思考状态 |
| [Nemo-Illusionist/claude-code-account-switcher](https://github.com/Nemo-Illusionist/claude-code-account-switcher/tree/2b07d1e017d556767ebed787390bf7c2e8bc35cc) | 本地会话和子代理记录复制 | 不提供网页服务端的原生历史写入接口 |
| [is-hp-is-mad/chat2work](https://github.com/is-hp-is-mad/chat2work/tree/94168b25976ecd38bd3350e18d3c8b9a695b75e5) | 浏览器原始消息记录、本地工具环境、转接 Messages gateway | 仍然需要实际能够接收这些历史的后端 |
| [primesentient/claude-chat-transfer](https://github.com/primesentient/claude-chat-transfer/tree/ad072f7cdeaa037c39a7ce346cacf7f862aea325) | 方便读取和打包历史 | 导入生成提示词；思考签名没有按原样续传，部分结果截断或变占位符 |
| [socketteer/Claude-Conversation-Exporter](https://github.com/socketteer/Claude-Conversation-Exporter/tree/e4134d446570a643ee9762ceb6cf05ae3b3a7c41) | 导出和分支遍历 | 没有原生写入端；推断出的历史模型信息不能作严格恢复依据 |
| [Explosion-Scratch/claude-unofficial-api](https://github.com/Explosion-Scratch/claude-unofficial-api/tree/3d55419f9025152e8bea708365a9c25a02909529) | 旧版网页 API 的历史参考 | 旧 append/retry 方法是继续已有会话，不是任意历史导入 |
| [Forma2Acc/forma](https://github.com/Forma2Acc/forma/tree/d8624bc41274020ea0b459160fa3a617799f26ae) | 本地聊天归档、展示与恢复机制的参考 | 已查公开归档代码会生成文本展示；未证明跨账号原生状态恢复 |

尤其建议参考 CLIProxyAPI 的来源隔离方式：把回放记录绑定到凭据身份与会话，不默认将同模型名称视为签名可跨身份通用。[原生回放实现](https://github.com/router-for-me/CLIProxyAPI/blob/5a7bc06238d87b834ea1ff7b9e54e725daafd409/internal/runtime/executor/claude_thinking_replay.go)

**免费的候选推理服务，也需要逐项验证**

Puter 不能简单归类成“完全免费原生 Messages 后端”。其文档说 Anthropic 兼容 HTTP 端点需要付费计划；免费额度仍可通过 `puter.ai.*` 或驱动接口使用。因此，也不能反过来说 Puter 完全没有免费 Claude 调用路径。[Puter 限额文档](https://docs.puter.com/rate-limits-and-quotas/)

本次进一步检查 Puter 的 ClaudeProvider：代码有将 reasoning_details 恢复成 thinking/redacted_thinking 块的逻辑，也会转换工具消息；与此同时，调用者携带的某些组织内文件引用和容器块会被拒绝。它可以列入“原生消息接收能力实验”的候选，但没有证明免费路径接受原网页账号的全部状态，更没有证明那些签名在实际模型中继续生效。[思考回放代码](https://github.com/HeyPuter/puter/blob/fb06f7b22ed534df5ed3d753f82470843e90ead9/src/backend/drivers/ai/providers/claude/chat/ClaudeProvider.ts#L810)、[组织内对象限制](https://github.com/HeyPuter/puter/blob/fb06f7b22ed534df5ed3d753f82470843e90ead9/src/backend/drivers/ai/providers/claude/chat/anthropicPolicy.ts#L366)

Kiro 的免费计划有额度和模型范围限制，不是任意 Claude 模型的免费无限接口。[官方价格与可用范围](https://kiro.dev/pricing/)。社区 [gajae-code PR #7407](https://github.com/Yeachan-Heo/gajae-code/pull/7407) 出现原生 reasoningContent 签名回放的实现尝试；本次取得的 PR 未合并，测试使用模拟网络响应。它能证明客户端如何构造请求，不能证明真实上游接受来自 claude.ai 的签名，不能据此承诺免费网页跨账号无损接续。

Copilot 免费计划当前通过自动模型选择提供模型访问，不能据此保证指定 Claude 型号和原生思考回放能力。[GitHub 模型文档](https://docs.github.com/en/copilot/reference/ai-models/supported-models)

如果以后从第一轮就使用一个经过验证的免费原生消息后端，可以更容易建立完整的客户端消息档案。但这属于更换起始架构，不会补回现有网页会话从未导出的内部状态；免费资格、模型、额度和身份绑定仍需单独核对。

**为什么拿到 signature 也未必能转移思考**

官方文档将 signature 描述为应原样回传的不透明数据，包含加密的完整思考信息。可见摘要不能替代它，也不能用自造字符串修复其有效性。[Thinking 文档](https://platform.claude.com/docs/en/build-with-claude/thinking)

适用规则随模型变化，不应该笼统说“所有模型都禁止跨账号”。当前部分模型会校验模型、会话前缀或账号关系；有效字节不等于在任意身份下都有效。[Preserved thinking](https://platform.claude.com/docs/en/build-with-claude/preserved-thinking)、[前缀校验](https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/prefix-checks)

AWS 文档给出了直接反例：在其列出的受账号绑定限制的模型上，来自 Claude 应用的思考块可能被移除，而整个请求依然成功；启用相应报告能力后，响应才列出转换原因，例如 end_user_binding_mismatch。这个规则不能不加区分地套到所有网页→网页组合，但足以说明“HTTP 200 + 能回答”并不能证明保住了旧思考。[AWS preserved thinking](https://docs.aws.amazon.com/bedrock/latest/userguide/claude-messages-thinking-block-binding.html)

因此，本方案不采用删掉思考后重试、生成虚假签名、把思考改成文本等方式来提高“成功率”。这些方法可以使某些请求跑通，却改变了需要验证的目标。

**建议给当前项目采用的架构**

```mermaid
flowchart TD
    A[Claude Code 原生请求] --> B[保存原始请求与事件]
    B --> C[逻辑会话与工具执行记录]
    C --> D{原后端仍可接续}
    D -->|是| E[原账号 原会话 原工具调用]
    D -->|暂时无额度| F{目标后端通过原生迁移验证}
    F -->|是| G[建立候选会话并核对状态]
    G --> H[确认后原子切换绑定]
    F -->|否或未知| I[保留状态 暂停等待可恢复条件]
```

**第一步：建立不可变的原始会话记录。** 在任何归一化、文本拼装或协议转换之前，保存入站 messages/system/tools、原始上游事件、完整工具输入和结果。文件与图片保存原字节及哈希，附件引用另建映射。保留块顺序、空字符串、未知字段、大整数的准确表示、原始签名和 redacted 数据。另存供检索与调度使用的派生结构，不覆盖原件。

可归档范围必须诚实：当前客户端没有收到的完整思考、隐式系统配置和服务器状态，不能标成“已保存”。对每类状态记录“已完整取得 / 部分 / 不可导出 / 未知”，不输出无依据的完整率。

**第二步：将工具执行器与账号选择分开。** Claude Code 本地工作目录、工具实例和执行结果记录独立于账号 A/B。工具执行完成后，先持久化回执，再向模型提交结果；网络不确定时核对上游是否已接受。不要为了重建 B 的历史，再运行一次 A 已经执行过的写文件、提交、支付或其他外部操作。

这不是承诺任意工具都能“恰好执行一次”。对于没有幂等能力、执行成功与记录落盘之间又发生崩溃的工具，结果可能不确定，必须保留这个状态并核对。相同工具名和相同参数也不能自动当成同一次调用。

**第三步：区分传输恢复和会话迁移。** 对旧 completion 保留其真实生命周期规则；对新版 Connect/Timeline 增加可重连监听、快照合并、版本/操作 ID 去重、工具等待状态恢复。工具结果的发送权与所属原会话绑定，监听流的轮换不能触发工具重新执行。

**第四步：为每个实际后端记录经过验证的能力。** 至少包括：读取完整历史、服务端原生分叉、写入原生消息、保留有效思考、保留多模态工具结果、恢复待决工具、跨身份可用范围、模型一致性、状态丢弃是否可观察。未知按未知处理，不因接口命名含 native 或返回 /v1/messages 形状就提升为支持。

能力还要包括当前镜像站是否转发新版 RPC、账号是否具有功能资格、会话是否已升级。不能把另一个作者账号上的成功试验推广到整个免费账号池。

**第五步：只有两类方式能作为原生切换实现。**

1. 服务器在权限允许的范围内复制或继续真实会话。优先验证原生分叉和正式授权接续。客户端不必重建自己根本看不到的内部历史，但仍要证明复制范围和工具状态。
2. 接收端接受完整原生历史，且思考块身份/模型/前缀条件全部成立。按真实角色与块回放，保留原工具结果；不转换成 user 的说明文或附件。该路径对已有网页会话的限制是：必须先实际取得可回放数据。

任何一种都必须先建立候选会话，读取并核对结果，成功后再切换正式绑定。可以借鉴 Slince-L 的候选绑定与 dofastted 的 CAS 思路，但不复制它们的有损历史处理。候选失败时保留 A、原记录和已执行工具回执。

**第六步：明确配额策略的作用范围。** 新会话启动前避开已耗尽账号；对已有会话记录准确重置时间、当前模式与模型限制，尽量避免把长工具任务分给即将耗尽的账号。但额度并不总是能精确预留，不能保证永远不在工具执行后耗尽。遇到硬限制且没有通过验证的原生迁移目标，就暂停；不把新建空会话当作恢复。

**当前项目需要调整的位置，仅为方案定位**

| 当前文件 | 研究观察 | 若将来实现本方案，承担的职责 |
| --- | --- | --- |
| `internal/adapter/native_request.go` | 网页归一化去掉历史 thinking/redacted 块，依赖原会话保存 | 必须在该转换之前归档原始请求；不能从归一化后结构反推原件 |
| `internal/repository/native_continuation.go` | 存账号、组织、会话、父消息和配置等续接位置，不是完整消息仓库 | 保留定位作用，另建原始消息与事件存储 |
| `internal/service/native_transport.go` | 发送 prompt/tools/parent/files 等旧网页参数，恢复时核对原组织 | 增加独立新版协议适配层及能力验证，不仅更换账号或 UUID |
| `internal/service/native_session.go` | 管理原生工具流、终止与回合状态 | 将监听连接状态和服务器回合状态分开；保护真实工具执行记录 |
| `internal/service/conversation_read.go` | 读取网页会话树 | 作为对账来源之一；配合原始流与历史分页，不假定展示树包含所有字段 |

目前的原账号约束保护了工具调用和服务器历史的对应关系。直接取消约束会让请求更容易路由到 B，却不会令 B 自动拥有 A 的父消息、工具调用和思考状态。

**实施前应做的最小可行性验证**

下面是建议的测试，不是本次已经执行的结果。优先验证上游能力，再投入大规模迁移模块。

| 验证 | 通过条件 | 不足以通过的现象 |
| --- | --- | --- |
| 同账号原生分叉 | 服务器生成可读取的新会话；历史复制完成；文件、模型、分支语义核对 | 仅返回 200，或 UI 中出现历史 |
| 免费账号适用性 | 实际目标免费账号和当前镜像支持所需方法与模型 | 付费账号作者实验成功 |
| A→B 权限与归属 | B 有真实继续权限；新推理由 B 可用资格承担；源会话引用合法有效 | 手改 org/账号头、仅改本地数据库绑定 |
| 思考保留 | 实际取得的原始块未变；后端报告未丢弃且兼容条件成立 | 签名只存到本地；请求成功；模型声称记得 |
| 工具闭环 | B 在对应历史调用上接收真实结果，再产生后续原生调用 | 模型阅读一段工具日志后猜测下一步 |
| 未完成回合 | 服务器仍报告相应 pending 调用，可核对提交与消费结果 | 只知道客户端原来有一个 tool_use_id |
| 失败与重启 | 断线、进程重启、提交结果前后中断均不盲目重复工具 | 只测完整成功的一条路径 |
| 多模态与大数据 | 图片、文档、大整数、空思考文本、多工具顺序保持 | 只测普通问答文本 |

先做同账号对照，再做不同账号；先测完整结束回合，再测工具等待回合。原生分叉的历史复制可能异步完成，必须等目标历史稳定后检查。测试应使用可删除的测试对话和可回滚的本地工具，避免让验证自身引入难以区分的副作用。

判断推理使用情况时，优先使用上游的明确状态转换报告。若该接口不暴露思考块处理结果，也无法观察其隐藏状态，只能记录“传输与可见历史验证通过、隐藏思考保留仍未证明”。行为测试可以增加可信度，但不能证明每个内部状态字节都被保留。

**最终取舍**

对现有免费 claude.ai 会话，最值得投入的是服务器原生接续能力验证与新版协议支持；客户端侧则完善原始记录、工具执行回执和可靠恢复。Peteroooooooo、Slince-L、CLIProxyAPI 分别能提供会话复用、迁移事务、原生块回放方面的参考，但其中没有一个已经补齐“独立免费账号 B 接收 A 全部原生状态”这一步。

如果这一步验证不通过，免费、不包装历史、即时换号、全部原生状态保留四个条件就不能在当前证据下同时承诺。此时最接近原生体验的可靠运行方式是保住原会话并恢复它，而不是对有损重建换一个名称。

**本次范围与复核记录**

获取了 34 个仓库固定提交的源码或相关文件，重点跟踪上述项目的续接、历史发送、工具与思考回放路径；另查部分仓库 PR、协议记录及官方文档。并未逐行审计所有仓库，也没有逐一审计搜索结果中的全部同名 fork。公开源码仅用于阅读，没有安装或执行其中程序。

所有临时下载与研究中间文件在报告完成后清理；保留本报告作为交付物。固定提交清单附后，便于无需保留下载目录也能复核来源。


| 固定源码来源 | 本次提交 |
| --- | --- |
| [Alishahryar1/free-claude-code](https://github.com/Alishahryar1/free-claude-code) | [63490e560fa1](https://github.com/Alishahryar1/free-claude-code/tree/63490e560fa1439b8297bfab8a8d22256c92708c) |
| [aurora-develop/Claude2api](https://github.com/aurora-develop/Claude2api) | [6a9ea135f416](https://github.com/aurora-develop/Claude2api/tree/6a9ea135f41626cd335950c97ba290f42fa7dd64) |
| [basketikun/claude2api](https://github.com/basketikun/claude2api) | [66340b782f1e](https://github.com/basketikun/claude2api/tree/66340b782f1e80384267e85ab932825931c0e552) |
| [Cantsleep0822/C2A](https://github.com/Cantsleep0822/C2A) | [30f33fb4d897](https://github.com/Cantsleep0822/C2A/tree/30f33fb4d8979bbdff676562137f788634d45496) |
| [chukwuemekawisdom/claude2api](https://github.com/chukwuemekawisdom/claude2api) | [253a1f2439a0](https://github.com/chukwuemekawisdom/claude2api/tree/253a1f2439a0cd078df5135dff3f23b3e370170e) |
| [Cognitohazard/clove](https://github.com/Cognitohazard/clove) | [c95dc1382f3d](https://github.com/Cognitohazard/clove/tree/c95dc1382f3dbe86222644eab53a5172b0f71d66) |
| [deadlydiamond/claude-buddy](https://github.com/deadlydiamond/claude-buddy) | [6095ae331b39](https://github.com/deadlydiamond/claude-buddy/tree/6095ae331b394bb7cdfb1663ece9888ed9d191a5) |
| [DEADSEA789/claude2api](https://github.com/DEADSEA789/claude2api) | [b10233ce2934](https://github.com/DEADSEA789/claude2api/tree/b10233ce2934a5d814db5d4e409148f8d1e5c096) |
| [dofastted/claude2api](https://github.com/dofastted/claude2api) | [b8f23c58315b](https://github.com/dofastted/claude2api/tree/b8f23c58315bff52398b07174a14c89deec0a05a) |
| [Explosion-Scratch/claude-unofficial-api](https://github.com/Explosion-Scratch/claude-unofficial-api) | [3d55419f9025](https://github.com/Explosion-Scratch/claude-unofficial-api/tree/3d55419f9025152e8bea708365a9c25a02909529) |
| [Forma2Acc/forma](https://github.com/Forma2Acc/forma) | [d8624bc41274](https://github.com/Forma2Acc/forma/tree/d8624bc41274020ea0b459160fa3a617799f26ae) |
| [geekyouth/claude2api](https://github.com/geekyouth/claude2api) | [66340b782f1e](https://github.com/geekyouth/claude2api/tree/66340b782f1e80384267e85ab932825931c0e552) |
| [HeyPuter/puter](https://github.com/HeyPuter/puter) | [fb06f7b22ed5](https://github.com/HeyPuter/puter/tree/fb06f7b22ed534df5ed3d753f82470843e90ead9) |
| [Huan-zhaojun/clove](https://github.com/Huan-zhaojun/clove) | [be612b056177](https://github.com/Huan-zhaojun/clove/tree/be612b0561779bec19f9d0ce53a393e955ccb66c) |
| [is-hp-is-mad/chat2work](https://github.com/is-hp-is-mad/chat2work) | [94168b25976e](https://github.com/is-hp-is-mad/chat2work/tree/94168b25976ecd38bd3350e18d3c8b9a695b75e5) |
| [JeffYu55/claude2api](https://github.com/JeffYu55/claude2api) | [9dac681583a6](https://github.com/JeffYu55/claude2api/tree/9dac681583a63e8583ab81edf631e9b2888ce772) |
| [KingMark-Liu/claude2api](https://github.com/KingMark-Liu/claude2api) | [66340b782f1e](https://github.com/KingMark-Liu/claude2api/tree/66340b782f1e80384267e85ab932825931c0e552) |
| [lugia19/claude-ext-common](https://github.com/lugia19/claude-ext-common) | [b5aae4c5685b](https://github.com/lugia19/claude-ext-common/tree/b5aae4c5685b318e8883d49f49467ede479c558a) |
| [lugia19/Claude-QoL](https://github.com/lugia19/Claude-QoL) | [21cf58202955](https://github.com/lugia19/Claude-QoL/tree/21cf582029557c8e41bc1b10d41e473f61386a76) |
| [mirrorange/clove](https://github.com/mirrorange/clove) | [0bdbbb4867d0](https://github.com/mirrorange/clove/tree/0bdbbb4867d0b619cfabc8d04dad2afb714f80dc) |
| [Nemo-Illusionist/claude-code-account-switcher](https://github.com/Nemo-Illusionist/claude-code-account-switcher) | [2b07d1e017d5](https://github.com/Nemo-Illusionist/claude-code-account-switcher/tree/2b07d1e017d556767ebed787390bf7c2e8bc35cc) |
| [Peteroooooooo/claude2api](https://github.com/Peteroooooooo/claude2api) | [583abca42542](https://github.com/Peteroooooooo/claude2api/tree/583abca42542b8d667e7aa6de648954e5270ce55) |
| [preauthn1/claude2api](https://github.com/preauthn1/claude2api) | [2b7e3830f996](https://github.com/preauthn1/claude2api/tree/2b7e3830f996e535d3403e86aea8952e63f0dcc9) |
| [primesentient/claude-chat-transfer](https://github.com/primesentient/claude-chat-transfer) | [ad072f7cdeaa](https://github.com/primesentient/claude-chat-transfer/tree/ad072f7cdeaa037c39a7ce346cacf7f862aea325) |
| [ProdanCristian/claude2api](https://github.com/ProdanCristian/claude2api) | [c7a6945336e5](https://github.com/ProdanCristian/claude2api/tree/c7a6945336e5e571227a6d51fc158d89970676a4) |
| [realnoob007/claude2api-deploy](https://github.com/realnoob007/claude2api-deploy) | [c748fbba7f05](https://github.com/realnoob007/claude2api-deploy/tree/c748fbba7f0578a391c4077da82e377bf1a0eb9e) |
| [router-for-me/CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI) | [5a7bc06238d8](https://github.com/router-for-me/CLIProxyAPI/tree/5a7bc06238d87b834ea1ff7b9e54e725daafd409) |
| [sakmiko/claude2api](https://github.com/sakmiko/claude2api) | [7282d0662762](https://github.com/sakmiko/claude2api/tree/7282d066276268ba6b2cfc58edd63decb05ab375) |
| [Slince-L/claude2api](https://github.com/Slince-L/claude2api) | [5b737e25748e](https://github.com/Slince-L/claude2api/tree/5b737e25748ee50d75c9ce9786870336064bbbdb) |
| [socketteer/Claude-Conversation-Exporter](https://github.com/socketteer/Claude-Conversation-Exporter) | [e4134d446570](https://github.com/socketteer/Claude-Conversation-Exporter/tree/e4134d446570a643ee9762ceb6cf05ae3b3a7c41) |
| [Thinh2655/claude2api](https://github.com/Thinh2655/claude2api) | [77677e725af2](https://github.com/Thinh2655/claude2api/tree/77677e725af23c4d388d49e3d3f1f292ef6cdb4a) |
| [yuanfangwa/claude2api](https://github.com/yuanfangwa/claude2api) | [fb1b190ff667](https://github.com/yuanfangwa/claude2api/tree/fb1b190ff6678c65214a142eac5f47f9b117ba81) |
| [yushangxiao/claude2api](https://github.com/yushangxiao/claude2api) | [c387010d9a10](https://github.com/yushangxiao/claude2api/tree/c387010d9a102754a3d64a8cf9dc0ae82e958d1e) |
| [zlexdev/claude-webapi](https://github.com/zlexdev/claude-webapi) | [e546cd10e7c2](https://github.com/zlexdev/claude-webapi/tree/e546cd10e7c2d6cf59d7ee1175d1e044caed18d3) |

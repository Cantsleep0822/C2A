# 工具配置与兼容范围

自 `v1.4.11` 起，已结束的回合直接核验原会话记录，移除跨账号分叉和待决工具复制。已确认的回执保留为历史证据。未确认的回执不重发，未验证的图片不替换。Chat 在恢复记录读完后可传递公开摘要，工具参数仍完整校验。详见 [Ultracode 复核](ULTRACODE_1411.md)。

本文更新至 `V1.5.5`。早期验证范围见 [ultracode 调查记录](FIXES_2026-12-01_ULTRACODE.md)。Claude.ai 账号及网页接口决定服务端工具的实际可用范围。

## 客户端工作区保护

Claude Code 的 `Bash`、`Read`、`Edit`、`Write` 等工具在客户端的权限和目录范围内运行。网页 `bash_tool`、`view`、`create_file` 和 `str_replace` 使用独立文件系统。传入 Windows 绝对路径不会挂载本地目录。网关不会把网页命令或路径转换成本机操作，也不会把沙箱输出当成本地写入成功的证明。

**使用方式**　部署后新建 Claude Code 会话即可。保留客户端工具定义，不为本机任务额外声明 `code_execution_*`、云端容器或需要动态过滤的网页搜索。独立的网页搜索和显式声明的云端执行仍可用。若希望从账号侧减少网页沙箱能力，账号所有者可以在 Claude 网页设置的「Capabilities」中关闭「Code execution and file creation」。该选择也会影响账号的普通网页聊天，网关不修改这项账号偏好。

| 调用详情中的状态 | 含义 |
| --- | --- |
| 网页已回显关闭设置 | 创建或更新会话时，网页端将所请求的开关全部回显为关闭 |
| 仅确认网页代码执行设置已关闭 | 上游拒绝完整设置，单项代码执行开关回显为关闭 |
| 已请求关闭，未收到完整回显 | 上游接收设置，但没有给出全部字段或没有返回正文 |
| 上游仍显示部分功能开启、上游拒绝会话设置 | 保持客户端执行保护，仍可能遇到上游误选 |

网关只在工具声明符合条件时设置会话。它尝试关闭 `enabled_monkeys_in_a_barrel`、`preview_feature_uses_artifacts` 和 `enabled_artifacts_attachments`，在没有显式网页检索时也请求关闭 `enabled_web_search`。这些字段来自网页私有协议，回显不保证模型只能看到客户端工具。创建响应已完整确认时不发额外请求，否则在首次生成前补发会话设置。只有明确的参数拒绝允许移除可选设置再试。正常工具回执沿用原生成，不重发提示词或工具定义。首次客户端工具说明随会话保存。

**误选时的处理**　网关在工具块开始时请求停止对应的生成。关闭额度恢复不会关闭工作区保护。允许恢复时，只有原分支已经停止、网页查询的 ID、参数和结果匹配、已接收的最后一条客户端回执和已输出正文均可核实，且被拦截的调用 ID 没有留在快照中，才在该分支纠正一次。第一条客户端调用之前需要核对完整的助手输出。再次误选、快照有额外操作或状态无法核实时仍会暂停。已完成的网页查询不会被重做，也不因此获得跨账号迁移资格。

### 12 月 18 日的工具测试

对照 V1.5.3 后台 #17496 至 #17696、关键请求详情、上游主会话和两名首轮 Workflow 子代理的只读快照，以及 Claude Code 2.1.310 的主会话、五份子代理转录和两份工作流记录。201 次请求中有 194 次 HTTP 200、2 次 502、4 次重复提交 424、1 次 499。另按本机记录的内容哈希还原 131 次请求，覆盖主调用 64 次、普通子代理 4 次、Workflow 子代理 63 次。

| 现象 | 核对结果和处理 |
| --- | --- |
| 标题 502 | #17496 和 #17544 的正文都用一对 Markdown 围栏包住了有效的标题 JSON。后续四条 424 均被重复请求保护拦截。V1.5.4 只在正常结束的独立结构化文本中接受无语言或标为 JSON 的完整单个围栏。多段、附带说明、截断、超长或不符合 Schema 时仍拒绝。 |
| 强度和用途 | 网关收到的 Sonnet 主调用均为 xhigh，普通子代理和 Workflow 子代理均为 medium。工作流脚本写了 low，本机记录的模型名带 medium 后缀，网关入口已是 medium。项目按入口参数转发。#17509、#17587、#17598 是 WebFetch 摘要，#17606 是会话短名称。旧版把这四次都记为主调用。 |
| MCP 工具可见性 | 首次生成只声明了 27 个工具。#17501 的客户端请求已新增 3 个资源工具和 4 个 Exa 工具，正在等待回执的网页生成仍使用原工具集。新增声明在下一次生成生效。客户端的连接就绪状态与网页工具集更新时间各自独立。 |
| Exa 使用说明 | 首次 Bash 原始结果只含命令输出。Claude Code 另发了 `mcp_instructions_delta`，旧版把服务器说明随环境变更一并送入同一个网页回执。网关现在只剔除能识别为客户端系统更新中服务器说明的首段。后续段落可能含计划模式限制，予以保留。用户消息、工具原文与原始请求日志保持不变。 |
| 首轮 Workflow | #17564、#17567 的上游输入均保留了触发请求和各自的单词任务，没有整份主会话。上游按宽泛的触发请求继续测试，两名探针竞争修改同一个文本文件，各创建一个笔记本，并各发了一条消息。原接口把两个区块合成一次提示，仍写着任务在下一轮，也提供了 27 个工具。现按实际位置修正框架描述，只限制能识别的固定回复和明确禁用工具的步骤。普通只读研究仍可用工具。 |
| 停止与复测 | #17675 在父任务停止首轮 Workflow 时出现客户端断流，保留 499。另一名探针已有偏题结果。#17687、#17688 各交付一次 `StructuredOutput`，工作流日志分别记录了两个预期单词。会话恢复时的后台命令提示对应已报告过期的 Monitor。 |
| 漏报与费用 | 121 次客户端调用各有本地回执，其中 118 条进入后续请求。其余是一次终止型交接和两次结构化返回。两名探针都列出并读取了 Exa 资源，目录枚举返回当前构建未启用。网页卡片的生成无法证明 CLI 显示了卡片。0.012 美元是单次 Exa 任务回执中的金额，其他搜索、抓取及模型用量应另行核对。 |

离线验证包括实际请求解析、标题的流式与非流式返回、网页审批与回执配对、取消、工具更新、越界工具拦截和 Go 竞态检测。没有向部署站发送新模型请求。仅需回复的 Workflow 若仍收到越界调用，网关返回 `native_workflow_tool_blocked`，不会代填探针答案。网页可能在网关收到事件之前执行内部动作。

### 12 月 17 日的工具测试

根据本机 Claude Code 2.1.310 的主会话和 Explore 日志及管理后台截图核对。两个会话分别声明了 33 和 17 个工具，主会话实际发出 29 次调用，涉及 26 个不同工具，子代理实际发出 3 次调用。所有调用都有本地回执。假 Exa 任务 ID 返回 404，未进入工作树时 `ExitWorktree` 返回空操作错误，目录枚举在该客户端构建中未启用。这些结果应如实交给模型。

| 记录 | 结论 |
| --- | --- |
| Auto Mode 审查 429 | 生成前收到 `rate_limit_error`，允许重试且未指定等待时间。同账号还有 3 个占位，2 个在等待工具。不能仅凭这些数据判定额度耗尽或具体并发上限 |
| 主会话首次暂停 | 网关已经接收错误回执，随后记录了 5 次网页内部调用并拦截 `bash_tool`。流已经开始，HTTP 为 200，业务状态为 424。旧核验会拒绝任何第一方工具。截图没有停止后的完整快照，不能确定该命令是否真正执行 |
| 两条 422 | 另一个工具会话携带非待处理回执，间隔约 340 毫秒。两条请求均为 xhigh，主会话和 Explore 所在本机日志为 medium。缺少原始回执 ID，不能确定发送方或具体工具 |
| 最后一条 424 | 关联首次中断，沿用暂停结果，没有第二次生成 |

独立权限审查在生成前遇到上游明确允许重试的临时 429 时，无等待提示则等待 1 秒，有明确的 1 至 2 秒等待提示则按提示等待。限原会话一次，取消、已开始的流、工具提交、额度耗尽和较长等待均不适用。权限决定仍由实际审查结果提供。

离线验证使用本次真实定义和回执，模拟网页流、5 次内部查询、停止快照和纠正后的新调用。另检查三个接口的流式与非流式输出、同名工具、云端执行切换、重复回执、错误分支、SQLite、竞态检测及 Linux 构建。没有向生产账号发送测试请求。网页设置是否生效仍需在对应部署的新会话中核对。

参考 [Anthropic 工具执行模型](https://platform.claude.com/docs/en/agents-and-tools/tool-use/overview) 和 [Claude 网页文件创建说明](https://support.claude.com/en/articles/12111783-create-and-edit-files-with-claude)。

## 支持清单

| 工具 | 当前实现 | 执行位置与限制 |
| --- | --- | --- |
| 自定义 JSON 函数 | 完整 schema、结构化调用、结果续接 | 客户端执行；本地闭环通过 |
| 网页内部 `tool_search`、`Artifact`、`list_mcp_resources`、`read_resource_link` | 网页调用和结果按原 ID 关联，留在上游及诊断日志 | 显式 `tool_origin=first_party` 优先。旧流省略来源时优先匹配已注册的精确客户端名称。工具搜索的结果不会注册新的本地执行器 |
| `tool_search_tool_regex` / `tool_search_tool_bm25` | 无日期和 `_20251119` 版直接调用采用网页函数协议，网关按当前会话的工具名、说明和参数查找 | 返回 `tool_search_tool_result` 和 `tool_reference`。上游仍接收工具定义，无法保证与官方 API 相同的延迟加载和上下文节省 |
| `web_search_YYYYMMDD` / `web_search_v0` | 直接搜索使用 Claude.ai 浏览工具 | 直接搜索默认偏好 `extended`，由网页端逐次选择。保留程序化调用参数 |
| `web_fetch_YYYYMMDD` | 基础直接抓取使用同一个 Claude.ai 浏览工具。结构化结果保留调用 ID 和上游来源信息 | 带域名限制、调用次数限制或程序化参数的配置保留原描述符，由上游执行 |
| `code_execution_YYYYMMDD` | 20250825、20260120、20260521 的普通直接调用复用上游网页 Bash 和文件工具 | 公开结果按原 ID 返回。程序化调用、持久 REPL 和 API 容器依赖上游支持 |
| `advisor_20260301` | 保留显式 `model`、其余参数和服务端结果，包括加密结果 | Claude 云端，依赖所选模型和网页账号能力 |
| `bash_YYYYMMDD` | 已知版本转为原名客户端函数，保留命令和重启参数 | 客户端提供 Bash 环境 |
| `text_editor_YYYYMMDD` | 根据版本声明客户端可执行的编辑命令 | 客户端实现文件编辑操作 |
| `computer_YYYYMMDD` | 用客户端函数声明屏幕尺寸、操作和坐标参数 | 客户端提供桌面和操作实现 |
| OpenAI `web_search` / `web_search_preview` | 实时文本搜索转为 Claude 搜索，可传位置、允许或屏蔽域名 | 仅支持实时访问，不支持的搜索选项返回参数错误 |
| OpenAI `code_interpreter` | 自动容器配置转为 `code_execution_20250825` | 不接受 OpenAI 容器 ID、Files ID、内存／网络配置 |
| 远程 `mcp` / `mcp_servers`＋`mcp_toolset` | 网关发现工具、传入 JSON schema、执行远程调用并回传结果 | 网关桥接；不是 Claude 官方 MCP Connector；仅 Streamable HTTP |
| OpenAI `custom` 自由文本工具 | 使用 `{input: string}` 原生函数 schema，输出还原 `custom_tool_call` | 完整输入校验后交付，Responses 支持文本及内联图片工具回执 |
| 独立 JSON 对象输出 | `response_format`、`text.format` 和 `output_config.format` 转为结构化原生工具 schema，校验整份 JSON 后返回文本 | 支持自包含对象 JSON Schema。上游没有验证过语法约束解码，格式错误返回 `native_structured_output_invalid`。组合客户端工具或已有原生会话的请求暂不支持 |
| Grammar/Lark/正则约束 | 识别 Codex 的两种 `apply_patch` Lark 文法，以及 RE2 兼容正则 | 网关校验结果，其他 Lark 文法返回参数错误 |
| OpenAI `file_search`、`vector_store_ids` | 明确拒绝 | 需要独立检索后端；可接入提供检索功能的 MCP 服务 |

## 网页资源授权与工具归属

在 2026 年 12 月 17 日的测试中，调用 #17100 共用时 907.51 秒。网页端查询来源 `exa` 时直接返回找不到服务器，随后查询 `Claude Docs`，等待网页授权约 901 秒。两次都有 `approval_key`，仅凭该字段无法判断工具一定需要用户操作。调用 #17104 收到未标记来源的 `fetch_sports_data`，旧网关在收齐参数前终止了生成。

- 网页 `list_mcp_resources` 和 `read_resource_link` 使用网页账号的资源目录。本机服务器使用 Claude Code 声明的 `ListMcpResourcesTool`、`ReadMcpResourceTool` 等。网页端找不到 `exa` 时，不能据此断定客户端也未连接。
- 网关等参数完整后才处理网页授权。原流在 1 秒内自行返回结果时无需应答。仍在等待时，通过原会话的 `tool_approval` 应答一次。旧版的默认拒绝会被上游写成 `user_declined`。核对调用详情中的网关时间线即可区分。应答请求最多等待 4 秒，随后给原流 12 秒确认，失败或已由镜像处理时不重复提交。
- `CLAUDE_WEB_READONLY_SOURCES` 未设置时等同于 `list:Claude Docs,list:visualize`，只允许单次列出两个内置公开目录。显式空值拒绝全部无人值守授权。设置 `list:Claude Docs` 只允许列出该目录。旧写法 `Claude Docs` 同时允许该来源的受限读取。完整名单按逗号分隔，替换默认值。只有工具名、审批键、单次选项、来源和参数严格匹配才可批准。读取仅接受 `skill://`、`resource://`、`docs://` 的受限 URI。带连接器、外部地址、授权警告或额外参数时拒绝。不会保存永久授权。
- 体育数据、插件和技能目录等网页工具按调用 ID 跟踪。没有来源标记、没有客户端注册且名称未知的工具也不会交给客户端，最多等待 12 秒确认。已知体育和目录查询最多等待 45 秒。重复或错配的网页结果会触发协议错误。已注册的同名客户端工具仍按原名执行，显式网页来源优先。

普通请求无需增加模型调用或通用提示词。显式工具搜索只在模型发起搜索时进行匹配。正则使用 RE2，默认忽略大小写，表达式可用 `(?-i)` 区分大小写。BM25 使用本地分词和评分，匹配顺序可能与官方 API 有差异。公开输出格式参考 [Tool search](https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool) 和 [Code execution](https://platform.claude.com/docs/en/agents-and-tools/tool-use/code-execution-tool)。

### V1.5.1 的 low 档验证范围

| 范围 | 核验结果 |
| --- | --- |
| Claude Code 本轮注册的 33 个工具 | 五组真实模型请求，按名称和代表性参数构造工具，原 ID 回传，五组均正常结束。文件操作使用临时样例，消息、代理、定时、计费等通过模拟回执验证 |
| 网页搜索及抓取 | 三种搜索、三种抓取直接调用返回成功。默认动态过滤的 `web_search_20260209`、带访问限制的 `web_fetch_20250910` 实测仍由上游拒绝。保留限制，避免放宽访问范围 |
| 沙盒、客户端和目录搜索 | 真实网页沙盒执行算术并返回 391。转换后的 Bash、编辑、电脑、正则和 BM25 声明均获得真实调用，回传测试结果后正常结束。沙盒结果转换、目录匹配和回执去重另经本地验证 |
| 网页 MCP、体育和目录 | 已在部署版复现长等待或误拦截。修复后的授权应答、错误结果和后续工具通过本地模拟上游验证，仍需部署后核对真实网页行为 |
| 其他边界 | 当前代理把 Chat 和 Responses 转为 Messages。三个接口的原生输出、本地 MCP 服务、结构化输出和 `tool_choice=none` 分别在本地验证。上游对最后一条禁用工具的实测请求返回 429。Advisor 测试由中间代理返回不可用回执，未证实云端执行 |

## 429 排查

先看调用详情中的请求阶段和错误码。`native_accounts_busy`、`native_account_capacity`、`native_capacity` 来自本地并发或会话上限。`native_accounts_cooling_down` 表示账号仍在冷却。`upstream_rate_limited` 配合“请求生成 · HTTP 429”表示网页端在生成前拒绝了请求。流式错误和 `usage_limit` 停止事件另行标记。

展开“工具、异常与续接时间线”中的“上游限制详情”可以查看本次响应的证据。

- **原因**。上游给出明确的结构化分类时，显示并发、每分钟请求数、每分钟 Token 数、请求增速或消费限制。单独的 `rate_limit_error`、`exceeded_limit`、重置时间和 `Retry-After` 都不足以确认订阅额度耗尽。错误文案命中的短语只显示为线索，不参与调度。
- **等待**。分开记录上游响应头 `Retry-After`、`x-should-retry`、错误对象的等待与重置字段、实际冷却来源。如果没有适用的上游期限，普通限流沿用 60 秒本地退避。这个时间只决定网关何时允许再试。新生成受限期间，仍可向已经等待的工具发送原 ID 回执。
- **并发与用量**。原生请求记录同账号其他占位数，其中包括已确认等待客户端回执和正在停止的生成。计数仅反映当前网关进程，正在处理回执的会话可能已经不在等待数内。缓存百分比只取近 15 分钟内的有效读数，附采样时间。上游返回的限流计数和重置时间单列，不能仅凭剩余计数推断命中规则。
- **诊断边界**。只保存白名单字段、数值、时间和上游请求 ID 的不可逆摘要，不记录原始错误文案、响应头全集、凭据或 HTML。网页上游可能缺少部分字段。历史日志无法回填。HTTP 限流头字段参考 [Anthropic API 限流说明](https://platform.claude.com/docs/en/api/rate-limits)，实际可用字段以本次网页响应为准。

### 工具回执后的限额续接

2026 年 12 月 17 日晚的 V1.5.2 测试中，主会话两轮共 39 次客户端调用和 11 次网页内部调用，50 个调用 ID 都有对应结果。最后一次客户端回执是 `mcp__exa__agent_run_status`。随后网页端执行了 5 次内部工具，最后一张插件建议卡片也已返回。

| 调用 | 观测与处理 |
| --- | --- |
| #17377 | Claude Code 和网关记录了两段进度文字、`stop_sequence` 和空停止序列。只读快照中同一助手消息的结束原因是 `usage_limit`。旧版只复查一次，未确认限额时会把已有文字作为成功响应。日志没有保存当时首次复查的响应，无法确定那次读取为何未命中。 |
| #17378、#17379 | 两次追问都在生成前命中原账号冷却。旧版拒绝把 `usage_limit` 作为可核验的历史终点，在选择候选账号前以 `source_turn_not_complete` 暂停。 |

V1.5.3 保留流中明确的用量停止信号。遇到缺少实际停止序列、网页内部工具后直接结束、部分断流等情况，按会话和助手消息 ID 核验原分支。若消息或结束原因尚未保存，3 秒内最多只读查询 4 次。正常正文结束和有明确匹配序列的正常响应不增加查询。窗口提示本身不足以证明当前回答中断。

确认限额且有合适账号时，候选会话先读取历史证据。已有正文需要先匹配末尾文字，网关去掉重合部分后才交付新内容。已保留的旧会话收到独立新消息时，还会检查原分支、截断标记和每一对工具调用与回执。网页目录查询、搜索和建议卡片只保留可核实的文本结果。网页资源查询保留失败或拒绝记录，成功结果仅接受符合公开来源配置的只读调用。授权和沙箱状态不会随记录转移。

若流以空停止序列结束，最后只有网页内部工具且无法核实终态，返回 `424 native_stop_unconfirmed` 或流内错误。网关按原保留策略保存追问位置。工具结果缺失、分支冲突、来源不明或候选未能通过核验时，不自动重放操作。调用详情可查看复查、限额确认和候选验证各阶段。

本次离线验证读取本地日志中的客户端调用和回执，模拟网页工具、快照写入延迟及候选账号响应。未在生产账号重跑工具或触发真实限额。

### 已完成回合后的换号

2026 年 12 月 18 日的工具测试共记录 76 条调用。主会话有 45 次请求，其中 41 次返回客户端工具，2 次正常结束，最后 2 次返回 424。原网页会话的两轮助手消息都以 `end_turn` 结束。41 次客户端工具和 15 次网页内部工具都能按 ID 配对，包含错误和拒绝回执。

| 调用 | 核对结果 |
| --- | --- |
| #18198 | 最后一份客户端回执后，网页返回了 4 张建议卡片的文本结果，随后输出测试汇总并等待确认。最后的 `suggest_web_search_enable` 只提示显示搜索开关。 |
| #18199 | “确认”是独立的新消息。生成请求被上游以 429 拒绝，网关读取原会话时将上述卡片判为 `web_tool_state_not_portable`，尚未选择候选账号。 |
| #18200 | 已命中原账号的冷却记录，未再次向它提交生成请求。原账号仍会作为历史来源显示在失败日志里，核验同一条记录时再次暂停。 |

V1.5.5 在下一条消息到来时复用已有账号查询和流中明确的额度窗口。已知额度耗尽时跳过原账号生成。首次在生成前收到明确用量拒绝时，也会核验原分支。普通临时限流不触发连续换号。正常完成的请求不增加用量探测、会话快照查询或提示词。

只有名称、来源、参数、调用 ID 和完整文本结果符合规则的网页查询与建议卡片才能作为历史证据。网关不会据此开启网页功能、转移授权或重放工具。原会话独有的操作不会被改写为本地调用。本次 Claude Code 声明的 33 个工具中没有 `end_conversation`，换号无法代为结束原网页会话。

候选账号在创建会话前和生成前分别检查可用额度，读完记录并返回有效内容后才接管。记录省去已完成快照的私有思考和时间戳，按同一调用的已核实回执引用重复的技能说明和系统更新。调用详情时间线显示原账号跳过生成、历史核验、候选尝试和验证结果。证据不完整时仍会暂停。

离线按消息哈希还原 45 次主请求，使用模拟网页工具、上游流和候选响应，覆盖首个 429、已知限额、SQLite 恢复、连续换号与防重放。相同样本中，仅回执去重一项将恢复记录从 178,674 字节缩至 138,184 字节。该数字衡量模拟记录的 UTF-8 大小，不代表线上耗时或模型计费。未向生产账号重发测试。

## 直接搜索的限制

Claude Code 的本地 `WebSearch` 会向网关另发一条 `web_search_20250305` 请求。2026 年 12 月 17 日的同模型对照中，网页 `web_search_v0` 声明只带类型和名称时返回 200，单独加 `max_uses` 或 `allowed_domains` 都返回 400。网关在发送前拆分 API 控制项，保留原来的工具定义用于会话校验。动态过滤和程序化调用仍保留原声明。

- `max_uses` 必须是正整数。网关按网页返回的搜索调用计数，包括失败的尝试。工具回执和 `pause_turn` 续接沿用同一份计数，新用户轮次重新计数。到达上限后再出现搜索调用时，网关停止交付并报告 `max_uses_exceeded`。
- `allowed_domains` 和 `blocked_domains` 只能选一项。使用 ASCII 域名，可带路径前缀及路径中的 `*`，例如 `code.claude.com/docs`。域名包含其子域名。网关仅为显式筛选的搜索加入本轮 `site:` 或 `-site:` 条件，在交付前核验结构化来源和网页引用。出现越界或无法核验的来源时停止交付并报告 `native_web_search_scope`。
- 响应头 `X-Native-Web-Search-Limits: gateway` 和后台调用详情标识网关校验。网页端自行执行搜索，网关收到事件时上游可能已经访问站点并消耗额度。此机制无法提供网络隔离、计费硬上限或对自由文本中所有链接的过滤。需要上游强制限制时请使用支持该控制项的服务。官方定义见 [Web search](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-search-tool) 和 [Server tools](https://platform.claude.com/docs/en/agents-and-tools/tool-use/server-tools)。

网页端与 Claude Code 的 MCP 服务列表相互独立。网页资源工具找不到本地服务器时，上游自行处理错误，网关继续读取原流。只有客户端声明的同名工具才可交给本地执行，网页资源请求不会改写为 `ListMcpResourcesTool`。Claude Code 返回的目录枚举未启用提示会原样回传。

## 工具选择与会话

默认采用 `auto`。`tool_choice: "none"` 或 `{"type":"none"}` 会跳过远程 MCP 发现并清空提交的工具描述符。已有生成在等待工具回执时不能删除活动工具。独立 JSON 输出依赖网关内部工具，不能与 `none` 同用。强制指定工具或强制调用会返回 400。工具选择语义参考 [Claude 工具定义](https://platform.claude.com/docs/en/agents-and-tools/tool-use/define-tools)。

使用 Responses 的 `previous_response_id` 开启新用户轮次时，工具与指令需按需重发。其余入口用会话头续接时可以省略相同配置。独立远程服务按请求并行发现，工具定义仍按声明顺序合并，工具执行保持原顺序。

## 工具变更与等待期限

`native.10` 将网页 `tool_use_block_update_delta` 当作诊断显示信息：即使出现新的字段，也不能修改工具 ID、名称或可执行参数；真正参数仍由初始 `input` 与 `input_json_delta` 提供。已完成块的迟到状态/摘要允许消费，不重新打开公开 API 块。单块保留最近 16 次显示更新，单 completion 最多记录 4096 个已结束块。

客户端工具在 `content_block_stop` 后验证为完整 JSON 对象，再交付标准 start/delta/stop；大参数按最多 16 KiB 的 UTF-8 字符边界分片。文本仍正常流式输出。这样会推迟客户端看到工具参数的时间，但不会交付尚未验证的半截可执行调用。没有新增提示词工具封装。

失败、取消和过期清理使用与原 completion 匹配的 `completion_request_id` 调用 `stop_response`，单次最多等待 5 秒；正常退出等待有界清理完成。正常工具交付保持原连接。上游拒绝停止或进程被强制杀死时仍可能存在残留生成，日志会说明停止未确认。

Claude Code 可以在模型生成或本地工具执行期间继续发现 MCP 工具。网关允许在工具结果回传请求中新增工具、重排数组及修改工具描述、`cache_control`、`eager_input_streaming`；原调用 ID 和结果继续送到原 completion。新增定义会保存至下一次 completion，不能在已经启动的上游流中即时启用。

活动工具的 schema、调用权限、执行器（客户端或远程 MCP）及 MCP 连接身份在等待结果期间固定。此类变更返回 409 和 `x-should-retry:false`，需按原定义回传结果后在下一 completion 修改。省略 `tools` 继承会话工具，显式 `tools: []` 在新 completion 清空。完整结束后的普通用户轮次可以替换工具和 system。

每次 API 生成有 20 分钟期限。成功交付工具后，上游连接留给后续回传，待回执/暂停会话空闲 60 分钟时回收，普通已完成会话仍为 5 分钟，并受上游自身的工具结果等待期限约束。此前的真实网页记录曾显示上游等待期限为 4 分钟，网关的本地期限不能保证上游连接持续存活。批准提示、断线、网关重启或 Render 休眠期间失去的活动流需要重新开始。

已完成的回合立即释放生成名额。关闭「用完自动删会话」时，SQLite/Turso 保存 API 密钥摘要、原账号、网页会话、上游完成位置和最近的工具调用 ID。空闲回收、容量回收或重启后，普通追问凭历史工具 ID 或响应头 `X-Native-Session-ID` 重新打开同一网页会话。冷恢复时客户端仍需提供原 system 和工具定义，也可在新回合显式变更它们。从 `v1.4.2` 起，网关用已交付指令的长度及摘要核对前缀，匹配的内容沿用网页历史。带续接记录但缺少摘要的旧会话会重新发送调用方提供的指令。恢复仍取决于上游会话、模型及账号可用。

后台调用详情的工具会话 ID、网页会话链接和本轮结束原因可将 API 请求与镜像历史对应。旧日志未记录这些字段，无法追补；若启用了完成后删除网页会话，历史链接也可能已失效。

只读会话页直接读取工具输入、结果及失败详情。网关在当前进程中按 API 密钥保留 15 分钟的活动流失败原因。三个接口默认用 422 报告已丢失或失败的会话与已消费的回执。识别出的 Claude Code 请求在原会话丢失时返回 424 `native_session_lost`，提交过期回执时返回 400 `native_result_replayed` 并标记不可重试。已确认的旧回执不再提交，正在等待的调用保留。暂时忙碌仍返回 409。

生成前的上游限制可返回 `429 upstream_rate_limited`。已接收工具回执后确认额度耗尽时，先按[工具回执后的限额续接](#工具回执后的限额续接)核验。无法安全续接时返回 `424 native_quota_paused`，其他无法继续的工具回执可返回 `424 native_tool_result_paused`。已开始的响应使用流内错误。暂停响应标记为不可重试，失败记录有效期内同一回执不会再次提交上游。

Claude Code 的 `SubagentHandback` 和已识别契约的 Claude Agent SDK `StructuredOutput` 在本地交付报告后可结束该轮子代理运行。独立的协调者消息与成功回执一起到达时，网关先提交回执并停止原生成，然后以该消息开启同一网页会话的新回合。只有回执时继续读取原流。交接审查实测可能耗时约 60 秒，因此 `SubagentHandback` 等待回执的宽限期为 75 秒，`StructuredOutput` 保持 45 秒。宽限期后仍无回执时，下一次清理会停止对应上游生成。普通同名工具保持通常等待期限。

网页接收器每次接受一份 `tool_result`。从 V1.5.5 起，Claude Code 有效的独立系统更新在最后一份回执的工具输出之后单独传递。其他客户端仍使用前置上下文块。普通回执按原格式提交。同一条消息中紧跟回执的用户文字保留在回执之后。若受支持的终止型工具同时收到独立的新用户消息，当次追加的系统说明随新轮次发送一次。网页接收器的单一回执字段限制了可表达的角色优先级。

Claude Code 2.1.310 既会发送带标签的提醒，也会在 `messages` 中单独发送无标签的 `system` 消息。V1.5.5 同步处理本轮、历史和恢复记录，区分固定催报、模式切换、后台通知、技能说明及真实问答。详见[客户端附加内容清单与离线验证](CLAUDE_CODE_CONTEXT.md)。

v1.4.15 只对已识别的 Claude Code 回执检查独立附加块。完整匹配的静默提醒与剩余预算计数不再作为任务信息传递。文件变化、MCP 说明和带计数的占位符约定保留在输出之后，标为客户端上下文。真实用户文字、工具输出内的同名标签和混合指令均保留。可执行参数只在对应工具块完整且校验通过后交付。详见[本轮证据与兼容边界](ULTRACODE_1415.md)。

网关在已识别的 Claude Code 系统指令中清理独立的 `<total_tokens>数字 tokens left</total_tokens>` 计数元数据，保留工具正文中的同形文本。已生效的旧指令继续校验，真实的旧指令改写及活动档位变化仍返回 409。Messages 的 `clear_at` 和结构化系统工具变更需要网页上游支持，当前会显式拒绝。

三种入口均优先采用显式 `is_error`，包括 `false`。Claude Code 经 Chat Completions 或 Responses 转发时，回执可能只剩文字。网关按本轮工具名、调用 ID 和已知的本地错误格式识别缺失的标志。分类器拒绝和工具正文原样交付。

## Claude 服务端工具示例

向 `/v1/messages` 发送以下结构。模型使用号池 `/v1/models` 返回的 ID。

```json
{
  "model": "从模型列表选择",
  "max_tokens": 2048,
  "messages": [{"role": "user", "content": "搜索 Python 官方文档，然后读取相关页面。"}],
  "tools": [
    {"type": "web_search_20260209", "name": "web_search", "allowed_callers": ["direct"]},
    {"type": "web_fetch_20260209", "name": "web_fetch", "allowed_callers": ["direct"]}
  ],
  "stream": true
}
```

服务端调用不应要求客户端提交结果。网关会等待同一上游连接上的结果和最终回答。若上游返回 `pause_turn`，将返回的 assistant 内容追加到历史，并携带 `X-Native-Session-ID` 再请求；网关只允许真实暂停中的会话如此续接。上游返回的容器 ID 可以随同会话回传，不能跨会话使用。

Anthropic Messages 保留服务端内容块、引用、结果错误和文件标识。Claude.ai 浏览工具的 `tool_result` 会按原调用 ID 映射为 Messages 的 `web_search_tool_result` 或 `web_fetch_tool_result`。网页只返回来源元数据时，抓取结果使用 `native_content` 携带该元数据。上游未报告 `usage.server_tool_use` 时，按本次公开响应实际包含的搜索和抓取调用计数。Responses 的搜索、打开网页、代码执行和 MCP 活动在对应的 output item 上提供 `native_content`。Chat Completions 通过 `native_content` 提供原始服务端活动和引用块，普通文字与客户端调用通过标准字段返回。

网页文件引用会保留，但没有实现官方 Files API 的上传、下载和跨容器文件管理。若上游没有返回容器 ID，OpenAI 兼容输出会标记 `native_container_unavailable`，不会生成假容器 ID。

## Codex 与 DEEIX

在 Codex 的模型提供商配置中，将网关地址带 `/v1` 作为 `base_url`，使用 `wire_api = "responses"` 和 `supports_websockets = false`。需要网页搜索时，可设置顶层 `web_search = "live"`，客户端随工具发送 `external_web_access: true`。网关收到 WebSocket 升级请求时返回 Codex 用于切换到 HTTP 的 `426`，并在调试日志记录本次协商。 [Codex 配置参考](https://developers.openai.com/codex/config-reference/)

后台 #1986 与 Codex 本机记录对应。它同时声明了 Lark 格式的 `apply_patch`、一个叫 `tool_search` 的客户端函数及实时网页搜索。补丁用原生函数参数承载，并校验完整输入后返回 `custom_tool_call`。Codex 按原 ID 执行和回传，Claude.ai 的解码能力决定模型如何生成参数。 [Codex 的补丁工具源码](https://github.com/openai/codex/blob/main/codex-rs/core/src/tools/handlers/apply_patch_spec.rs)

DEEIX 选 Messages 协议，模型配置同时启用网页搜索和网页抓取即可发送上述两个声明。最小抓取实测 #2102 只声明了网页浏览工具，Claude.ai 执行了 `web_fetch` 并返回指定页面。#2099 在增加官方版 `web_fetch_20260209` 声明后返回 400，旧版 `web_fetch_20250910` 在独立实测中也返回 400。新版利用同一个已验证的浏览工具承接这两个操作，并输出 DEEIX 用于关联结果的 `*_tool_result` 类型。 [DEEIX 的 Anthropic 适配器](https://github.com/DEEIX-AI/DEEIX-Chat/blob/main/backend/internal/infra/llm/anthropic.go#L1254-L1312)

当前部署的 Claude.ai 拒绝 `code_execution_20260120`、Regex 和 BM25 的独立声明。混合请求会先提交完整工具组合。遇到开始生成前的 HTTP 400 `invalid_request_error` 时，含直接浏览的请求可保留原生浏览和客户端工具重试一次。工具描述符已配置部署覆盖，或请求含延迟加载及程序化调用依赖时，保留原有约束。重试成功后可在 `X-Native-Tools-Omitted` 响应头和详细日志查看实际省略的工具。上述可选工具的执行需要上游支持。工具搜索还需要可延迟加载的候选工具，`advisor` 需要与执行模型相容的 `model`。 [Anthropic 工具搜索](https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool) · [Anthropic Advisor](https://platform.claude.com/docs/en/agents-and-tools/tool-use/advisor-tool)

### 网页搜索模式与思考强度

V1.5.4 中，直接 `web_search` 默认偏好 `extended`。需要普通搜索时，在搜索工具声明上设置 `"mode": "standard"`。显式指定的 `standard` 或 `extended` 优先。调用详情中的「网页搜索偏好」说明本轮使用的配置，每次服务端工具调用的 `input.mode` 记录网页实际选择。同一轮可能出现不同模式，网关不会补写模式或为改变模式而重试。

| 请求中的工具 | 省略 `mode` 后的行为 |
| --- | --- |
| DEEIX 的 `web_search_20260209` 或 `web_search_20260318`，仅允许 `["direct"]`，无 `response_inclusion` | 走原生浏览工具，偏好 `extended` |
| Claude Code 单独发出的 `web_search_20250305`、`web_search_v0`，以及转换到直接搜索的兼容别名 | 偏好 `extended`，继续执行原有次数和域名限制 |
| 新版搜索省略 `allowed_callers`、显式程序化调用、需要上游保留的特殊选项或其他网页描述符 | 保留原调用契约，不追加默认偏好 |
| 仅 `web_fetch`、本地 `WebSearch`、自定义同名函数、MCP 或 `tool_choice=none` | 不追加搜索偏好。Claude Code 后续发到网关的独立搜索按上面的规则处理 |

网页端曾在工具声明携带 `mode` 时返回 400。网关仅在生成前附加一条短指令。相同系统指令和默认配置可沿用已有会话，包括从保存的会话恢复。工具回执和 `pause_turn` 不重复发送。系统指令变化、重新启用或从显式模式切回默认时会再次提示。若观测到默认偏好下仍用了 `standard`，在下一轮直接搜索时重新提示。创建会话已明确回显启用浏览时，网关可省去重复的设置请求。

模式偏好不调整客户端的推理强度、模型或工具次数。新版搜索省略 `allowed_callers` 时，官方 API 默认通过代码执行动态筛选结果。网页端能否接受该声明取决于上游，项目曾测到 400。参见 [Web search](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-search-tool) 和 [Web fetch](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-fetch-tool)。

**12 月 18 日复核**　后台 #17842 和只读上游快照显示，DEEIX 声明了五个工具，搜索使用 `web_search_20260209` 和 `["direct"]`，未指定模式。修改前三次搜索依次为 `standard`、`standard`、`extended`，各有 9 条来源。快照正文有 11 处引用，网关记录的同一正文引用数组为空。原始事件流未保存在日志中。

本地按上述工具组合模拟了请求和流式响应。无系统指令的首次默认提示增加 86 字节，按本地分词器估计约 18 个输入 token，默认偏好沿用时增加 0 字节。已验证三种接口的流式和非流式输出、显式覆盖、会话恢复及域名限制。未在部署站重跑，实际搜索质量、延迟和用量仍取决于网页端。

对于已声明的网页搜索和抓取，网关按同一文本块中的 UUID 配对 `citation_start_delta` 和 `citation_end_delta`，保留网页返回的标题、链接和分组来源。仅对已闭合的引用计算字符区间，不生成来源摘录或加密索引。启用搜索域名限制时，分组内每条来源也要通过校验。引用缺失时不额外读取会话。

### 镜像调用日志

本轮 #2094 和 #2095 是同一网页会话的 `composer_notices` 和历史读取。两条都来自 `claude.ai` 的 `not_found_error`。使用原账号打开后台只读快照时同样返回 404。上游日志能确认会话当前不可读，具体不可读的原因没有返回。新版将这两个有明确会话标识的只读请求从模型调用日志移出。浏览器和后台只读页保留正确状态。原先已识别的 MFA、Stripe 账单和 Claude Code 设置读取仍按同类规则处理。

前次调查的 4 条 `completion` 409 都指向同一个网页会话，其中 3 条出现在 Write 参数生成和等候回执期间。该会话的 Write 回执最终成功，助手以 `end_turn` 结束，409 的具体拒绝原因仍需上游提供。真实生成失败继续进入调用日志。

当前 Render 版本用于确认上游行为。本地新版回归验证搜索与抓取的组合、兼容重试、结果关联及镜像只读审计。

## 网页协议覆盖配置

抓取走实测可用的 Claude.ai 浏览工具。其他服务端工具保留版本化定义，部署者可用 `CLAUDE_WEB_TOOL_OVERRIDES` 指定已验证的网页类型与会话设置。

下面演示已使用的直接搜索配置。

```json
{"web_search":{"type":"web_search_v0","settings":{"enabled_web_search":true}}}
```

允许的键为 `web_search`、`web_fetch`、`code_execution`、`tool_search_tool_regex`、`tool_search_tool_bm25` 和 `advisor`。每项的 `type` 必填；`settings` 合并到该会话 PUT 请求。可选 `server_names` 是经实际网页事件确认的服务端子工具名列表，避免将云端子工具误当成客户端工具。该配置由部署者设置，上游拒绝时返回原生调用的错误。

## 远程 MCP

同时收到 `content` 和 `structuredContent` 时，若无注释的文本块已包含同一份完整 JSON，网关向模型交付一份工具原文。比较允许 JSON 排版空白有差异。数字、字符串内容、键顺序、附加说明或注释有变化时保留两份信息。JSON 和 Streamable HTTP 的 SSE 结果均可在 4 MiB 的读取预算内返回。

Responses 请求可使用：

```json
{
  "type": "mcp",
  "server_label": "my-tools",
  "server_url": "https://你的MCP服务/mcp",
  "authorization": "该服务的访问令牌",
  "allowed_tools": ["search_documents"],
  "require_approval": "never"
}
```

放入 `tools` 数组即可。令牌只发送给指定 MCP 服务，不进入模型工具定义。只有公共 HTTPS 地址可用；不跟随重定向，不连接本机或私有地址。工具发现最多 8 个服务器、每服务器 128 个工具，单轮最多自动执行 16 次 MCP 调用。不实现旧 HTTP+SSE 传输、OAuth 登录、人工批准交互、延迟加载或服务端请求客户端能力。

Messages 请求支持 `mcp_servers` 的 `type: url`、`name`、`url`、`authorization_token` 和 `tool_configuration`。可结合 `mcp_toolset` 的 `mcp_server_name`、`default_config.enabled` 与 `configs` 控制工具范围。自动执行意味着客户端已经通过配置授权这些工具；OpenAI 格式必须显式写 `require_approval: never`，不会擅自忽略默认批准要求。

## 自由文本工具

Responses 工具定义示例：

```json
{"type":"custom","name":"run_script","description":"执行脚本并返回结果","format":{"type":"text"}}
```

客户端收到 `custom_tool_call`，使用 `custom_tool_call_output` 和原始 `call_id` 回传。Chat 支持对应的嵌套 `custom` 格式。上游仍是 JSON schema 的单字符串参数，网关负责格式转换；使用此桥接或 MCP 时，响应头有 `X-Tool-Compatibility: gateway-bridge`。

## 逐项验收

用真实客户端为每项工具独立发起请求，检查匹配的结构化调用、结果和最终回答。代码执行可用短算式核对真实工具结果。用原生调用 ID 关联工具调用及其结果。

`GET /v1/native/capabilities` 返回这版网关的静态能力清单，需要网关 API 密钥。它不是账号权限探测接口。

`response_format`、`output_config.format` 和 Responses `text.format` 中的 JSON 约束格式没有经过验证的网页解码通路，返回 400，不将 schema 包进提示词。纯文本格式以及 `output_config.effort` 仍接受。`/v1/usage`、`/api/usage/token` 不提供购买余额，鉴权后返回 501；客户端应关闭余额探测，估算 token 与账号配额窗口在后台查看。

## 协议依据

- [Clove 网页搜索转换](https://github.com/Huan-zhaojun/clove/blob/main/app/processors/claude_ai/claude_web_processor.py) 和 [会话搜索开关](https://github.com/Huan-zhaojun/clove/blob/main/app/core/external/claude_client.py)。
- [Claude 服务端工具](https://platform.claude.com/docs/en/agents-and-tools/tool-use/server-tools)、[搜索](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-search-tool)、[抓取](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-fetch-tool)、[代码执行](https://platform.claude.com/docs/en/agents-and-tools/tool-use/code-execution-tool)。这些官方文档描述 API，不能单独证明网页私有接口支持同一参数。
- [电脑操作的客户端环境要求](https://platform.claude.com/docs/en/agents-and-tools/tool-use/computer-use-tool)。
- [MCP Streamable HTTP 规范](https://modelcontextprotocol.io/specification/2025-03-26/basic/transports)。

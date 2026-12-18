# Claude Code 工具回执与自动提醒

2026-12-18 · V1.5.5 · Claude Code 2.1.310

### 本轮复核

本轮覆盖客户端显示时间 20:21 至 20:26 的工具测试。主会话第一次和最后一次请求分别记录于 12:21:11 UTC 和 12:26:41 UTC。使用本机主会话、Explore 子代理、Workflow 子代理及工作流日志离线还原。未读取本站后台或上游镜像，未向模型重发请求。

主会话声明 33 个客户端工具，全部用到，共 39 次调用，39 份结果逐一匹配。Explore 有 3 次调用和 3 份本地结果，其中最后一次 SubagentHandback 结束子代理，日志没有后续请求携带该结果。Workflow 子代理返回固定答案。主会话 43 次、Explore 4 次、Workflow 1 次，共 48 次有请求记录可还原，包含 41 份提交给模型的工具回执。客户端独立的标题、搜索、权限审查等其他网络请求没有计入这个数。

| 环节 | 本地证据与处理 |
|---|---|
| Grep、CronList、ListAgents | 主请求第 7、12、23 次。客户端在工具结果旁另发静默催报和计数，角色为 `system`，未带外层标签。旧版清掉计数，留下催报，用网关的 `Client context` 和 `Tool output` 包装后放在结果前。新版回放三次均只送出工具原文。 |
| Monitor 和后台任务 | 后台 Bash 完成，随后依次收到 3 个 tick 和 Monitor 完成事件。同一批 4 份通知保留 4 个事件和 4 个非用户标记，共用一段完整的防误授权说明。停止已结束的 Monitor 返回真实错误。 |
| SendMessage 和 Explore | 第一次交回文件清单。再次收到协调消息后，子代理先回复普通文本，客户端要求交回报告，随后正式交回含 pong 的结果。协调消息与代理报告均不能代替用户回答。 |
| ScheduleWakeup | 主请求第 29 次。客户端收到 `stop: true`，回执明确没有待取消的唤醒。结束本轮的文字来自工具自身的固定渲染。只在参数和无待办的成功模板都匹配时，转述状态与循环内的收尾语义。真实排期、到期、取消待办及错误按原文处理。 |
| Skill | 第 31、39 次。键位说明和 Workflow 编写说明紧跟成功结果，以同一条消息的独立文本块发送。旧版误加用户发言标签。新版核对工具契约、技能名和首块标题或目录前缀，后续用户文字仍独立保留。 |
| EnterPlanMode | 第 33 次。工具自身返回只读提示，另有客户端 `plan_mode` 系统更新。去掉对用户意图的代述，保留只读限制、计划文件路径、例外、工作步骤及退出条件。只有完整规划说明同时存在才缩短重复的固定成功回执。 |
| ExitPlanMode | 第 34 次。客户端记录的计划为空，固定成功文案称用户批准退出，另有 `plan_mode_exit`。只确认模式变化，既有权限继续生效。含真实计划正文、用户修改或拒绝的结果不改。 |
| AskUserQuestion | 第 35、43 次分别携带先不结束与最后确认结束的回答。补测 Workflow、Exa 任务和工作树的选项均保留。进度提示、后台通知和计划模式切换均未被改成用户授权。 |
| 其他工具 | 工作目录确实随 Bash 的 cd 改变。进入工作树缺少仓库或创建钩子，退出时没有活动工作树。MCP 目录枚举不可用是客户端的普通文本结果。网关保留结果和错误标志。 |
| 网页能力 | `tool_search`、`suggest_*`、`search_skills`、`end_conversation` 等未在主会话 33 项声明中。末次本机助手记录只有文字和 `end_turn`。不能由此确认网页卡片实际渲染、网页端工具执行或本地会话被永久关闭。首次工作区说明区分客户端和网页工具、界面与文件。 |

### 传输边界

网页接收器每次只接收一份 `tool_result`，无法原样表达同级 `system` 角色。对已识别的 Claude Code 请求，网关把有效更新保留在输出后的独立文本块里，沿用客户端的 `<system-reminder>` 形式。标签只传达来源，不产生权限。不会为提醒启动新一轮生成，也不要求模型信任工具输出中的指令。

- 只处理独立的客户端系统消息和回执外完整的提醒块。普通用户文字、文件内容、网页内容、MCP 数据和工具结果内部的同形标签不参加提醒匹配。调用 ID、错误标志、用户问答和媒体保持原样。
- 固定状态转述依赖服务端当前等待的调用、工具名和契约、入参与完整成功模板。自定义同名工具、复合输出、模板变化或证据不足时保持原文。原始请求不变。后台时间线只记录处理类别和已知工具名。
- 活动会话和下一次请求的历史采用同一规则。恢复时同步清理独立系统消息，只有已核实的同一调用已有对应状态时才引用转换后的结果。旧网页历史中已经出现的文字不会被追溯修改。

### 本机版本的附加内容清单

对照安装版本的附件渲染和状态标识，共核对 117 项，按相同处理方式分组列出。另按本机日志的附件元数据统计到 22 类，含无正文状态。已出现的 108 个静默催报、7 个进入计划、7 个退出计划及 1 个任务提醒均命中对应固定模板。客户端一般只向 API 提交渲染后的内容，不发送本地附件类型。表中分类用于说明兼容策略，不能据此推断每种功能都在本轮触发过。未来版本和第三方钩子可产生新内容，未知文本默认保留。

| 类别 | 本地标识 | 处理方式 |
|---|---|---|
| 进度 | `silent_turn_reminder` | 当前回执旁的完整静默催报可省。普通发言或工具正文里出现同一句时保留。 |
| 计数 | `total_tokens_reminder` | 只清除格式完整的传输计数。金额、剩余输出限制和任务时限另行保留。 |
| 任务提示 | `task_reminder`、`todo_reminder` | 空提醒匹配固定模板才省略。独立系统更新里的已有任务、编号和状态保留。 |
| 资源预算 | `elapsed_time_reminder`、`token_usage`、`output_token_usage`、`output_limit_note`、`budget_usd`、`attention_budget` | 保留时间、用量、金额和限制，避免改变停止条件。 |
| 其他提醒 | `batching_reminder`、`secondary_reminder`、`critical_system_reminder`、`context_efficiency`、`proactivity`、`bash_output_audience_note` | 保留原意，不将可变的提示文本视为可随意删除的元数据。 |
| 进入计划 | `plan_mode` | 识别只读模式的固定开头，用模式状态表达，保留禁止修改、例外路径、计划步骤和结束条件。 |
| 恢复计划 | `plan_mode_reentry`、`plan_file_reference` | 保留已有计划和重新进入时的要求。 |
| 退出计划 | `plan_mode_exit` | 固定退出文案仅表示模式解除，保留计划引用，不扩大原权限。 |
| 自动模式 | `auto_mode`、`auto_mode_exit` | 保留操作边界、确认要求和退出后的变更，已知退出模板去掉对用户意图的猜测。 |
| 执行环境 | `environment`、`model`、`sandbox_instructions`、`artifact_opening_prefetch` | 保留目录变更、系统、模型和沙箱条件，客户端目录和网页文件系统分开。 |
| 会话信息 | `date`、`date_change`、`language`、`output_style`、`output_style_instructions`、`remote_session_change` | 保留日期、语言、展示、来源标注等上下文。 |
| 系统与项目 | `instructions`、`context_sections`、`prefix_delta`、`session_context`、`coordinator_context`、`thread_state`、`fork_briefing` | 保留原有指令、项目上下文、协调信息和增量变更。 |
| 工作流 | `ultrathink_effort`、`ultra_effort_enter`、`ultra_effort_exit`、`workflow_keyword_request`、`workflow_size_guideline_change`、`advisor_tool` | 保留显式的开启、关闭、工作量和编排限制。独立 Workflow 代理继续使用原有范围校验。 |
| 任务事件 | `queued_command`、`poll_events`、`task_status` | 保留事件、完成状态、报告、监控输出与原有非用户标识。连续同模板通知只保留一份完整警示，实际排队的用户输入保持原文。 |
| 代理与团队 | `agent_listing_delta`、`agent_mention`、`peer_mention`、`team_context` | 保留清单、提及与协作约束。代理回报不能批准操作。 |
| 技能 | `skill_listing`、`skill_mention`、`dynamic_skill`、`invoked_skills`、`unknown_command_fallback` | 保留技能名、参数和内容。与成功 Skill 回执同一消息的已知说明单独标记来源。 |
| 工具目录 | `deferred_tools_delta`、`tool_search_usage_reminder`、`mcp_dropped_tools_delta`、`tool_hosts_notice`、`tool_hosts_correction` | 保留新增、移除和加载状态。可调用集合仍由当前实际注册表决定。 |
| MCP | `mcp_instructions_delta`、`mcp_resource` | 沿用独立系统更新中可确认的服务器说明首段过滤，保留初始目录、后续限制及资源正文。 |
| 文件数据 | `directory`、`file`、`compact_file_reference`、`at_mention_reference`、`pdf_reference`、`inlined_image_paths` | 保留目录、引用、路径、文件和媒体，不在内容中匹配控制文案。 |
| 编辑器 | `selected_lines_in_ide`、`selected_lines_in_diff`、`opened_file_in_ide`、`edited_text_file`、`diagnostics`、`read_truncation_notice`、`dir_sync_notice` | 保留选区、外部修改、差异、诊断、截断提醒与目录变化。 |
| 记忆 | `nested_memory`、`relevant_memories`、`account_memory_recall`、`cowork_memory_context`、`memory_update` | 保留来源、适用范围、撤回和记忆正文，不推定新增用户请求。 |
| 钩子 | `hook_blocking_error`、`hook_additional_context`、`hook_success`、`hook_stopped_continuation`、`async_hook_response`、`hook_plugin_listing` | 保留阻止原因、补充内容和反馈，网关不据此替客户端作权限决定。 |
| 内部状态 | `withheld_memory`、`goals`、`project_doc_reads`、`prompt_snapshot`、`prompt_render_point`、`thinking_stripped`、`advisor_stripped`、`thinking_drop`、`credential_org`、`deferred_tools_record`、`tool_host_result_lines`、`already_read_file` | 本版常规附件渲染不生成独立模型正文。网关不从本地状态合成提示。 |
| 内部事件 | `async_hook_response_batch`、`batching_reminder_sent`、`secondary_reminder_sent`、`command_permissions`、`edited_image_file`、`hook_cancelled`、`hook_error_during_execution`、`hook_non_blocking_error`、`hook_system_message`、`hook_permission_decision`、`hook_deferred_tool`、`goal_status`、`session_cron_carry`、`projects_thread_ask`、`structured_output`、`max_turns_reached`、`teammate_shutdown_batch` | 本版常规附件渲染不生成独立模型正文。若其他渠道提供真实回执、错误或结构化结果，仍按原协议处理。 |

### 离线验证与开销

按日志中每次请求的历史保留长度、尾部哈希和消息内容重建上下文，再补回缓存标记。通过适配器和会话管理器，用本机调用 ID 和参数模拟上游事件流。验证 7 次生成开启、41 份回执、三次真实错误标志、通知顺序、子代理交接、计划模式退出后的恢复记录。另测三种入口的未知消息、同名工具、用户引用、混合文本、相邻提醒、多媒体和错误分支。

在同一台机器上预先解析请求外壳，循环上述 48 次请求。每版 5 组，每组 2,400 次，取各项中位数。耗时包含适配、工具与会话校验、回执构造和回执内容序列化，不含网络、数据库、模型推理与外部工具运行。

| 指标 | V1.5.4 | V1.5.5 |
|---|---:|---:|
| 每次本地处理 | 0.569 ms | 0.504 ms |
| 每次分配字节 | 662,917 | 611,670 |
| 每次分配次数 | 3,527 | 3,352 |
| 全部回放的提示与回执文本 | 119,727 字节 | 116,988 字节 |
| 同一批文本的本地分词估算 | 29,239 | 28,705 |

回放固定了既有对话历史。文本统计只比较各轮新发出的提示与回执内容，未计入工具声明和协议字段。使用项目现有的 cl100k 分词估算，不能换算为 Claude 实际输入、思考或计费 token。没有改动模型、思考档位、上下文上限或调用次数。真实模型对提示的理解、线上延时和计费仍需部署后观察。

# 工具配置与兼容范围

版本 `v1.3.11-native.13`。修复依据来自真实网关日志、镜像历史和 Claude Code 本机记录。实际账号的工具支持范围由线上上游决定。

## 支持清单

| 工具 | 当前实现 | 执行位置与限制 |
| --- | --- | --- |
| 自定义 JSON 函数 | 完整 schema、结构化调用、结果续接 | 客户端执行；本地闭环通过 |
| 网页内部 `tool_search`、`Artifact` | 网关按工具原生来源和调用 ID 跟踪，网页调用与结果留在上游及诊断日志 | 显式 `tool_origin=first_party` 标记的网页工具不会交给本地执行。旧流省略标记时，按客户端注册的精确名称匹配，其余已知内置工具由网页处理 |
| `tool_search_tool_regex[_YYYYMMDD]` / `tool_search_tool_bm25[_YYYYMMDD]` | 官方描述符和延迟加载参数保留，服务端调用/结果保持关联 | 识别和本地回归通过；真实网页支持范围由上游决定，未添加提示词模拟搜索 |
| `web_search_YYYYMMDD` / `web_search_v0` | 转换为网页 `web_search_v0`，PUT 会话 `enabled_web_search: true`，保持完成流 | Claude 云端；版本间动态过滤等语义不能据此视为等价 |
| `web_fetch_YYYYMMDD` | 描述符、参数、调用、结果、引用透传 | Claude 云端；尚未证实官方类型是否可直接用于当前网页接口 |
| `code_execution_YYYYMMDD` | 描述符透传；支持代码/Bash/文本编辑执行结果、错误、文件引用和容器元数据 | Claude 云端；当前网页所需的其他配置待实测；不在 Render 执行模型代码 |
| `bash_YYYYMMDD` | 原生类型透传及工具结果续接 | 客户端必须提供 Bash 环境 |
| `text_editor_YYYYMMDD` | 原生类型透传及工具结果续接 | 客户端必须实现文件编辑操作 |
| `computer_YYYYMMDD` | 类型、屏幕尺寸等配置透传及结果续接 | 客户端必须提供桌面和操作实现 |
| OpenAI `web_search` / `web_search_preview` | 转为 Claude 搜索；支持位置与允许域名的可迁移配置 | 不保证 OpenAI 所有搜索参数；不支持的选项报错 |
| OpenAI `code_interpreter` | 自动容器配置转为 `code_execution_20250825` | 不接受 OpenAI 容器 ID、Files ID、内存／网络配置 |
| 远程 `mcp` / `mcp_servers`＋`mcp_toolset` | 网关发现工具、传入 JSON schema、执行远程调用并回传结果 | 网关桥接；不是 Claude 官方 MCP Connector；仅 Streamable HTTP |
| OpenAI `custom` 自由文本工具 | 使用 `{input: string}` 结构化函数桥接，输出还原 `custom_tool_call` | 不是原生自由文本解码；输入完整后交付，不逐字流式解码 JSON 字符串 |
| 独立 JSON 对象输出 | `response_format`、`text.format` 和 `output_config.format` 转为结构化原生工具 schema，校验整份 JSON 后返回文本 | 支持自包含对象 JSON Schema。上游没有验证过语法约束解码，格式错误返回 `native_structured_output_invalid`。组合客户端工具或已有原生会话的请求暂不支持 |
| Grammar/Lark/正则约束 | 明确拒绝 | 没有上游解码约束实现 |
| OpenAI `file_search`、`vector_store_ids` | 明确拒绝 | 需要独立检索后端；可接入提供检索功能的 MCP 服务 |

识别版本化类型不代表该版本获 Claude 网页端支持。`max_uses`、域名限制、引用、`allowed_callers` 等配置保留在上游请求中，但网页端是否执行它们仍需验证。涉及权限边界的限制，不能仅凭网关接受配置就认定已强制生效。

## 工具变更与等待期限

`native.10` 将网页 `tool_use_block_update_delta` 当作诊断显示信息：即使出现新的字段，也不能修改工具 ID、名称或可执行参数；真正参数仍由初始 `input` 与 `input_json_delta` 提供。已完成块的迟到状态/摘要允许消费，不重新打开公开 API 块。单块保留最近 16 次显示更新，单 completion 最多记录 4096 个已结束块。

客户端工具在 `content_block_stop` 后验证为完整 JSON 对象，再交付标准 start/delta/stop；大参数按最多 16 KiB 的 UTF-8 字符边界分片。文本仍正常流式输出。这样会推迟客户端看到工具参数的时间，但不会交付尚未验证的半截可执行调用。没有新增提示词工具封装。

失败、取消和过期清理使用与原 completion 匹配的 `completion_request_id` 调用 `stop_response`，单次最多等待 5 秒；正常退出等待有界清理完成。正常工具交付保持原连接。上游拒绝停止或进程被强制杀死时仍可能存在残留生成，日志会说明停止未确认。

Claude Code 可以在模型生成或本地工具执行期间继续发现 MCP 工具。`native.8` 允许在工具结果回传请求中新增工具、重排数组及修改工具描述、`cache_control`、`eager_input_streaming`；原调用 ID 和结果继续送到原 completion。新增定义会保存至下一次 completion，不能在已经启动的上游流中即时启用。

活动工具的 schema、调用权限、执行器（客户端或远程 MCP）及 MCP 连接身份不能在等待结果期间被替换。此类变更返回 409 和 `x-should-retry:false`，需按原定义回传结果后在下一 completion 修改。省略 `tools` 继承会话工具；显式 `tools: []` 表示清空，在新 completion 生效。完整结束后的普通用户轮次可以替换工具和 system；已有上游流不替换 system。

每次 API 生成有 20 分钟期限。成功交付工具后，上游连接留给后续回传，空闲 5 分钟时回收，并受上游自身的工具结果等待期限约束。此前的真实网页记录显示上游等待期限为 4 分钟。批准提示、断线、网关重启或 Render 休眠期间失去的活动流需要重新开始。

已完成的回合立即释放生成名额。关闭「用完自动删会话」时，SQLite/Turso 保存 API 密钥摘要、原账号、网页会话、上游完成位置和最近的工具调用 ID。空闲回收、容量回收或重启后，普通追问凭历史工具 ID 或响应头 `X-Native-Session-ID` 重新打开同一网页会话。冷恢复的请求需要重新发送原来使用的 system 和工具定义，可在新回合显式变更它们。旧版本产生的会话缺少续接记录。上游可能删除会话、移除模型或使账号失效。

后台调用详情的工具会话 ID、网页会话链接和本轮结束原因可将 API 请求与镜像历史对应。旧日志未记录这些字段，无法追补；若启用了完成后删除网页会话，历史链接也可能已失效。

只读会话页直接读取工具输入、结果及失败详情。网关在当前进程中按 API 密钥保留 15 分钟的活动流失败原因。两个 OpenAI 接口用 422 报告已丢失或失败的会话与已消费的回执，Anthropic Messages 返回 409。

Claude Code 的 `SubagentHandback` 在本地交付报告后会结束该轮子代理运行。独立的协调者消息与成功回执一起到达时，网关先提交回执并停止原生成，然后以该消息开启同一网页会话的新回合。只有回执时继续读取原流。45 秒没有回执时，下一次清理会停止对应上游生成。

显式 `is_error` 通过三种入口回传。Claude Code 转用 Chat Completions 时，工具输出可能只有文字。网关仅对已知的本地工具错误格式推断缺失的标志，显式字段优先。错误文本、调用 ID 与参数保留。

## Claude 服务端工具示例

向 `/v1/messages` 发送以下结构；模型使用号池 `/v1/models` 返回的 ID。

```json
{
  "model": "从模型列表选择",
  "max_tokens": 2048,
  "messages": [{"role": "user", "content": "搜索 Python 官方文档，然后读取相关页面。"}],
  "tools": [
    {"type": "web_search_20250305", "name": "web_search"},
    {"type": "web_fetch_20250910", "name": "web_fetch"},
    {"type": "code_execution_20250825", "name": "code_execution"}
  ],
  "stream": true
}
```

服务端调用不应要求客户端提交结果。网关会等待同一上游连接上的结果和最终回答。若上游返回 `pause_turn`，将返回的 assistant 内容追加到历史，并携带 `X-Native-Session-ID` 再请求；网关只允许真实暂停中的会话如此续接。上游返回的容器 ID 可以随同会话回传，不能跨会话使用。

Anthropic Messages 保留服务端内容块、引用、结果错误和文件标识。网页私有 `tool_result`／knowledge 结构不一定满足官方 SDK 的全部类型约束，会保留原内容，不伪造 `encrypted_content`。OpenAI Responses 将可映射的搜索、代码执行、MCP 活动转成相应 output item，并保留 `native_content` 扩展；Chat Completions 用 `native_content` 扩展保留云端活动，不把它伪装成需要客户端执行的 `tool_calls`。

网页文件引用会保留，但没有实现官方 Files API 的上传、下载和跨容器文件管理。若上游没有返回容器 ID，OpenAI 兼容输出会标记 `native_container_unavailable`，不会生成假容器 ID。

## 网页协议覆盖配置

搜索转换已有 Clove 分支源码依据。抓取与代码执行不臆造 `web_fetch_v0`、`code_execution_v0` 或未经核实的开关。默认透传请求的类型；若你取得实际网页请求，可以用部署环境变量 `CLAUDE_WEB_TOOL_OVERRIDES` 指定对应类型与会话设置。

下面只演示已知的搜索配置，与内置默认行为相同：

```json
{"web_search":{"type":"web_search_v0","settings":{"enabled_web_search":true}}}
```

允许的键为 `web_search`、`web_fetch`、`code_execution`。每项的 `type` 必填；`settings` 合并到该会话 PUT 请求。可选 `server_names` 是经实际网页事件确认的服务端子工具名列表，避免将云端子工具误当成客户端工具。该配置仅由部署者设置，客户端请求不能随意修改它。不接受此配置时，仍会返回明确的上游错误，绝不退回文本模拟。

## 远程 MCP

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

设置 `GATEWAY_BASE_URL`、`GATEWAY_API_KEY`、`GATEWAY_MODEL` 后运行：

```sh
python scripts/verify_server_tools.py
python scripts/verify_server_tools.py --stream
python scripts/verify_server_tools.py --tool code_execution --stream
```

脚本每项独立建立并释放会话，检查匹配的结构化调用与结果、工具错误和最终回答；代码执行还检查随机算式的预期值出现在真正的工具结果中。失败返回非零退出码。可用 `GATEWAY_WEB_SEARCH_TYPE`、`GATEWAY_WEB_FETCH_TYPE`、`GATEWAY_CODE_EXECUTION_TYPE` 选择待测版本。此脚本尚未针对真实免费账号运行。

`GET /v1/native/capabilities` 返回这版网关的静态能力清单，需要网关 API 密钥。它不是账号权限探测接口。

`response_format`、`output_config.format` 和 Responses `text.format` 中的 JSON 约束格式没有经过验证的网页解码通路，返回 400，不将 schema 包进提示词。纯文本格式以及 `output_config.effort` 仍接受。`/v1/usage`、`/api/usage/token` 不提供购买余额，鉴权后返回 501；客户端应关闭余额探测，估算 token 与账号配额窗口在后台查看。

## 协议依据

- [Clove 网页搜索转换](https://github.com/Huan-zhaojun/clove/blob/main/app/processors/claude_ai/claude_web_processor.py) 和 [会话搜索开关](https://github.com/Huan-zhaojun/clove/blob/main/app/core/external/claude_client.py)。
- [Claude 服务端工具](https://platform.claude.com/docs/en/agents-and-tools/tool-use/server-tools)、[搜索](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-search-tool)、[抓取](https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-fetch-tool)、[代码执行](https://platform.claude.com/docs/en/agents-and-tools/tool-use/code-execution-tool)。这些官方文档描述 API，不能单独证明网页私有接口支持同一参数。
- [电脑操作的客户端环境要求](https://platform.claude.com/docs/en/agents-and-tools/tool-use/computer-use-tool)。
- [MCP Streamable HTTP 规范](https://modelcontextprotocol.io/specification/2025-03-26/basic/transports)。

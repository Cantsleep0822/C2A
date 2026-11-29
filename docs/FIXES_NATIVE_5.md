# 镜像路由、上下文附件与工具流修复

版本：`v1.3.3-native.5`。对应用户日志 UTC 日期 2026-11-29。

## 三个现象的原因与证据

### 1. 进入镜像后 Can't connect / Unknown API endpoint

旧 `router.go` 对全部未匹配的 `/v1/*` 返回本地 JSON 404。原 basketikun 镜像实现则把未匹配路径交给反代。新增的兼容 API 防错逻辑改变了网页路由，网页一旦使用该命名空间就被拦截。用户截图的连续 404 没有账号、模型或 token，与此代码路径一致。

修复后，带已选账号 Cookie、没有显式 API 鉴权头的镜像请求可以继续反代。已知 API 路径以及带 Authorization / x-api-key 的调用仍由 API 处理，错误方法和未知 API 不会退到网页。真正的 Cookie 与账号校验仍在反代入口执行。

没有用户失败请求的具体 URL，因此不能断言某个特定通知端点就是线上触发点。本次增加方法、路径、来源和请求 ID，下次错误无需猜测；路径记录不含可能携带 token 的查询字符串。

### 2. 标题请求出现 context.txt，打开却是管理页 HTML

`native_transport.go` 原本把每个新会话的 system 原文放进 `BigContextAttachment`，因此短标题也会生成 `context.txt`。这个对象只有 `extracted_content`，并非真实上传文件，没有下载 URL / 文件 UUID。旧代码还使用 MIME 值 `text/plain`，而参考 Clove 的粘贴文本对象使用 `txt`。

项目代码没有把 `web/index.html` 读取进该附件的路径。用户贴出的完整 HTML 与本地管理首页一致；缺失附件地址请求 `/`，或附件鉴权失败经 302 回到 `/`，都会得到 HTTP 200 管理页。它被当成文本文件保存后，就会出现所贴内容。这是代码可以复现的错误取页机制；因没有线上 HAR / 实际 `extracted_content`，不能声称已经证明该 HTML 被上传给了模型，也不能仅凭这份下载内容认定上下文污染。

本次调整：

- native 模式的 system 原文进入已有网页 `personalized_styles.prompt` 字段，不再构造可下载的 `context.txt`；工具 schema 仍独立通过 `tools` 发送。
- 有客户端工具时，增加执行环境说明：本地工作区文件应由客户端工具完成；网页沙箱与其 skills 是另一环境。
- legacy 的长文本附件使用 `file_type: txt`，保留原文和 UTF-8 字节数。
- 根路径对 fetch/XHR / JSON 请求返回明确错误；浏览器正常打开管理首页仍可用。
- 镜像 fetch/SSE/附件鉴权失败返回 JSON 401；上游登录重定向不会变成管理首页 200。
- 下载附件与 206 Range 响应不再进行域名替换或注入浮条，编码与字节范围保留。

这里使用的是网页指令字段，不等同于官方 system 角色；真实网页后端对长 system 的限制仍需部署后验证。旧会话里已经存在的伪附件不会被追溯改写。

### 3. 正文之后 native_protocol_error，Claude Code 提示 mid-response

旧解析器遇到 `tool_use` 时，仅允许客户端已注册的名称和显式服务端工具，否则统一报 `unregistered tool or missing call ID`。Claude.ai 会有自己的 `view`、`bash_tool`、`create_file` 等沙箱工具；“先检查设计 skill”与这类工具路径相符。公开一手工具观察也记录了网页技能与沙箱文件工具。但用户日志未包含失败的工具开始事件，所以具体工具名不能认定为已从线上确认。

本次识别已知网页内置工具，在上游继续等待其结果，不发送给 Claude Code 本地执行；仍需真实调用 ID、合法参数及配对结果，未收到结果不能伪装成功。若客户端明确注册同名工具，则按客户端定义交付。未知名称仍报错，新错误会分别给出工具名和“是否缺少调用 ID”，不再用同一句掩盖两个原因。

网页专有工具调用/结果从三个公开 API 的内容数组和 SSE 中排除，诊断日志保留。API 显式请求的服务端工具继续使用原有结果与引用通路。Claude Code 的 typed custom 描述及嵌套 schema 不再被不必要地展平；真实客户端调用 ID、参数增量和 `/tool_result` 续接仍保持。

截图中的 JSON 内容块来自后台详细日志的上游诊断记录，并不等于客户端收到的最终协议。现在后台优先显示正文，原始内容块折叠展示并明确标注。

## 同时修复

- API 上游请求不再自动追随登录/错误重定向并把 HTML 当成功；导航预热只跟随有限次数的同源规范化重定向。
- 重定向拒绝转成明确的 502 类型，避免 API 返回没有 Location 的 3xx。
- 图片上传 HTTP 200 但没有有效 `file_uuid` 时明确失败，避免静默丢图后继续调用。
- 空模型日志显示“镜像请求”或“未调用模型”，不再只剩一个模型图标。

## 验证范围

- 本地路由验证：镜像 `/v1/*`、显式 API 鉴权、已知 API 错误方法、Cookie 过期、附件路径、管理首页 fetch 与正常导航、数据库方法/路径/来源/请求 ID 持久化。
- 本地流复现：使用用户截图的思考摘要与正文形状，再模拟 `view` 的 skill 调用及结果，之后发出客户端工具；旧失败机制不再中断这条流。
- 官方 Anthropic Go SDK 对接真实 NativeManager 与 HTTP handler：流式/非流式均完成网页 skill → `Write` → 工具结果 → 最终回答。6000 条 SVG path 参数逐字比较，completion 只开启一次、客户端结果只提交一次。本测试没有真的生成鹈鹕文件。
- 三种 API 的网页内容过滤；同名客户端工具优先；缺失 ID / 未知工具 / 缺少服务端结果仍明确失败；长 system 不截断且不生成附件；typed custom 描述保留。
- 附件下载、206、登录跳转、上游重定向、图片上传异常均在本地模拟服务验证。
- Go 全量测试、竞态检测、`go vet`、前端 JavaScript 语法检查和已有 Python 离线测试通过。
- 经过鉴权的镜像 SSE 通过实际本地 HTTP 服务与反代链路，保留重连头、正确上游 Cookie 和流式刷新头；成功流不会产生兼容 API 失败日志。
- Linux / Windows amd64 的无 CGO 构建通过。Windows 实际进程验证版本、健康/就绪、正常首页与错误 fetch、鉴权、镜像与 API 分流、空账号池 503、日志新增字段持久化；临时服务已停止。

这些验证没有访问用户已部署的服务、真实 Claude 账号或 Turso Cloud，不能代替线上验收，也不能保证网页内置模型总会选择客户端工具。官方 API 的精确 token、缓存、采样、max_tokens、强制工具选择、并行工具批次和跨进程会话恢复等原有限制仍存在。

## 部署与清理

源码已在当前目录修改；重新构建部署后，后台版本应显示 `v1.3.3-native.5`。数据库自动增加日志字段，已有账号、密钥和日志继续使用。部署后刷新页面并新建 Claude Code 会话，旧进程的工具连接不能跨重启恢复。

部署产物：`artifacts/claude2api-v1.3.3-native.5-source.zip` 与 `dist/` 下 Linux / Windows amd64 二进制，校验值写入 `artifacts/SHA256SUMS.txt`。四个临时新增的 `*_fixes_tmp_test.go` 已删除，删除后现有全量测试通过；已有测试保留，仅更新已改变的系统指令传输断言。

清理完成：用户确认后，已删除本次创建的 `D:\Test\.cache`，并确认目录不存在。其中的构建缓存、参考源码、变更前对照副本和临时启动数据库/日志均已移除；临时服务已停止。项目源码、部署产物及原有测试保留，源码包与校验值已同步更新。

## 核对资料

- [Anthropic 流式协议](https://platform.claude.com/docs/en/api/messages-streaming)：工具参数增量、事件顺序及流中错误。
- [Anthropic 客户端与服务端工具](https://platform.claude.com/docs/en/agents-and-tools/tool-use/overview)：工具由哪一端执行及结果回传。
- [Clove 原始路由与工具处理](https://github.com/mirrorange/clove/tree/0bdbbb4867d0b619cfabc8d04dad2afb714f80dc)：结构化工具及保持 completion 的实现；`app/models/internal.py` 的文本附件使用 `txt`。
- [Clove custom 工具修复 #50](https://github.com/mirrorange/clove/pull/50)：Claude Code typed custom / 嵌套 schema 示例。
- [basketikun 镜像路由](https://github.com/basketikun/claude2api/blob/main/internal/router/router.go)：未匹配请求交给镜像反代。
- [Francesco Marinoni Moretto 的网页工具观察](https://github.com/N1-AI/claude-hidden-toolkit/blob/main/Claude_Hidden_Toolkit.md)：仅用于核对沙箱工具名称与执行环境；并非官方私有 API 契约。

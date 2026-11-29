# Render 免费 Web Service + Turso

`native.10` 修复工具显示增量中断、半截调用交付及失败清理，补齐余额探测和公开资源 403 兼容。升级、调查证据与验证边界见 [native.10 修复记录](FIXES_NATIVE_10.md)。升级需要重新构建部署，随后强制刷新页面，并新建 Claude Code 会话；无需更换仍有效的 sessionKey，也无需新增数据库迁移。

此次另确认 Claude Code 权限分类器内容在 Render 前方 Cloudflare WAF 被拦截：403 HTML、无本应用请求 ID、无应用调用记录，同接口普通内容可达。按部署者要求，此入口问题留待其自行处理；更新本应用不能解除边缘拦截。具体复现证据记录在 native.10 文档中。

本版本部署一个 Go 容器。账号、sessionKey、API 密钥、运行配置和日志写入 Turso 的 **libSQL 数据库**，无需 Render 持久磁盘。本次没有执行云端部署，也没有验证你的免费账号；下面的脚本供部署后验收。

## 1. 准备数据库

在 Turso 创建支持 libSQL / Hrana HTTP 协议的数据库，获取数据库 URL 与读写令牌。此版本使用 `github.com/tursodatabase/libsql-client-go`，不是新 Turso 引擎的 `tursogo-serverless` 驱动。

可用 CLI 获取：

```sh
turso db show --url YOUR_DATABASE_NAME
turso db tokens create YOUR_DATABASE_NAME
```

把 URL 和令牌放进 Render 的环境变量，勿写入 Git。数据库 URL 支持 `libsql://` 和 `https://`，服务会用 HTTPS 连接。首次启动自动创建 / 迁移表，数据库连接失败会退出，不会悄悄改用临时本地数据库。

## 2. 上传此版本并创建 Render 服务

把 **claude2api 目录中的内容**放到你自己的 GitHub 仓库。不要直接部署原项目分支，它不包含本次改动。

Render 选择 **New → Blueprint**，连接该仓库，读取根目录的 `render.yaml`。Blueprint 使用 Free 方案、Docker 和 `/healthz` 健康检查。

需要填写：

| 变量 | 值 |
| --- | --- |
| `TURSO_DATABASE_URL` | Turso libSQL 数据库 URL |
| `TURSO_AUTH_TOKEN` | 该数据库的读写令牌 |
| `ADMIN_PASSWORD` | Blueprint 自动生成，可在 Render 环境设置中查看；也可自行设置 |
| `TOOL_MODE` | 保持 `native` |

也可手动创建 Docker Web Service，选择 Free，添加以上环境变量，健康检查设置 `/healthz`。程序读取 Render 的 `PORT` 并监听 `0.0.0.0`。构建入口是根目录 `Dockerfile`。

`/healthz` 检查进程，`/readyz` 检查数据库连接。状态接口不返回账号或密钥。UI 的可修改配置持久化到数据库；`ADMIN_PASSWORD`、`PORT`、`TOOL_MODE`、`CLAUDE_PROXY` 等已设置的环境变量始终优先。

## 3. 导入免费账号

打开服务地址，用 `ADMIN_PASSWORD` 登录。在账号管理页批量导入自己的有效 sessionKey，然后刷新账号信息，确认套餐和模型目录。

在 API 密钥页创建单独的客户端密钥。调用 `/v1/models` 获取当前号池支持的模型；不要凭模型名称假定免费账号具有访问权限。

原生模式只用网页 cookie 路径，不会尝试用免费账号兑换 OAuth API 权限。保留原项目的套餐过滤和账号状态管理。

## 4. 执行闭环验收

在本机设置以下环境变量。`GATEWAY_API_KEY` 是网关 API 密钥，**不是 sessionKey**。Python 3 标准库即可运行脚本，无需安装包。

```powershell
$env:GATEWAY_BASE_URL = 'https://你的服务.onrender.com'
$env:GATEWAY_API_KEY = '从后台创建的 API 密钥'
$env:GATEWAY_MODEL = '从 /v1/models 选择的模型 ID'
python scripts/verify_native.py
```

脚本注册一个自定义 `echo_nonce` 工具，要求模型调用，返回随机工具结果，然后检查模型是否使用该结果。它会验证 `X-Tool-Protocol: native-web`、工具名、调用 ID 和结果续接，并在结束时释放会话；不会打印密钥。最多接受四轮工具调用。

默认脚本验证非流式接口。加入 `--stream` 验证 SSE 分片及续接：

```powershell
python scripts/verify_native.py --stream
```

测试失败会返回非零退出码和简短错误。HTTP 403/429 可能来自账号权限或额度；`native_upstream_rejected` 可能说明当前网页接口不接受此工具协议；`native_session_lost` 表示原连接已失效。此版本不会用文本工具协议掩盖失败。

## 5. API 与会话行为

- Anthropic：`POST /v1/messages`。
- OpenAI Chat：`POST /v1/chat/completions`。
- OpenAI Responses：`POST /v1/responses`。
- 主动释放会话：`DELETE /v1/native/sessions/{session_id}`，使用创建该会话的 API 密钥。

普通函数由客户端执行，搜索／抓取／代码执行交给上游云端，MCP 由网关连接指定远程服务执行。客户端回传结果时必须使用原始工具 ID。工具续接通常可从 ID 自动找到会话；后续普通用户消息若含此前工具调用历史，也会使用最后一个调用 ID 恢复会话。自定义客户端应保存响应头 `X-Native-Session-ID` 并在后续请求带上，以便可靠复用无工具调用的会话。

会话绑定同一 API 密钥、账号、模型、system 和工具集合。开始新任务或改变工具集合时创建新会话。客户端工具按 Clove 的流程逐个交付，不承诺并行工具批次、`tool_choice=required/tool/none`、严格 schema 强制约束、Responses `previous_response_id` 和官方 API 的全部参数语义。云端工具、MCP、自由文本兼容的配置与成熟度见 [NATIVE_TOOLS.md](NATIVE_TOOLS.md)。

工具结果可以附带用户文字，网关把文字作为标记块追加到最后一个上游结果；额外图片或文档仍应放到下一用户轮次。工具结果内部的完整内容块和 `is_error` 会保留。

正在等待工具结果的上游连接保存在内存，不能写入 Turso 后恢复。默认最多 32 个会话、每账号最多 4 条活动生成/工具流、空闲 5 分钟清理，每次 API 生成轮次最多 20 分钟，成功交付工具后保留连接。上游自己的工具结果等待期限仍有效。已完成回合立即释放生成名额；容量不足时回收已完成的空闲会话。完成任务后也可用 DELETE 释放会话。服务重启后的旧工具结果会返回 409；需建立新会话。这里的行为独立于平台是否休眠。

单轮输出限制 8 MiB，单条 SSE 数据行和完整事件限制 1 MiB；防止异常响应占满免费实例内存。Token 用量是本地可见文本估算，响应头 `X-Usage-Source: estimated` 标识；不等同于 Claude 官方计费或完整上下文统计。

## 本地启动

```powershell
$env:ADMIN_PASSWORD = '自行设置管理密码'
$env:PORT = '10000'
go run ./cmd/server
```

本地未设置 `TURSO_DATABASE_URL` 时使用 SQLite。`.env.example` 只是变量清单，程序不会自动加载 `.env`；应在 shell、容器或平台设置变量。

使用 Docker Compose 时，复制 `.env.example` 为 `.env` 并填写变量，然后运行 `docker compose up --build -d`，连接 Turso。只想用本地 SQLite 时，运行 `docker compose -f docker-compose.local.yml up --build -d`；此方式使用命名卷保存数据，只要求管理密码。两种方式都构建本目录源码，默认访问端口为 `10000`。

融合版默认关闭更新检查。若自行维护发布仓库，可设置 `UPDATE_CHECK_URL` 指向该仓库通过 HTTPS 提供的 `VERSION` 文件，再启用更新提示。

## 验证范围

本地自动测试覆盖三个 API 的 JSON/SSE、官方 SDK 解析、工具参数完整性、结果续接、账号和 API 密钥隔离、过期与取消、真实 HTTP 连接上的工具回传，以及 libSQL HTTP 驱动和 GORM 的建表/事务/日期/JSON 序列化。本地数据库协议测试使用 SQLite 实现的测试服务器，**不代表已连通 Turso Cloud**。

部署后可执行 `python scripts/verify_server_tools.py` 和 `python scripts/verify_server_tools.py --stream`，分别验收搜索、抓取和代码执行。脚本逐项检查上游结构化调用与结果，不会把接受工具配置或生成普通文字当成执行成功。

Docker 守护进程在本机不可用，因此容器运行未测试；已提供 Linux 无 CGO 构建与 CI 工作流。真实 Claude 免费账号、Render 出口网络和 Turso Cloud 由你部署后验收。

参考：[Render Free](https://render.com/docs/free)、[Render Blueprint](https://render.com/docs/blueprint-spec)、[Turso Go SDK](https://docs.turso.tech/sdk/go)。

## native.3 连接与思考等级

后台“系统设置 → 连接诊断”可以分别检查数据库和上游账号接口。诊断不会进行模型生成。模型只列出无 `-thinking` 后缀的 ID，Messages 使用 `output_config.effort`，Chat 使用 `reasoning_effort`，Responses 使用 `reasoning.effort`，默认 high。五档 effort 原值转发；真实网页后端接受情况仍需账号验证。正在等待工具结果的同一条上游流不能中途改等级。

公网 Artifacts 默认保留官方隔离域名；如需私有沙箱反代，在 Render 配置 `WEB_UC_HOST` 为已通过 DNS/TLS 绑定到本服务的另一个域名。不要填写 localhost 或凭空构造 uc.*.onrender.com，也不要使用后台主域名作为沙箱。

本次上游源码对照、完整修复说明和验证边界见 [FIXES_2026-11-28.md](FIXES_2026-11-28.md)。

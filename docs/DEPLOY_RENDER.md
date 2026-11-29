# Render + Turso + Cloudflare Tunnel 完整部署教程

适用版本为 `v1.3.10-native.12`。本教程包含数据库、Render 服务、Cloudflare Tunnel、自有域名、客户端和验收的完整步骤。已有 Render + Turso 的部署可直接沿用数据库和服务，从第 2 步创建隧道，在第 3 步补充变量并重新构建，然后继续配置域名。无需重建数据库、更换有效 sessionKey 或增加数据库迁移。

此前确认的 Render 入口 WAF 误拦截通过增加隧道入口来处理：同一容器启动 cloudflared，自有域名经隧道直接回源本地 Go 服务。请求链路如下：

```text
客户端 → api.example.com 的 Cloudflare 边缘 → Tunnel → Render 容器内 cloudflared
                                                        ↓ HTTP 127.0.0.1:10000
                                                      Go 网关 → Claude.ai
                                                        ↓
                                                      Turso
```

**Service URL 必须填写容器本地地址，不能填写 Render 域名。** 普通橙云 CNAME → `onrender.com`，或者 Tunnel 再回源 `https://xxx.onrender.com`，都会继续经过原入口。自有域名的 Cloudflare WAF/Access 仍然适用，后文会说明配置方法。Tunnel 不改变 Render → Claude.ai 的出口 IP；已有的 `CLAUDE_PROXY` 配置继续用于上游出口。

本版本部署一个容器，包含 Go 网关和按需启动的 cloudflared。账号、sessionKey、API 密钥、运行配置和日志写入 Turso 的 **libSQL 数据库**，无需 Render 持久磁盘。隧道令牌只通过部署环境或 Secret File 提供，不写入数据库。本次没有执行云端部署；下面的脚本供部署后验收。

## 1. 准备数据库

在 Turso 创建支持 libSQL / Hrana HTTP 协议的数据库，获取数据库 URL 与读写令牌。此版本使用 `github.com/tursodatabase/libsql-client-go`，不是新 Turso 引擎的 `tursogo-serverless` 驱动。

可用 CLI 获取：

```sh
turso db show --url YOUR_DATABASE_NAME
turso db tokens create YOUR_DATABASE_NAME
```

把 URL 和令牌放进 Render 的环境变量，勿写入 Git。数据库 URL 支持 `libsql://` 和 `https://`，服务会用 HTTPS 连接。首次启动自动创建 / 迁移表，数据库连接失败会退出，不会悄悄改用临时本地数据库。

## 2. 在 Cloudflare 创建具名隧道

准备一个由 Cloudflare 管理 DNS 的域名，选择专用子域名，例如 `api.example.com`。

1. 打开 Cloudflare Tunnel 管理页。当前界面入口可能为 **Networking → Tunnels**，或 **Zero Trust → Networks → Connectors / Cloudflare Tunnels**。
2. 创建 **cloudflared 类型的 remotely-managed tunnel**，填写便于辨认的名称，例如 `claude2api-render`。
3. 在安装连接器页面找到命令里的 `--token`，仅复制它后面的长字符串。这就是 `CLOUDFLARE_TUNNEL_TOKEN`，不要复制整条命令。
4. 保持页面打开，接下来把令牌配置到 Render；本机无需安装服务，项目镜像会自动运行连接器。

不需要 Cloudflare Global API Key、Account API Token、cert.pem 或手工 credentials.json。不要使用临时 `trycloudflare.com` / Quick Tunnel：官方说明该模式不支持 SSE，本项目需要具名隧道承载流式接口。

## 3. 配置并部署 Render 服务

把 **claude2api 目录中的内容**放到你自己的 GitHub 仓库。不要直接部署原项目分支，它不包含本次改动。

首次部署时，Render 选择 **New → Blueprint**，连接该仓库，读取根目录的 `render.yaml`。Blueprint 使用 Free 方案、Docker 和 `/healthz` 健康检查。已有服务则更新它绑定的仓库源码，使用现有 Docker Web Service 重新部署。

需要填写：

| 变量 | 值 |
| --- | --- |
| `TURSO_DATABASE_URL` | Turso libSQL 数据库 URL |
| `TURSO_AUTH_TOKEN` | 该数据库的读写令牌 |
| `ADMIN_PASSWORD` | Blueprint 自动生成，可在 Render 环境设置中查看；也可自行设置 |
| `TOOL_MODE` | 保持 `native` |
| `CLOUDFLARE_TUNNEL_TOKEN` | 第 2 步取得的运行令牌；在 Render **Environment** 手动新增 |
| `CLOUDFLARE_TUNNEL_PROTOCOL` | `http2`，Blueprint 已提供此默认值 |
| `PORT` | 保持 `10000`，或记住你的实际端口以便第 4 步同步配置 |

Blueprint 不会自动创建 Cloudflare 隧道，也不会自动取得令牌。令牌属于可选部署变量，没有设置时仍按原方式运行；要使用隧道，必须在 Render Environment 添加后保存并重新部署。镜像已内置固定版 cloudflared，不需要修改 Start Command，也不需要额外建 Render 服务。

也可手动创建 Docker Web Service，选择 Free，添加以上环境变量，健康检查设置 `/healthz`。程序读取 Render 的 `PORT` 并监听 `0.0.0.0`。构建入口是根目录 `Dockerfile`。

默认 `http2` 使用 **TCP 7844** 建立连接。`auto`、`quic` 也受支持，但 QUIC 需要出口 **UDP 7844**。该设置控制 cloudflared 到 Cloudflare 的连接，不是本地 Go 服务的 HTTP/2 开关。

如果习惯用 Render Secret File，可以创建仅含令牌的 `/etc/secrets/cloudflare-tunnel-token`，设置 `CLOUDFLARE_TUNNEL_TOKEN_FILE=/etc/secrets/cloudflare-tunnel-token`，并删除或清空 `CLOUDFLARE_TUNNEL_TOKEN`。两种方式只能选一种。令牌文件、协议或可执行程序配置错误会阻止正常启动；不要把令牌放进 Git、后台运行设置或 Turso。

`/healthz` 检查进程，`/readyz` 检查数据库连接及已启用的隧道连接。Render 健康检查继续使用 `/healthz`，避免 Cloudflare 短暂断线导致实例重启并丢失内存中的工具会话。状态接口不返回账号或密钥。UI 的可修改配置持久化到数据库；`ADMIN_PASSWORD`、`PORT`、`TOOL_MODE`、`CLAUDE_PROXY` 等已设置的环境变量始终优先。

## 4. 将自有域名路由到容器端口

Render 部署成功后，返回 Cloudflare 的该隧道，添加 **Published application / Public hostname**：

| 字段 | 设置 |
| --- | --- |
| Subdomain | `api`，可自行替换 |
| Domain | 你在 Cloudflare 管理的域名，例如 `example.com` |
| Path | 留空，整个主机名的请求都到此服务 |
| Service Type | **HTTP** |
| Service URL | **`127.0.0.1:10000`**；如果界面要求完整 URL，填 **`http://127.0.0.1:10000`** |
| HTTP Host Header | 留空，保留用户访问的域名 |
| HTTP/2 to origin | 关闭，使用默认 HTTP 回源 |

若 `PORT` 不是 `10000`，同步修改 Service URL。这里是同一容器内回源，不能填写本机 IP、Render 公网 URL 或 `https://127.0.0.1:10000`；无需配置回源证书或 `noTLSVerify`。

保存后 Cloudflare Dashboard 通常自动创建 CNAME，指向 `<tunnel-id>.cfargotunnel.com`。检查目标子域名没有冲突的 A/AAAA/CNAME，最终应指向隧道。**不需要在 Render Custom Domains 再绑定此域名。** 公网 HTTPS 由 Cloudflare 提供。

等待连接器显示 Healthy，然后访问 `https://api.example.com/healthz`，应得到 `{"status":"ok"}`。Healthy 仅证明连接器已经连到 Cloudflare，不能代替域名、回源和 WAF 验证。

需要私有 Artifacts 沙箱时，在同一 Tunnel 另加一个独立域名的路由，仍回源同一端口，再把这个纯域名填写到 Render 的 `WEB_UC_HOST`。不要把后台主域名同时用于沙箱；不使用私有沙箱时可保持未配置。

## 5. 检查 Cloudflare 的 API 与流式规则

隧道让请求避开 Render 公网入口，但自有 Cloudflare 域名仍有自己的规则。发生 403 HTML 时，在 **Security Events** 按域名、时间及 `CF-Ray` 找到命中的规则，仅针对误报的规则/API 主机名调整匹配或例外；网关 API Key 鉴权应继续保留。

- API 客户端无法完成浏览器 Managed Challenge 或交互式 Access 登录。若配置了这些策略，需要给机器客户端使用适合的规则或 Access service token。
- 普通 **Bot Fight Mode 不支持 WAF Skip**，不能仅添加一条 Skip 就认为问题已解决；按官方限制选择适合该 API 域名的配置。
- API、管理与健康路径不要套用 Cache Everything、强制 Edge TTL 等覆盖源站的缓存规则。API 路径应绕过缓存。
- 项目 SSE 已设置 `no-transform` / `X-Accel-Buffering: no`，原生 API 保留 15 秒心跳。长生成使用 `stream=true`；非流式请求仍受 Cloudflare 读取超时限制。

这些设置在你的 Cloudflare 账户中生效，代码更新不会自动修改 DNS、WAF 或 Access。

## 6. 导入账号并切换客户端地址

打开新的 `https://api.example.com`，用 `ADMIN_PASSWORD` 登录。在账号管理页批量导入自己的有效 sessionKey，然后刷新账号信息，确认套餐和模型目录。已有账号及 API 密钥仍保存在原 Turso 数据库，无需重复导入；换域名后浏览器需要重新登录。

在 API 密钥页创建单独的客户端密钥。调用 `/v1/models` 获取当前号池支持的模型；不要凭模型名称假定免费账号具有访问权限。

原生模式只用网页 cookie 路径，不会尝试用免费账号兑换 OAuth API 权限。保留原项目的套餐过滤和账号状态管理。

在“系统设置 → 连接诊断”检查 **Cloudflare 隧道、数据库、Claude 上游** 三项。隧道应已连接、数据库应正常；账号接口成功还不代表模型生成已验收。

| 客户端配置 | 地址 |
| --- | --- |
| Claude Code `ANTHROPIC_BASE_URL` | `https://api.example.com` |
| OpenAI 兼容客户端 Base URL | 通常为 `https://api.example.com/v1`，按客户端是否自动追加 `/v1` 确认 |
| 本项目验收脚本 `GATEWAY_BASE_URL` | `https://api.example.com`，不加 `/v1` |

客户端使用网关 API 密钥，不是 Cloudflare 令牌、Turso 令牌或 Claude sessionKey。升级后强制刷新后台页面，并在 Claude Code 新建会话；重启前的内存工具连接不能由 Turso 恢复。

## 7. 先验证入口，再验证模型和工具闭环

在本机设置以下环境变量。`GATEWAY_API_KEY` 是网关 API 密钥，**不是 sessionKey**。Python 3 标准库即可运行脚本，无需安装包。

```powershell
$env:GATEWAY_BASE_URL = 'https://api.example.com'
$env:GATEWAY_API_KEY = '从后台创建的 API 密钥'
python scripts/verify_ingress.py
python scripts/verify_ingress.py --compare-url https://你的服务.onrender.com
```

入口脚本刻意发送空 `messages`，期望 **HTTP 400 + JSON + 应用请求 ID + messages 为空的校验错误**，此时输出 `status: ok`。这证明校验请求到达了 Go 应用，**不会调用模型**。`comparison` 是同样请求在原 Render 入口的结果；退出码由主目标是否通过决定。

要比对可能误拦的 system/tools 内容，可以使用本地原请求 JSON：

```powershell
python scripts/verify_ingress.py --endpoint /v1/chat/completions --payload 请求.json --compare-url https://你的服务.onrender.com
```

脚本不修改文件、不打印正文/令牌、不跟随重定向。它会移除 messages，因此不是原请求的逐字重放，也不能覆盖仅由 messages 内容触发的规则；后续仍需重试实际误拦请求。只向你管理的域名发送原请求内容。

入口正常后，从 `/v1/models` 选择当前账号可用的模型，执行会真实调用模型的闭环验收：

```powershell
$env:GATEWAY_MODEL = '从 /v1/models 选择的模型 ID'
python scripts/verify_native.py
python scripts/verify_native.py --stream
```

脚本注册一个自定义 `echo_nonce` 工具，要求模型调用，返回随机工具结果，然后检查模型是否使用该结果。它会验证 `X-Tool-Protocol: native-web`、工具名、调用 ID 和结果续接，并在结束时释放会话；不会打印密钥。最多接受四轮工具调用。

第一条检查非流式接口，第二条检查 SSE 分片和结果续接。随后在真实客户端重试此前被 WAF 拦截的请求。

测试失败会返回非零退出码和简短错误。HTTP 403/429 可能来自账号权限或额度；`native_upstream_rejected` 可能说明当前网页接口不接受此工具协议；`native_session_lost` 表示原连接已失效。此版本不会用文本工具协议掩盖失败。

## 8. 常见故障与回滚

| 现象 | 排查方法 |
| --- | --- |
| Tunnel 未连接 / 1033 | 核对运行令牌、Render 日志、连接器状态及出口 TCP 7844；变更令牌后重新部署 |
| Tunnel Healthy，但访问域名 502 | 检查 HTTP Service URL、实际 PORT 和监听地址；不要回源 Render 公网域名或本地 HTTPS |
| 403 HTML，无应用请求 ID | 检查当前域名的 WAF/Bot/Access Security Events；`CF-Ray` 用于关联事件，不能单凭它判断是哪一层拦截 |
| 302 / Access 登录页 | 机器客户端不满足 Access 策略；入口脚本会阻止跳转 |
| JSON 错误且有应用请求 ID | 请求已经进入应用，按网关鉴权、Turso、Claude 出口或原生协议错误排查 |
| `/readyz` 503、`component=tunnel` | 连接器尚未连接；`/healthz` 仍可正常，等待重连或检查日志 |
| `/readyz` 503、`component=database` | 检查 Turso URL、令牌和网络 |
| SSE 最后一次性出现 | 检查 Cloudflare 缓存/压缩/缓冲规则，以及客户端是否按流式读取 |

后台隧道探测只访问 loopback metrics 的 `/ready`，不公开 metrics 或令牌。短暂断线由 cloudflared 自身重连；进程退出时网关按 1–30 秒退避重启连接器，不自动重放 API 请求。

需要恢复原入口时，删除/清空 `CLOUDFLARE_TUNNEL_TOKEN` 和 `CLOUDFLARE_TUNNEL_TOKEN_FILE` 后重新部署，将客户端地址改回 Render 域名；无需回滚数据库。原入口的 WAF 行为也会恢复到原先状态。

## 9. API 与会话行为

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

参考：[Render Blueprint](https://render.com/docs/blueprint-spec)、[Render 入站防护](https://render.com/articles/how-render-handles-ddos-attacks)、[Turso Go SDK](https://docs.turso.tech/sdk/go)、[创建 Cloudflare Tunnel](https://developers.cloudflare.com/tunnel/get-started/)、[Tunnel 参数](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/configure-tunnels/cloudflared-parameters/run-parameters/)、[Quick Tunnel SSE 限制](https://developers.cloudflare.com/tunnel/get-started/quick-tunnels/)、[Bot Fight Mode 限制](https://developers.cloudflare.com/bots/get-started/bot-fight-mode/)。

本次改动和验证范围见 [native.11 修改记录](FIXES_NATIVE_11.md)；连接器进程、Secret File 和参数的补充参考见 [Tunnel 详细说明](DEPLOY_CLOUDFLARE_TUNNEL.md)。

## native.3 连接与思考等级

后台“系统设置 → 连接诊断”现在可以分别检查隧道、数据库和上游账号接口。诊断不会进行模型生成。模型只列出无 `-thinking` 后缀的 ID，Messages 使用 `output_config.effort`，Chat 使用 `reasoning_effort`，Responses 使用 `reasoning.effort`，默认 high。五档 effort 原值转发；真实网页后端接受情况仍需账号验证。正在等待工具结果的同一条上游流不能中途改等级。

公网 Artifacts 默认保留官方隔离域名；如需私有沙箱反代，在 Render 配置 `WEB_UC_HOST` 为已通过 DNS/TLS 绑定到本服务的另一个域名。不要填写 localhost 或凭空构造 uc.*.onrender.com，也不要使用后台主域名作为沙箱。

本次上游源码对照、完整修复说明和验证边界见 [FIXES_2026-11-28.md](FIXES_2026-11-28.md)。

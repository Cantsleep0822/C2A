# Render + Turso + Cloudflare Tunnel

从数据库到域名、客户端和验收的顺序教程已整合到 **[完整部署教程](DEPLOY_RENDER.md)**。本页保留隧道的参数和运行细节，供查阅。

适用版本：`v1.3.9-native.11`。已有 Render Docker 部署可直接升级；账号、API 密钥和 Turso 配置继续使用。

## 连接方式

```text
客户端 → 自有域名的 Cloudflare 边缘 → Tunnel → 容器 cloudflared
                                              ↓ HTTP 127.0.0.1:10000
                                            Go 网关 → Claude.ai
                                              ↓
                                            Turso
```

cloudflared 从 Render 容器主动向 Cloudflare 建立连接。请求由隧道进入本地端口，不走 `*.onrender.com` 的公网入口，因此避开此前定位到的 Render 入口 WAF。普通的 Cloudflare 橙云 CNAME → Render 域名，或将 Tunnel 的 Service URL 填成 `https://xxx.onrender.com`，仍会经过该入口。

Tunnel 不是关闭所有 WAF：自有 Cloudflare 域名的安全规则仍然适用。它也不会改变 Render → Claude.ai 的出口 IP、账号权限、额度或上游验证；出口代理仍由 `CLAUDE_PROXY` 控制。

## 配置已有部署

1. **创建隧道。** 在 Cloudflare 的 Tunnel 管理页创建 remotely-managed / cloudflared 隧道。界面入口可能显示 Networking → Tunnels，或 Zero Trust → Networks → Connectors。使用可在 Cloudflare 管理 DNS 的域名。
2. **取得运行令牌。** 连接器安装命令中 `--token` 后面的长字符串就是所需令牌。只复制令牌，不要复制整段命令；不需要 Account API Token、Global API Key、cert.pem 或 tunnel UUID。
3. **更新 Render。** 上传本目录源码并使用根目录 Dockerfile 重新构建。在 Render Environment 设置 `CLOUDFLARE_TUNNEL_TOKEN`；`CLOUDFLARE_TUNNEL_PROTOCOL` 默认 `http2`。保存并重新部署。保持现有 `ADMIN_PASSWORD`、Turso 变量和 `TOOL_MODE=native`。
4. **添加域名路由。** 在此隧道的 Published application / Public hostname 中填写域名，例如 `api.example.com`。Service 类型选择 **HTTP**，URL 填写 **`127.0.0.1:10000`**，完整服务地址是 **`http://127.0.0.1:10000`**。如果你改过 `PORT`，同步修改这里的端口。
5. **确认 DNS。** Dashboard 通常自动创建指向 `<tunnel-id>.cfargotunnel.com` 的 CNAME。如域名已有 A/AAAA/CNAME，需要解决记录冲突。无需在 Render 的 Custom Domains 中绑定这个域名，也无需在容器配置 TLS 证书。
6. **切换客户端。** 打开 `https://api.example.com`，重新登录，在“系统设置 → 连接诊断”检查隧道。将客户端的服务地址改成该 HTTPS 域名。OpenAI 兼容客户端通常使用 `https://api.example.com/v1`；Claude Code 的 `ANTHROPIC_BASE_URL` 使用 `https://api.example.com`。切换/重启后新建会话，避免续接已丢失的内存连接。

云端设置不会因为修改本地文件自动生效；上述令牌、DNS 和域名路由必须在你的部署中配置。本次代码修改没有连接或修改你的云账号。

### 回源选项

- 同容器使用 HTTP 回源；不要为本地明文端口启用 HTTPS、HTTP/2 to origin 或 `noTLSVerify`。
- 默认保留请求原始 Host，不设置 HTTP Host Header 覆盖；这使镜像链接、重定向、Cookie 和独立 Artifacts 域名按访问域名工作。
- `WEB_UC_HOST` 仍只用于独立 Artifacts 沙箱。需要私有沙箱时，为另一个域名添加同样的 Tunnel 路由，再把这个纯域名填入 `WEB_UC_HOST`，不要使用后台主域名。
- 不用 Quick Tunnel / `trycloudflare.com`：官方说明该模式不支持 SSE；本方案使用具名的 remotely-managed tunnel。Dockerfile 包含固定版 cloudflared，不在容器启动时下载程序。

## 环境变量

| 变量 | 默认值 / 用途 |
| --- | --- |
| `CLOUDFLARE_TUNNEL_TOKEN` | 空时不启用；填写 remotely-managed tunnel 的运行令牌 |
| `CLOUDFLARE_TUNNEL_TOKEN_FILE` | 替代 TOKEN，指向容器内只含令牌的文件；不能与 TOKEN 同时设置 |
| `CLOUDFLARE_TUNNEL_PROTOCOL` | `http2`，使用 TCP；也支持 `auto`、`quic` |
| `CLOUDFLARED_BIN` | `cloudflared`；本地直接运行 Go 时，可指定已安装程序的路径 |
| `PORT` | Docker 默认 `10000`；必须与 Cloudflare Service URL 一致 |

Render Secret File 示例：创建 `/etc/secrets/cloudflare-tunnel-token`，内容仅为令牌，清空/删除 TOKEN 环境变量，设置 `CLOUDFLARE_TUNNEL_TOKEN_FILE=/etc/secrets/cloudflare-tunnel-token`。启动时校验文件、互斥配置、协议和可执行文件；错误会明确阻止启动，不会悄悄退回直连。

Docker Compose 已转发上述 token、token-file、protocol 及 `WEB_UC_HOST`。使用文件方式时还需自行将 Secret File 挂载到容器中对应路径。程序本身不读取 `.env`；Compose 负责读取并注入。

默认 `http2` 避免依赖出口 UDP；连接 Cloudflare 使用 **TCP 7844**，不是浏览器的 HTTP/2 回源开关。若使用 QUIC，需要 **UDP 7844**。`auto` 由 cloudflared 协商和回退。连接器只继承必要的系统路径/证书变量，不继承管理员、Turso 或 Claude 凭据；它自己的 Go 内存目标为 64 MiB，与网关独立。

## WAF、Access 和流式请求

若新域名仍出现 403 HTML，先在 Cloudflare Security Events 按域名、时间和 `CF-Ray` 查对应规则。针对误报的规则和 API 主机名调整匹配/例外，保留网关 API Key 鉴权；不要把所有主机和路径整体关闭防护。Tunnel 连接成功不等于 WAF 已放行。

API 客户端无法完成交互式 Managed Challenge 或 Access 登录页面。若你为域名启用了这些规则，需给机器客户端配置适合的规则或 Access service token。普通 Bot Fight Mode 不支持 WAF Skip 规则；不要误以为新增 Skip 后必然放行，应按 Cloudflare 官方说明选择适合该 API 的配置。

API、管理接口、健康检查禁止缓存；Messages、Chat、Responses、镜像 SSE 和账号导入流包含 `no-transform` / `X-Accel-Buffering: no`，原生 API 保留 15 秒心跳。域名侧不要用 Cache Everything / Edge TTL 等规则覆盖这些源站指令，API 路径应绕过缓存。长生成建议使用 `stream=true`；非流式请求仍受 Cloudflare 读取超时约束，不能通过设置本地超时解除。

## 诊断与验收

`/healthz` 是进程存活检查，继续作为 Render 的 healthCheckPath。`/readyz` 检查数据库及已配置的隧道；故障时返回 503 和 `component: database` 或 `component: tunnel`。后台连接诊断展示三条独立结果：隧道、数据库、Claude 上游。隧道探测仅访问 loopback metrics 的 `/ready`，两秒超时、不走代理、不跟随重定向；metrics 不对公网监听。

“隧道已连接”仅说明至少有一条 Cloudflare 连接。域名路由、DNS、TLS、WAF、Access 必须通过公网入口另行验证。认证诊断接口不返回令牌；公开就绪接口也不暴露连接器配置。

使用 Python 3 标准库先检查入口，无需 Claude sessionKey 或调用模型：

```powershell
$env:GATEWAY_BASE_URL = 'https://api.example.com'
$env:GATEWAY_API_KEY = '后台创建的网关 API 密钥'
python scripts/verify_ingress.py
python scripts/verify_ingress.py --compare-url https://你的服务.onrender.com
```

成功判据是 **HTTP 400 + JSON + 应用请求 ID + messages 为空的本地校验错误**。脚本强制 `messages=[]`，两个支持的接口都会在联系上游前拒绝请求。400 在此是刻意期望的结果，不表示实际生成已经验收。

如需比较会被误拦的 system/tools 内容，可提供本地原请求 JSON：

```powershell
python scripts/verify_ingress.py --endpoint /v1/chat/completions --payload 请求.json --compare-url https://你的服务.onrender.com
```

脚本保留其他字段，替换 messages 并关闭 stream，不打印正文/密钥/完整 URL，不跟随跳转；可能被拒绝的请求体最多读取 64 KiB。参数文件只读取、不改写。**messages 内容会被移除，所以这不是原请求的逐字复现，也不能覆盖只由 messages 内容触发的 WAF 规则。** 原请求文件可能含敏感内容，仅对你管理的目标域名使用。脚本返回码只取决于主目标是否通过；比较入口失败仍会显示其分类。

入口通过后运行现有 `python scripts/verify_native.py`、`python scripts/verify_native.py --stream`，并重试此前误拦的实际请求。这些闭环脚本会真实调用账号，用于检验模型、工具续接和 SSE。

| 现象 | 检查重点 |
| --- | --- |
| Tunnel 未连接 / 1033 | 令牌是否有效、部署日志、出口 7844、连接器是否存活 |
| Tunnel 已连接，域名 502 | Service URL、HTTP/HTTPS、PORT、WEB_HOST 是否监听 loopback 或 0.0.0.0 |
| 403 HTML，无应用请求 ID | 当前入口的 WAF、Bot、Access；CF-Ray 可帮助定位，但单凭此头不能判定是哪一层 |
| 302 / Access 登录页 | 机器客户端没有满足 Access 策略；脚本会阻止跳转 |
| JSON 错误且有应用请求 ID | 请求已到应用；按认证、Turso、账号、Claude 出口或协议日志排查 |
| SSE 最后一次性出现 | 缓存/压缩/缓冲规则、是否使用流式客户端读取 |

## 进程与回滚

未设置令牌时仅运行 Go 网关。启用后 Go 进程先绑定 HTTP 端口，再启动 cloudflared；子进程意外退出时按 1、2、4…30 秒上限退避重启，短暂连接中断由 cloudflared 自身重连。它不会重放 API 请求，也不会因隧道断线自行重启网关。

令牌被复制到权限受限的临时目录/文件，仅通过文件路径交给 cloudflared；不会写入 UI 配置、Turso 或命令行。正常退出等待 Go 请求收尾（最多 10 秒），再给连接器 SIGTERM（最多等待 12 秒后终止），回收进程并删除临时凭据。Compose 已设置 30 秒停止窗口。实例被平台强制终止时仍遵循平台进程/临时磁盘生命周期。

回滚时删除 TOKEN/TOKEN_FILE 并重新部署，客户端改回原 Render 地址即可；数据库不需要回滚。隧道连接器版本固定为 `2026.11.2`，升级镜像时可通过构建参数 `CLOUDFLARED_VERSION` 指定经验证的新版本。

## 官方资料

- [Render 入站 Cloudflare 防护](https://render.com/articles/how-render-handles-ddos-attacks)
- [Cloudflare Tunnel 与出站连接](https://developers.cloudflare.com/tunnel/)
- [创建 Tunnel 和域名路由](https://developers.cloudflare.com/tunnel/get-started/)
- [Quick Tunnel 的 SSE 限制](https://developers.cloudflare.com/tunnel/get-started/quick-tunnels/)
- [运行参数和 token-file](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/configure-tunnels/cloudflared-parameters/run-parameters/)
- [Tunnel 网络排错 / 7844](https://developers.cloudflare.com/tunnel/troubleshooting/)
- [连接器就绪端点](https://developers.cloudflare.com/cloudflare-one/networks/connectors/cloudflare-tunnel/deployment-guides/kubernetes/)
- [no-transform 与压缩](https://developers.cloudflare.com/speed/optimization/content/compression/)
- [Bot Fight Mode 例外限制](https://developers.cloudflare.com/bots/get-started/bot-fight-mode/)

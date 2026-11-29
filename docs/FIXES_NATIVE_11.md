# native.11 修改与验证记录

版本 `v1.3.9-native.11`，日期 2026-11-29（America/New_York）。目标是适配现有 Render + Turso 部署的入口 WAF 误拦截。按照本次明确要求，没有新增保活、定时访问或休眠处理。

## 解决方式

此前 native.10 记录的现象是 Render 公网入口返回 403 HTML，缺少本应用请求 ID、也未进入调用日志。本次增加可选的同容器 Cloudflare Tunnel：自有域名 → Cloudflare → cloudflared → `http://127.0.0.1:10000`。域名不再回源 Render 的公网入口。

这是一条可配置的新入口，并非代码直接关闭 Render WAF。Cloudflare 自有域名的 WAF、Bot、Access，以及 Render → Claude.ai 的上游限制仍分别存在。公网是否恢复必须使用实际域名和原误拦请求验收；本次没有云端配置凭据，没有声称已经完成线上修复。

## 修改内容

| 位置 | 内容 |
| --- | --- |
| `Dockerfile`、许可证 | 内置官方 cloudflared `2026.11.2`，固定版本，不在启动时下载；镜像构建时执行版本检查；保留 Apache-2.0 许可 |
| `internal/tunnel/` | 环境变量/Secret File 二选一；检查配置、文件大小和程序路径；默认 HTTP/2 出站连接；私有临时令牌文件；剥离子进程中的管理员/Turso/Claude 等凭据 |
| 隧道进程 | 先绑定服务端口，再启动子进程；退出后 1–30 秒有上限退避重启；正常停止发送 SIGTERM，超时终止并等待回收；清理临时凭据 |
| 诊断与健康检查 | 后台区分隧道、数据库、Claude 上游；`/readyz` 按组件返回故障；`/healthz` 继续独立用于 Render 健康检查，避免瞬时断线触发服务重启 |
| API / SSE | 动态接口禁止缓存；账号导入流补齐 `no-transform`；API 与镜像流补充 `no-store`，保留原有流式心跳与协议 |
| 后台错误提示 | 无应用请求 ID 的 HTML 403/503 或 challenge 提示排查入口 WAF/Access，不再只有笼统的 JSON 解析失败；不展示边缘原始 HTML |
| 启动与清理 | `main` 中错误通过 `run()` 返回，避免直接 `os.Exit` 跳过数据库/会话清理；监听地址使用 `net.JoinHostPort` 支持 IPv6 |
| Compose / Blueprint | 转发可选隧道变量；补齐已有 `.env.example` 中 `WEB_UC_HOST` 原先没有注入 Compose 的问题；Compose 设置 30 秒停止窗口 |
| `scripts/verify_ingress.py` | 新增部署验收工具，发送强制空 messages 的本地校验请求；可对比隧道与 Render，分类本地校验、认证失败、HTML 拦截、重定向和连接异常；拒绝跳转，避免凭据被带到登录页 |
| CI / 文档 / 版本 | 更新 README 和版本；把 Tunnel 创建、域名回源、WAF/Access、客户端及验收完整整合进 Render + Turso 教程，独立 Tunnel 文档作为补充参考；CI 增加 Docker 构建与连接器版本检查 |

隧道令牌没有加入 UI 可修改设置或 Turso schema；本次不新增数据库迁移。未设置令牌时不启动 cloudflared。请求不做内容改写来躲避 WAF，不变更工具权限判定，也不自动重放生成请求。

## 已验证

- `go test ./... -count=1 -timeout 120s`、`go test -race ./... -count=1 -timeout 120s`、`go vet ./...` 通过。包括原有官方 SDK、工具会话、数据库协议和镜像测试。
- 临时专项测试覆盖关闭隧道、默认及非法协议、令牌互斥、超长/空/不存在的 Secret File、找不到程序、启动失败清理、意外退出后退避重启、停止后子进程回收及令牌删除。
- 上述进程测试在 Windows 和 Linux/WSL 都通过；Linux 同时检查文件权限 0600 和 SIGTERM 停机。
- Linux 实际网关 + 模拟连接器验证：连接正常时 `/readyz=200`，连接异常时 `/readyz=503` 且 `component=tunnel`，两种情况下 `/healthz=200`；后台返回对应状态；正常停机不遗留连接器或临时凭据。
- Windows/Linux 实际网关使用临时 SQLite：版本、存活/就绪、后台诊断、鉴权、动态缓存头通过；Messages/Chat 两条入口校验均返回预期本地 400，无账号池、无模型调用；对比 CLI 正常返回。
- Python 临时 HTTP 服务器验证入口脚本的 HTML 403/503、应用 401、重定向禁止、错误 400、缺少请求 ID、原 JSON 文件不被修改，以及原 messages 被清空。现有 Python 验收脚本单元测试通过。
- `node --check web/app.js` 和独立 JS 执行验证通过，确认边缘 HTML 与有应用标识的错误走不同提示。
- 两份 Compose `config --quiet` 通过；`CGO_ENABLED=0` 的 Windows amd64、Linux amd64/arm64 构建通过。
- 从官方 GitHub Release 获取 Linux cloudflared `2026.11.2` 并校验 SHA-256：`56f13335143ec0e22772963290683a84a04114a35ec64cbc794a4d39ff9bb8cf`。确认静态链接、版本正确，实际运行本项目使用的参数组合，程序成功解析全部参数并拒绝故意无效的本地令牌，错误输出没有泄露令牌。

## 验证边界

本机 Docker 守护进程不可用，完整 Docker 镜像构建/运行未在本机完成；CI 已加入对应检查，但本次未触发远端 CI。Linux 构建、官方二进制验证、Compose 解析和模拟连接器不能替代 Render 部署验收。

没有使用真实 Cloudflare Tunnel 令牌、没有变更域名 DNS 或安全策略、没有连接真实 Turso Cloud 或调用 Claude 账号。公网连通、SSE 经真实 Cloudflare 的逐块交付、原误拦请求恢复，仍需按照 [部署说明](DEPLOY_CLOUDFLARE_TUNNEL.md) 执行。

入口脚本保留原请求的 system/tools 等字段但移除 messages，不能复现仅由 messages 内容触发的 WAF 规则。它只证明校验请求进入应用，不证明实际生成或工具闭环成功。

## 清理与交付

本次临时 Go 测试、Python 联测脚本、模拟进程、下载的连接器、跨平台测试二进制、临时 SQLite/日志及 `.tunnel-work` 目录均在验收后删除；已有测试、历史源码包和历史记录保留。

`scripts/verify_ingress.py` 是随项目交付的部署验收工具，不是临时测试产物。详细设置见 [Cloudflare Tunnel 部署](DEPLOY_CLOUDFLARE_TUNNEL.md)。

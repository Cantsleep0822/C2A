# native.7 修复记录

版本：`v1.3.5-native.7`。日期：2026-11-29。

## 后台卡住的原因与修复

旧版 `initAdmin()` 在绑定导航和加载账号之前无条件执行 `new TomSelect(...)`，依赖浏览器访问 jsDelivr。CDN 连接失败时抛出 `TomSelect is not defined`，页面已显示但初始化提前终止，所有侧栏按钮尚未绑定事件，账号表和模型栏保留初始“加载中”。这比数据库响应慢更符合截图中“所有栏目均无法点击”的现象。

本地 Chromium 已实际复现：加载原版页面并阻断外部 CDN，产生上述异常，点击日志栏目无效。这确认了代码中的可复现故障路径；没有访问用户线上浏览器控制台，不能断言每次线上卡住都只有这一个原因。本机对该 CDN 的只读访问也被连接重置，但本机网络结果不能代替用户浏览器的网络记录。

修复包含：

- Tom Select 2.6.2、Chart.js 4.6.1、marked 18.1.2 随 Go 二进制和 Docker 镜像分发，从本服务 `/static/vendor/` 加载。保留原版本以减少变动，下载时核验 npm 包的 SHA-512，记录单文件 SHA-256 和 MIT 许可证。
- 脚本使用 `defer`，可选组件缺失时保留原生选择器、模型输入、统计数据和纯文本更新记录；概览组件缺失也不影响其他栏目。
- 后台 JSON 请求超时包含响应体读取；账号、模型和日志读取失败明确显示错误，避免一直显示“加载中”或把失败显示为零条数据。登录、号池与版本读取也设置期限；长时间生成的 SSE 不套用后台 JSON 的短时限。

## 为什么有效账号也会收到 native_accounts_busy

旧错误由网关本地账号选择器返回，发生在发送 Claude 生成请求之前。它同时覆盖：账号记录为空、数据库失败、账号被标为失效、模型目录未同步、模型不匹配、缓存额度、错误后的冷却以及活动 completion 达到上限。因此这条日志不能证明 sessionKey 无效或账号没有额度。用户已确认凭据有效且仍有额度，本次重点修复本地筛选与占用问题。

确认并修复的代码问题：

1. 读取 Turso 账号失败被吞掉，选择器收到空列表。现在数据库错误单独上报，后台账号、模型和调用日志接口也返回失败状态。
2. 旧筛选检查所有缓存用量窗口，只要 `utilization >= 1` 且未到重置时间就屏蔽整个账号，可能把其他模型专属额度错误地用于当前请求。现在仅参考最近五分钟、明确 `exceeded_limit` 的全局 `5h/7d` 记录；`within_limit`、已启用超额用量、模型专属窗口、过期记录和已重置窗口不据此排除账号。真实上游 429 仍被尊重。五分钟后允许上游重新验证，避免旧缓存长期错误屏蔽有效账号。
3. 没有任何账号的模型记录匹配时，对旧记录进行一次限频刷新（每账号最多一分钟一次、每请求最多两账号、刷新总期限八秒）。不改凭据，不因刷新失败把账号标为过期，不发起模型生成；仍无法确认的模型会明确报错。
4. 每账号四个活动 completion 名额被占满时，最多等待三秒。名额释放通过通知唤醒，不反复查询 Turso；取消请求立即退出等待。等待工具结果的真实连接仍占名额，不能为了扩大并发把正在执行的工具连接断开。
5. 已断开的工具流、已到连接期限的流在清理与新请求时回收；忽略不含内容的 `ping`，避免心跳填满小缓冲后阻止读取 EOF。正常完成、取消和错误释放占用。
6. 首轮不合法的 container / continue 请求曾在释放清理逻辑之前返回，留下预占名额。现在这类请求也立即清理；容量满时续接已完成会话不会错误回收该会话。
7. 冷却时间与错误响应的 `Retry-After` 对齐。上游明确的等待时间优先；未提供时限流默认 60 秒，连接错误或过载默认 5 秒，避免本地已冷却一分钟但客户端每两秒重复请求。

后台账号页新增活动生成、等待工具结果、总会话数、每账号上限及具体不可用原因。公开错误中的 `details` 仅含分类计数，不含邮箱、Cookie 或 sessionKey。

| 条件 | HTTP / error.code | 建议 |
| --- | --- | --- |
| 数据库读取失败 | 503 `native_database_unavailable` | 检查 Turso 连通性；按 Retry-After 重试 |
| 数据库中确实没有账号 | 503 `native_accounts_missing` | 导入账号 |
| 缺少套餐 / 模型记录 | 503 `native_models_unsynced` | 后台刷新账号，核对模型目录 |
| 已知目录没有所请求模型 | 404 `native_model_unavailable` | 使用 `/v1/models` 返回的名称 |
| 生成 / 待回传工具占满 | 429 `native_accounts_busy` | 完成工具回传或稍后重试 |
| 现有会话再次生成时名额满 | 429 `native_account_capacity` | 重试原会话，历史保留 |
| 全局会话容量满 | 429 `native_capacity` | 等待、完成任务或释放自己的闲置会话 |
| 上游错误后的短暂冷却 | 429 `native_accounts_cooling_down` | 遵守 Retry-After |
| 新鲜全局额度记录耗尽 | 429 `native_quota_exceeded` | 等待记录重验证 / 额度重置 |

JSON 和 SSE 错误使用原生 SDK 熟悉的 `rate_limit_error`、`not_found_error`、`invalid_request_error` 等 `error.type`，具体诊断位于 `error.code`；JSON 还提供 `X-Native-Error`，请求 ID 继续关联 Render 日志。前置配置问题不再一律提示“两秒后重试”。

## Turso 与请求生命周期

账号读取接收请求 context；其余后台数据库读写和配置持久化设置操作期限，避免故障连接长期占住连接池。账号、日志列表不会将数据库异常包装成成功空结果。远程数据库空闲连接最多保留 20 秒。

检查当前固定版本 libSQL Go 驱动后发现，隐式事务 `Commit/Rollback` 使用 `context.Background()`。项目中的仓库写入都是单条原子语句，远程连接现关闭 GORM 默认的额外事务，保留 SQLite 单语句原子性，使操作期限覆盖实际请求。本地 SQLite 路径不变。明确使用多语句事务时仍需要单独设计生命周期。

## 验证与交付边界

已完成以下验证：

- `go test -race ./... -count=1 -timeout 120s` 全部通过；最后一处流式通用错误格式修改后单独重跑适配器竞态测试通过。原有官方 Anthropic / OpenAI SDK、JSON/SSE 工具闭环与镜像代理测试包含在全量检查中。
- 新增回归：可用账号与额度误筛选、超额用量、冷却时长、模型缺失与限频同步、容量等待与取消、无数据库轮询、断流清理、心跳阻塞、已完成会话续接、不合法首轮请求名额泄漏，以及上游两种 Retry-After 格式。
- 数据库回归：空账号与读取失败区分、请求取消、真实 libSQL HTTP 驱动连接模拟 Hrana 服务器的迁移/写入/序列化及超时退出。没有使用真实 Turso Cloud。
- Chromium 先复现旧版 CDN 失败后的完整卡死；再验证修复版正常资源与所有可选依赖缺失两种情况。八个栏目、账号读取、模型选择、配置值、版本记录、接口失败与响应体停滞均通过，未产生未捕获 JavaScript 异常，不发起外部 CDN 请求。
- `go vet ./...`、两份 JavaScript 语法检查和原有 Python 离线测试通过。
- Windows amd64、Linux amd64 均以 `CGO_ENABLED=0` 编译成功；最终资源已嵌入两个产物。
- 实际启动 Windows 二进制，用独立本地 SQLite 数据库验证健康与就绪、版本、鉴权、创建 API 密钥、空账号池精确错误、request_id 对应的持久日志、浏览器登录/退出与全部栏目。重启后配置、密钥与日志仍存在。验证发现并修复了统一 JSON 请求对退出登录 HTTP 204 空响应的兼容问题；随后全部启动检查通过。

交付源码包：`artifacts/claude2api-v1.3.5-native.7-source.zip`；双平台产物位于 `dist/`，SHA-256 见 `artifacts/SHA256SUMS.txt`。临时浏览器脚本、模拟服务、测试库、运行日志、修改前备份和审查 diff 已清理；原有测试文件中的回归断言保留。当前目录没有 Git 元数据，因此没有创建提交或推送。

没有连接用户的 Render 服务、Turso Cloud 或真实 Claude 账号，没有消耗用户模型额度。Render 免费服务的休眠、出口网络与网页协议本身的限额不能由本地测试证明正常。此项目仍通过网页 completion / tool_result 连接适配三种 API：原生工具连接无法跨进程重启恢复，官方 API 的全部参数、缓存与计费 token 语义也不能完全复刻。

## 部署

1. 将本工作区或新的 `v1.3.5-native.7` 源码包用于 Render 重新构建；只刷新浏览器不会替换嵌入二进制的资源。
2. 部署完成后核对后台左下角版本并强制刷新一次。账号页点击“刷新”读取数据；需要重新同步上游套餐和模型时用“一键刷新”。保留现有有效 sessionKey。
3. 在 Claude Code 新建会话测试工具回传；旧进程的活动工具连接不能在重部署后续接。
4. 如果仍失败，按新的 `error.code`、`details`、`Retry-After` 和 request_id 对照后台及 Render 日志。`native_accounts_busy` 现在仅代表符合条件的账号名额实际被占用。

## 参考

- [Tom Select 初始化 API](https://tom-select.js.org/docs/api/)：控件依赖加载与实例访问。
- [Anthropic API 错误](https://platform.claude.com/docs/en/api/errors)：标准错误类型、请求 ID 与重试相关状态。
- [Anthropic SSE](https://platform.claude.com/docs/en/build-with-claude/streaming)：流内错误与事件协议。
- [Turso Go 参考](https://docs.turso.tech/sdk/go/reference)：远程 libSQL 驱动；同时核对本机 go.mod 固定驱动实现。
- [Render 免费服务](https://render.com/docs/free)：空闲休眠与平台限制；不是本次所有按钮失效的直接证据。

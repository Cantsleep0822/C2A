# 上游与许可证

Go 网关使用 [santhosh-tekuri/jsonschema](https://github.com/santhosh-tekuri/jsonschema/tree/v6.0.3) `v6.0.3` 校验独立 JSON 输出。Apache-2.0 许可证见 [licenses/jsonschema-APACHE-2.0.txt](licenses/jsonschema-APACHE-2.0.txt)。

Docker 镜像另包含 [Cloudflare cloudflared](https://github.com/cloudflare/cloudflared/releases/tag/2026.11.2) `2026.11.2`，直接从官方 `cloudflare/cloudflared:2026.11.2` 镜像复制原始可执行文件，未修改其源码。Apache-2.0 许可见 [licenses/cloudflared-APACHE-2.0.txt](licenses/cloudflared-APACHE-2.0.txt)。由本项目启动为独立进程，未链接进 Go 网关；只有提供隧道令牌时才启动。

后台现在随二进制打包以下 MIT 前端依赖，不在浏览器中依赖第三方 CDN：Tom Select 2.6.2、Chart.js 4.6.1、marked 18.1.2。原许可证分别保存在 `licenses/tom-select-MIT.txt`、`licenses/chart.js-MIT.txt`、`licenses/marked-MIT.txt`。资源来自 npm 官方注册表，已核对包的 SHA-512 integrity；版本、下载来源和文件 SHA-256 见 `web/vendor/manifest.json`。

此版本基于 [basketikun/claude2api](https://github.com/basketikun/claude2api)，审查与导入版本 `66340b782f1e80384267e85ab932825931c0e552`，保留根目录 MIT LICENSE（Copyright (c) 2026 basketikun）。

原生网页工具流程移植 / 改写自 [mirrorange/clove](https://github.com/mirrorange/clove)，参考版本 `0bdbbb4867d0b619cfabc8d04dad2afb714f80dc`。原 MIT 许可证保存在 [licenses/clove-MIT.txt](licenses/clove-MIT.txt)（Copyright (c) 2025 orange）。

对应逻辑包括 `tools` 请求字段、结构化工具事件、`tool_result` 提交、保留 completion 连接等待工具结果。本版本使用 Go 实现，额外加入会话所有者验证、账号占用、过期回收、协议错误和三种 API 适配。未引入 Clove OAuth 路径或 Python 运行时。

不包含 chat2work。

网页搜索转换另参考 [Huan-zhaojun/clove 的 ClaudeWebProcessor](https://github.com/Huan-zhaojun/clove/blob/main/app/processors/claude_ai/claude_web_processor.py) 与 [Claude 客户端](https://github.com/Huan-zhaojun/clove/blob/main/app/core/external/claude_client.py)，于 2026-11-28 核对源码。客户端文件 blob 为 `b4c134ec18697ea129bcbf46de1c2f9bb89f1d3f`。该分支 LICENSE 同为 Copyright (c) 2025 orange 的 MIT，许可文本已保留。采用的协议要点是 `web_search_v0`、`enabled_web_search` 和服务端搜索不断开 completion 流。

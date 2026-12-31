<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="brand/logos/lockup-white.svg">
    <img src="brand/logos/lockup-black.svg" alt="SubLane" width="420">
  </picture>
</h1>

<p align="center">
  <strong>Alumos/SubLane</strong> · 自托管 AI 网关，统一管理订阅账号、API 渠道和团队用量
</p>

<p align="center">
  <a href="README.md">English</a> · <a href="#快速开始">快速开始</a> · <a href="https://github.com/Alumos/SubLane/releases/latest">最新版本</a> · <a href="#界面预览">界面预览</a>
</p>

SubLane 把 Codex、Claude 等订阅账号和按量计费的 API 渠道接入同一个网关。管理员按工作空间隔离团队，在资源组里指定可用模型、账号切换规则和预算。成员用网关地址和个人 API 密钥连接客户端，上游凭据由网关加密保存。

本仓库是 [murongg/SubLane](https://github.com/murongg/SubLane) 的独立维护分支。以 `v0.22.0-revised.3` 为例，`0.22.0` 是上游基线，`revised.3` 表示本分支在该基线上的第 3 次修订。

## 这个版本增加了什么

| 场景 | 具体变化 |
| --- | --- |
| 迁移已有账号 | 批量导入 Codex `auth.json`、CLIProxyAPI（CPA）多份 JSON 或 Sub2API 导出包。先预览并勾选账号，再逐条查看结果。若缺少 `access_token`，网关可通过所选代理用有效的 `refresh_token` 补齐。 |
| 继续已有对话 | 资源组支持同一服务商内的账号自动切换。还可开启会话粘性，让缺少显式会话 ID 的请求和子代理优先使用原账号。 |
| 管理客户端指纹 | Codex 和 Claude 可按账号学习、修改或重置客户端指纹。Codex 可配置设备和会话标识，Claude 可启用 Claude Code TLS 指纹并指定允许的出口地区。 |
| 接入 Claude | OAuth 授权支持粘贴 `code#state` 或完整回调地址。可只读查看重置卡余量、状态和到期时间，核销需在 Claude 官方用量页手动完成。 |
| 排查代理分流 | 可导入节点分享链接或 Clash/mihomo YAML。手动检测会分别显示 Claude 和 ChatGPT 的出口 IP、地区和延迟。可按需查询出口 IP 纯净度报告，或导出两类服务的路由规则。 |
| 用 Codex 生成和编辑图片 | 可在资源组中授权具体的 `gpt-image-*` 模型，按图片输入和输出分别计价。生成和编辑均支持 JSON，编辑还支持 multipart 文件上传。 |
| 核对用量和成本 | 支持按 API 密钥和账号查看用量明细。即使未配置用量分配，也能查看每把密钥的累计请求数、Token 和美元等价额度。可手动同步价格目录，并为用量分配自动补齐新模型价格。 |
| 维护工作空间 | 支持重命名工作空间，所有者可删除非默认工作空间。API 渠道可原地改名或更换密钥，保留资源组关联和请求历史。 |

## 快速开始

### 安装

准备 Bash、curl、jq、`sha256sum` 或 `shasum`，以及用于检查端口的 `ss` 或 `lsof`。运行发布版安装脚本，选择 Docker Compose 或 Linux 二进制。二进制模式需要可用的 systemd 用户服务。

```sh
curl -fsSL https://github.com/Alumos/SubLane/releases/latest/download/install.sh | bash
```

默认安装到 `./sublane`，监听 <http://127.0.0.1:8080>。Docker Compose 使用 `ghcr.io/alumos/sublane` 镜像，数据保存在挂载到 `/data` 的命名卷中。

### 完成第一次调用

1. 打开安装脚本输出的地址，创建管理员并为第一个工作空间命名。
2. 在「订阅账号」中授权或导入账号，或在「API 渠道」中填写上游地址和 API Key。验证连接并查看模型目录。
3. 在「资源组」中创建并启用一个组，加入已验证的资源。要与普通成员共享，在「成员管理」中为他们授权该组。
4. 在「API 密钥」中为该组创建个人密钥。按密钥的配置指南接入客户端，或导入 CC Switch。

将个人密钥保存到当前终端的 `SUBLANE_KEY` 环境变量，然后查询这把密钥能用的模型。

```sh
curl -fsS http://127.0.0.1:8080/v1/models \
  -H "Authorization: Bearer $SUBLANE_KEY"
```

在客户端选择列表中的文本模型，发送一条消息。打开「我的请求记录」，查看请求结果、首个输出耗时和路由选择原因。

## 资源组如何选择账号

假设一个组里有两个 Codex 订阅和一个按量计费的 API 渠道。使用默认设置时，第一个订阅额度用尽后，网关会尝试把可迁移的对话转到第二个 Codex 账号。两个订阅都不可用时，网关会返回错误。要让新请求使用付费渠道，需显式允许 API 回退或选择 API 渠道优先。

| 设置 | 新建组默认值 | 生效条件 |
| --- | --- | --- |
| 账号不可用时自动切换账号 | 开启 | 适用于可迁移的 Responses 和 Claude Messages 对话。账号额度耗尽、冷却至少 5 分钟、被停用、需要重新授权或被移出组时，尝试同组同服务商的其他账号。 |
| 会话粘性 | 关闭 | 开启后，缺少显式会话 ID 的请求可根据客户端元数据或首条消息等信息优先复用原账号。子代理可优先使用父会话的账号。 |
| 订阅不可用时允许转到 API 渠道 | 关闭 | 适用于订阅优先的混合组。仅含 API 渠道的资源组直接使用所选渠道。 |

切换时会保留可读对话和工具调用，并过滤原账号的加密推理状态。依赖 `previous_response_id` 等上游存储状态的请求仍需原账号。短时限流或并发已满也会保留当前绑定。

## 接入与用量

**订阅账号**支持 Codex、Claude、Antigravity、Grok Build、GitHub Copilot 和 Google AI Ultra。启用 Google AI Ultra 需要同时设置 `SUBLANE_GOOGLE_ULTRA_CLIENT_ID`、`SUBLANE_GOOGLE_ULTRA_CLIENT_SECRET` 和 `SUBLANE_GOOGLE_ULTRA_CLIENT_VERSION`。

**API 渠道**支持 OpenAI Chat Completions、Responses、Anthropic Messages 和 Gemini 上游协议，可使用平台预设或自定义 Base URL。使用官方地址的 OpenCode Go 渠道还可查看 5 小时、周、月用量窗口和重置时间。

| 客户端接口 | 路径 | 说明 |
| --- | --- | --- |
| OpenAI | `/v1/responses`、`/v1/chat/completions` | 支持 HTTP 和 SSE，Responses 另支持 WebSocket。 |
| Responses 压缩 | `/v1/responses/compact` | 仅限 Codex 订阅。 |
| OpenAI Images | `/v1/images/generations`、`/v1/images/edits` | 仅限 Codex 订阅，返回完整图片。 |
| Anthropic | `/v1/messages`、`/v1/messages/count_tokens` | 可用 `x-api-key` 传入个人密钥。 |
| Gemini | `/v1beta/models/{model}:generateContent`、`/v1beta/models/{model}:streamGenerateContent` | 可用 `x-goog-api-key` 传入个人密钥。 |

「等价额度」按当前模型目录的参考单价估算，价格同步后历史用量的估值可能变化。密钥显示「含未定价模型」时，金额仅覆盖有价格的部分。实际扣费以上游账单为准。管理员可另行设置成员请求频率、并发上限和按 Token 或美元计算的用量分配。

## 部署与升级

Linux amd64 和 arm64 镜像内置按需启动的 meowx-core，支持 VLESS、VMess、Trojan、Hysteria2、Miu v3、XWAN、Naive 等节点。使用独立二进制时，可通过 `SUBLANE_MIHOMO_BIN` 指定内核路径。普通 HTTP、HTTPS、SOCKS5 和 SOCKS5H 代理可直接使用。

安装脚本和管理界面都从 [Alumos/SubLane](https://github.com/Alumos/SubLane/releases) 检查更新。升级前先导出并验证备份。若通过脚本安装到了默认目录，在 `sublane` 目录的上一级运行以下命令。

```sh
curl -fsSL https://github.com/Alumos/SubLane/releases/latest/download/install.sh | bash -s -- --update --dir ./sublane
```

受支持的 Linux 实例可在安装或升级时添加 `--enable-updates`，通过独立的 systemd 用户服务启用「系统设置 → 软件更新」。

## 界面预览

以下截图来自只读演示，使用示例数据。点击可查看原图。

| 工作空间概览 | 订阅账号 | 团队用量 |
| --- | --- | --- |
| [<img src="docs/assets/screenshots/overview-zh-light.png" alt="工作空间概览：请求统计、用量趋势与活动热力图" width="220">](docs/assets/screenshots/overview-zh-light.png) | [<img src="docs/assets/screenshots/accounts-zh-light.png" alt="订阅账号：额度快照、验证状态与并发情况" width="220">](docs/assets/screenshots/accounts-zh-light.png) | [<img src="docs/assets/screenshots/usage-zh-light.png" alt="团队用量：请求统计、Token 总量与活动热力图" width="220">](docs/assets/screenshots/usage-zh-light.png) |

## 本地开发

Go 服务内嵌 React 管理界面，使用 SQLite 存储数据。开发环境使用 Go 1.26.10+、Node.js 24 和 pnpm 9.12.2。

```sh
git clone https://github.com/Alumos/SubLane.git
cd SubLane
make setup
make dev
```

打开 <http://127.0.0.1:5173>。如需浏览示例数据，用 `SUBLANE_DEMO=true make dev` 启动，然后在登录页选择「进入演示」。运行 `make check` 执行检查、测试和构建。

## 相关资料

- [本分支发布记录](https://github.com/Alumos/SubLane/releases) · [安装脚本](scripts/install.sh) · [Docker Compose 配置](docker.compose.yaml)
- 上游通用文档 · [备份与恢复](https://sublane.dev/docs/zh/backup) · [客户端协议](https://sublane.dev/docs/zh/protocols) · [用量分配](https://sublane.dev/docs/zh/allocations) · [系统架构](https://sublane.dev/docs/zh/architecture)
- [参与贡献](CONTRIBUTING.md) · [安全说明](SECURITY.md) · [品牌物料](brand/README.zh-CN.md)

SubLane 使用 [AGPL-3.0-only](LICENSE) 许可。依赖与改编组件的许可见[第三方声明](THIRD_PARTY_NOTICES.md)。

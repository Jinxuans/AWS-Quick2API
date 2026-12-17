# quick2api

**把你自己的 Amazon Quick 账号变成 OpenAI Chat Completions / Responses / Anthropic Messages 兼容 API 的 Go 网关**：Claude Code、Codex 和各种 OpenAI 兼容客户端换个地址就能用，工具调用走原生通道，多账号自动调度，自带 Web 管理控制台。

[![Release](https://img.shields.io/github/v/release/Jinxuans/AWS-Quick2API?sort=semver)](https://github.com/Jinxuans/AWS-Quick2API/releases)
[![License: MIT](https://img.shields.io/github/license/Jinxuans/AWS-Quick2API)](LICENSE)
[![Go](https://img.shields.io/github/go-mod/go-version/Jinxuans/AWS-Quick2API)](go.mod)
![Platforms](https://img.shields.io/badge/platform-linux%20%7C%20macOS%20%7C%20windows%20%7C%20docker-blue)

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/screenshots/overview-dark.png">
    <img src="docs/screenshots/overview-light.png" alt="quick2api 控制台概览：账号池状态条、配额、24 小时流量与最近请求" width="860">
  </picture>
</p>

> [!IMPORTANT]
> **合规声明**
>
> - 本项目是**非官方**的第三方开源项目，与 Amazon、AWS 及 Amazon Quick 没有任何隶属、授权或背书关系；文中的产品名只用来说明兼容对象。
> - 使用者必须拥有自己合法持有的 Amazon Quick 账号，并遵守 AWS 的服务条款与适用的法律法规；账号被限制、停用或产生的费用等后果由使用者自行承担。
> - 本项目**不提供、不出售、不分发**任何账号或凭证。
> - 按 MIT 许可证“原样”提供，不附带任何形式的担保。

[English](README_EN.md) · [文档索引](docs/README.md) · [发布页](https://github.com/Jinxuans/AWS-Quick2API/releases)

## 为什么用 quick2api

- **工具调用开箱即用。** 很多网关要从模型的文字里解析标签，格式一乱工具就丢。quick2api 直接转发 Quick 的结构化 `tool_call` 帧，工具名按客户端声明原样回填；每轮预加载客户端工具所在的技能，新会话里模型第一次调用工具就能成功。模型一步里并行调用的多个工具会一次回齐，Claude Code 可以并发执行。
- **长对话不用反复重放。** 同一段历史命中后复用云端会话，只发新增的一轮；`/v1/responses` 支持 `previous_response_id`；历史在某条用户消息处对不上时，网关从那里分支续接，而不是把整段历史重新导入一遍（长对话的重新导入要一到几分钟，还会重写提示词缓存）。
- **多账号池自己调度。** 新对话按「会话剩余 × 月度剩余 × 空闲连接」加权分配，限流和配额耗尽的账号自动冷却，全部不可用时返回带 `Retry-After` 的 `429`；令牌提前刷新，每个账号可以配独立出口代理；增删账号热重载，不用重启。
- **给每个人发自己的 Key。** 每个推理 Key 可限制可用模型、过期时间、每日请求数、总 Token 数、并发、每分钟请求数和来源 IP；`upstream` / `local` 两种计量方式，可导出最近 31 天的用量 CSV，带 Prometheus 指标，也可以作为渠道接入 new-api。
- **每次请求都查得到。** 每段对话一个 JSONL 日志，记录路由、复用路径、用量和延迟；可选记录对话正文与图片，在控制台里按内容搜索，打开请求详情看到它由哪个账号处理、每个阶段花了多久。
- **更新不断线。** 控制台一键从 GitHub Release 更新并校验 `SHA256SUMS`；Linux / macOS 上新旧进程交接，更新期间不拒绝请求，进程号也不变。
- **一个文件就能跑。** Linux / macOS / Windows × amd64 / arm64 共 6 个平台的静态二进制，另有 `linux/amd64`、`linux/arm64` 的 Docker 镜像；控制台编译进程序，首次启动不需要任何配置文件，管理密码和 API Key 自动生成。
- **自带控制台。** 账号池状态条、首次使用引导、API Key 页（带 Claude Code / Codex 配置片段）、请求详情抽屉、在线编辑配置、浅色 / 深色主题、中文 / English 界面，手机上也能看。
- **默认保守。** 只监听本机回环地址；`/v1/*` 永远不会在没有 Key 时开放；占位符 Key 直接拒绝启动。

## 和什么一起用

| 客户端 | 协议与地址 | 说明 |
| :--- | :--- | :--- |
| Claude Code | Anthropic Messages：`http://127.0.0.1:18082`（`/v1/messages`） | 配置见[快速开始](#快速开始)；兼容处理见[客户端兼容说明](docs/api.md#客户端兼容说明) |
| Codex CLI | OpenAI Responses：`http://127.0.0.1:18082/v1`（`/v1/responses`） | 支持 `previous_response_id`，配置见[快速开始](#快速开始) |
| Cherry Studio、OpenAI SDK 等 | OpenAI Chat Completions：`http://127.0.0.1:18082/v1` | 在客户端填 Base URL 与 Key，示例见 [curl 与 Python 示例](docs/api.md#客户端调用示例) |
| new-api、One API 等聚合网关 | 渠道类型 OpenAI Compatible | 建议设置见[接入聚合网关](docs/billing-and-gateways.md#接入-new-api-等聚合网关) |

控制台的 API Key 页还会按 Claude Code、Codex CLI、OpenAI 兼容和 CC Switch 生成现成的配置片段。模型 ID 是三个档位：`quick-fast`、`quick-balanced`、`quick-smart`，思考强度可以用 `reasoning_effort` 或模型名后缀控制，详见[模型与推理控制](docs/models.md#支持的模型与推理控制)。

## 界面一览

<table>
  <tr>
    <td width="50%"><img src="docs/screenshots/accounts.png" alt="账号池：状态条、筛选、配额进度与批量操作"><br><sub><b>账号池</b>：状态条按真实数量分段，点击筛选；配额、冷却倒计时、批量操作都在列表里。</sub></td>
    <td width="50%"><img src="docs/screenshots/keys.png" alt="API Key 页：每个 Key 的限制与用量，以及客户端配置片段"><br><sub><b>API Key</b>：每个客户端一个 Key，分别限制模型、额度与来源 IP，并给出现成的客户端配置。</sub></td>
  </tr>
  <tr>
    <td width="50%"><img src="docs/screenshots/requests.png" alt="请求记录：列表与请求详情抽屉"><br><sub><b>请求记录</b>：上游 Token 与本地 Token 并列；点开一行看处理过程，也可搜索对话内容。</sub></td>
    <td width="50%"><img src="docs/screenshots/login-en.png" alt="English login page of the console"><br><sub><b>中文 / English</b>：登录页和侧边栏都有语言开关；另有浅色与深色主题。</sub></td>
  </tr>
</table>

<p align="center"><img src="docs/screenshots/accounts-mobile.png" alt="手机上的账号池页面" width="280"><br><sub>窄屏上侧边栏收进菜单，手机上也能看账号池和请求。</sub></p>

## 快速开始

需要一个或多个**你自己持有**的 Amazon Quick 账号（项目不提供账号）。第一次启动不需要写任何配置文件。更完整的步骤见[快速开始（完整版）](docs/getting-started.md)。

**方式 A：Docker Compose**

```bash
git clone https://github.com/Jinxuans/AWS-Quick2API.git && cd AWS-Quick2API
mkdir -p data && sudo chown -R 10001:10001 data   # Linux：把数据目录交给容器内用户；macOS / Windows 可省略 chown
docker compose up -d
docker compose logs | grep -E 'generated (random admin password|API key) ->'
```

镜像是 `ghcr.io/jinxuans/aws-quick2api:latest`，数据都在宿主机的 `./data`，端口只发布到宿主机回环 `127.0.0.1:18082`。升级用 `docker compose pull && docker compose up -d`。

**方式 B：预编译二进制**

到 [Releases](https://github.com/Jinxuans/AWS-Quick2API/releases) 下载对应平台的压缩包（Linux / macOS 为 `.tar.gz`，Windows 为 `.zip`，`SHA256SUMS` 可用来校验），不需要安装 Go：

```bash
# Linux amd64 示例；<版本> 形如 v1.2.3，其他平台换成 Releases 里的文件名
curl -LO https://github.com/Jinxuans/AWS-Quick2API/releases/download/<版本>/quick2api_<版本>_linux_amd64.tar.gz
tar xzf quick2api_<版本>_linux_amd64.tar.gz && cd quick2api_<版本>_linux_amd64
./quick2api            # Windows：.\quick2api.exe；要改设置时 cp config.example.yaml config.yaml 后加 -config config.yaml
```

**管理密码与 API Key**：首次启动生成，**只打印到标准错误 `stderr`**（终端、`journalctl -u quick2api` 或 `docker compose logs`）。管理员用户名固定为 `root`，密码是 `generated random admin password -> …` 那一行，不落盘；想固定就设环境变量 `QUICK2API_ADMIN_PASSWORD`。推理 Key 以 `sk-q2a-` 开头，同时写入 `data/api_key.txt`，之后每次启动复用（Docker 方式下该文件属于容器用户，用 `sudo cat`）。

**添加第一个账号**：打开 `http://127.0.0.1:18082/admin/`，用 `root` 登录 → **账号池** → **「添加账号」** → 「OAuth 登录」→ **「登录新账号」**，在打开的 `quick.aws.com` 页面登录，并在 AWS 授权页点 **「允许」**。浏览器不在网关所在的机器上（例如远程 VPS）时，把浏览器停住的 `localhost` 地址粘贴回控制台即可。其他方式（命令行登录、JSON 导入、Windows 桌面端导入）见[账号接入](docs/accounts.md)。

> 池里只放网关专用的账号：网关会关掉账号的内置技能、定期清理它的 Agent Files 与记忆，不要放进自己日常使用的账号，见[固定行为](docs/configuration.md#固定行为)。

**发一个请求**

```bash
export API_KEY="$(cat data/api_key.txt)"
curl http://127.0.0.1:18082/v1/chat/completions \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"quick-fast","messages":[{"role":"user","content":"Hello!"}]}'
```

**Claude Code**（`~/.claude/settings.json`）：

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "http://127.0.0.1:18082",
    "ANTHROPIC_AUTH_TOKEN": "<data/api_key.txt 里的 Key>",
    "ANTHROPIC_DEFAULT_SONNET_MODEL": "quick-balanced",
    "ANTHROPIC_DEFAULT_OPUS_MODEL": "quick-smart",
    "ANTHROPIC_DEFAULT_HAIKU_MODEL": "quick-fast"
  }
}
```

**Codex**（`~/.codex/config.toml`，启动前 `export QUICK2API_API_KEY="$(cat data/api_key.txt)"`）：

```toml
model_provider = "quick2api"
model = "quick-smart"

[model_providers.quick2api]
name = "Quick2API"
base_url = "http://127.0.0.1:18082/v1"
wire_api = "responses"
env_key = "QUICK2API_API_KEY"
```

## 下一步

- [文档索引](docs/README.md)：所有文档一览
- [配置说明](docs/configuration.md)：`config.yaml`、固定行为、反向代理、请求日志、环境变量
- [账号接入与池管理](docs/accounts.md)：三种登录方式、热重载、`doctor` / `smoke` / `calibrate`
- [控制台使用指南](docs/console.md)：各页面、首次使用引导、API Key 页、主题与语言
- [部署与更新](docs/deployment.md)：从源码编译、一键更新、无缝更新、systemd / Nginx / Docker
- [客户端调用与 HTTP 接口](docs/api.md)：示例、兼容说明、接口速查
- [计费、网关与指标](docs/billing-and-gateways.md)：计费方式、用量导出、new-api、Prometheus
- [核心特性与模型](docs/models.md)：特性详解、模型与思考强度

## 常见问题

**账号被冷却了怎么办？** 瞬时限流（`rate_limited`）按 1–15 分钟指数退避，配额用尽（`usage_blocked`）会查询 `profile/usage` 并按会话 / 月度配额设置冷却；冷却状态保存在账号文件里，重启后接着用。控制台账号池可以看实时倒计时，也可以手动「清除冷却」。全部账号都不可用时请求返回 `429` 与 `Retry-After`。

**日志在哪？** 请求日志在 `data/logs/`，每段对话一个 JSONL，默认只记元数据；控制台的「请求记录」和「运行日志」页可以直接查看。对话正文默认不记录，需要时开启 `request_log_content`，见[请求日志](docs/configuration.md#请求日志)。

**怎么更新？** 控制台「设置」页的「版本与更新」卡片点「一键更新」；Docker 用 `docker compose pull && docker compose up -d`。见[在控制台更新](docs/deployment.md#在控制台更新)和[无缝更新](docs/deployment.md#无缝更新)。

**能同时跑多少请求？** 每个账号最多 5 条 Quick 连接，账号满了的请求排队（最多等 60 秒后返回 `429`）；全局上限 `max_concurrent_turns` 默认 200，单个 Key 还可以另设并发与每分钟请求数。账号越多并发越高。

**我的数据会被发到哪里？** 网关只和三类地址通信：你的 Quick 账号对应的 Amazon Quick / AWS 登录端点、GitHub（仅在你于控制台检查或执行更新时访问 Release）、以及你设置的告警 Webhook。点「探测出口 IP」时会请求 `api.ipify.org`。没有向项目作者上报使用数据的代码；运行指标只留在本机内存和数据目录里，对话正文默认不记录，开启后也只写本地文件。

**池里的账号可以是我自己日常用的吗？** 不建议。网关会关掉账号的内置技能、定期删除它的 Agent Files 并重置记忆，这些在 Quick 网页 / 桌面端也看得到。

## 安全提示

- **占位符 Key 拒绝启动**：`api_keys` / `admin_api_keys` 里含 `replace`、`change-me`、`your-key` 等占位符样式的值，启动直接报错；短于 16 个字符的 Key 会给出弱 Key 警告。
- **`/v1` 鉴权失败限流**：同一客户端 IP 在 5 分钟内错误 / 缺失 Key 20 次后，收到 `429` 并锁定 5 分钟。反向代理后面要把代理地址加进 `trusted_proxies`，见[反向代理与客户端 IP](docs/configuration.md#反向代理与客户端-ip)。
- **`/healthz` 精简输出**：匿名的远程调用者只得到 `{"status","service"}`，版本和账号数只给本机回环直连、控制台会话和管理 Key。
- **默认只监听回环**：`listen_addrs` 默认 `127.0.0.1:18082`，Compose 也只发布到宿主机回环；对外服务请放在 Nginx 等反向代理之后，见[生产环境部署](docs/deployment.md#生产环境部署指南)。
- **控制台登录**：同一 IP 连续 8 次密码错误锁定 5 分钟；推理 Key 不能调用 `/admin/*`。
- **凭证文件**：`config.yaml`、`data/` 含令牌与 Key，保持 `0600`（目录 `0700`），不要提交到公开仓库；开启对话正文记录后，正文会原样写盘。

完整说明见[安全注意事项](docs/security.md)。

## 许可证

基于 [MIT License](LICENSE) 开源，本项目基于 [anon0v0/quick2api](https://github.com/anon0v0/quick2api)（MIT）二次开发，云端会话传输部分移植自 [hnewcity/QuickWay](https://github.com/hnewcity/QuickWay)（MIT）；详见[致谢与 NOTICE](docs/security.md#许可证与致谢)。

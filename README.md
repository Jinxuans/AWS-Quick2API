# quick2api

**把 Amazon Quick 变成 OpenAI Chat Completions / Responses / Anthropic Messages 兼容 API 的单文件 Go 网关**：原生工具调用通道、多账号池、Key 策略与计量、完整对话日志、零停机更新，自带 Web 管理控制台。

[![Release](https://img.shields.io/github/v/release/Jinxuans/AWS-Quick2API?sort=semver)](https://github.com/Jinxuans/AWS-Quick2API/releases)
[![License: MIT](https://img.shields.io/github/license/Jinxuans/AWS-Quick2API)](LICENSE)
[![Go](https://img.shields.io/github/go-mod/go-version/Jinxuans/AWS-Quick2API)](go.mod)
![Platforms](https://img.shields.io/badge/platform-linux%20%7C%20macOS%20%7C%20windows%20%7C%20docker-blue)

> [!IMPORTANT]
> **合规声明**
>
> - 本项目是**非官方**的第三方开源项目，与 Amazon、AWS 及 Amazon Quick 没有任何隶属、授权或背书关系；文中的产品名只用来说明兼容对象。
> - 使用者必须拥有自己合法持有的 Amazon Quick 账号，并遵守 AWS 的服务条款与适用的法律法规；账号被限制、停用或产生的费用等后果由使用者自行承担。
> - 本项目**不提供、不出售、不分发**任何账号或凭证。
> - 按 MIT 许可证“原样”提供，不附带任何形式的担保。

## 亮点

- **原生 `tool_call` 通道**：工具调用以 Quick 的结构化 `tool_call` 帧回传，不从模型文本里解析标签；每轮预加载客户端工具所在的技能，新会话里模型第一次调用工具就能成功。
- **有状态的 Responses API**：`/v1/responses` 支持 `previous_response_id`，与 Chat Completions、Anthropic Messages 共用同一套云端会话复用；历史对不上时从用户消息处分支续接，不整段重新导入。
- **Key 策略与计量**：每个推理 Key 可限制可用模型、过期时间、每日请求数、总 Token 数和来源 IP；`upstream` / `local` 两种计量方式，带用量导出与 Prometheus 指标。
- **完整的对话日志**：每段对话一个 JSONL，记录路由、用量与延迟；可选记录对话正文与图片，在控制台里查看和检索。
- **无缝更新**：控制台一键从 GitHub Release 更新并校验哈希；Linux / macOS 上新旧进程交接，更新期间不拒绝请求。
- **单文件静态二进制 + Docker**：Linux / macOS / Windows × amd64 / arm64 共 6 个平台的预编译版本，另有 `linux/amd64`、`linux/arm64` 镜像；控制台用 `go:embed` 编译进程序，无外部依赖。

<details>
<summary><b>目录</b></summary>

- [快速开始](#快速开始)
- [编译、发布与更新](#编译发布与更新)
- [核心特性](#核心特性)
- [支持的模型与推理控制](#支持的模型与推理控制)
- [配置说明](#配置说明)
- [账号接入与多账号池管理](#账号接入与多账号池管理)
- [内置 Web 管理控制台](#内置-web-管理控制台)
- [客户端调用示例](#客户端调用示例)
- [接入 new-api 等聚合网关](#接入-new-api-等聚合网关)
- [生产环境部署指南](#生产环境部署指南)
- [HTTP 接口速查](#http-接口速查)
- [注意事项与许可证](#注意事项与许可证)

</details>

---

## 快速开始

需要一个或多个**你自己持有**的 Amazon Quick 账号（项目不提供账号）。第一次启动不需要写任何配置文件。

### 方式 A：Docker Compose

```bash
git clone https://github.com/Jinxuans/AWS-Quick2API.git && cd AWS-Quick2API
mkdir -p data && sudo chown -R 10001:10001 data   # Linux：把数据目录交给容器内用户；macOS / Windows 可省略 chown
docker compose up -d
docker compose logs | grep -E 'generated (random admin password|API key) ->'
```

`compose.yaml` 使用镜像 `ghcr.io/jinxuans/aws-quick2api:latest`，所有数据都在宿主机的 `./data`，端口只发布到宿主机回环 `127.0.0.1:18082`。升级用 `docker compose pull && docker compose up -d`；HTTPS 与反向代理见[生产环境部署指南](#生产环境部署指南)。

### 方式 B：预编译二进制

到 [Releases](https://github.com/Jinxuans/AWS-Quick2API/releases) 下载对应平台的压缩包，不需要安装 Go：

| 系统 | 架构 | 文件 |
| :--- | :--- | :--- |
| Linux | amd64 / arm64 | `quick2api_<版本>_linux_<架构>.tar.gz` |
| macOS | amd64（Intel）/ arm64（Apple 芯片） | `quick2api_<版本>_darwin_<架构>.tar.gz` |
| Windows | amd64 / arm64 | `quick2api_<版本>_windows_<架构>.zip` |

压缩包里有程序本身、`config.example.yaml`、`accounts.example.json`、`README.md`、`LICENSE` 和 `NOTICE`。`SHA256SUMS` 是所有压缩包的校验和，下载后可以用 `sha256sum -c SHA256SUMS` 核对。

```bash
# Linux amd64 示例；<版本> 形如 v1.2.3，其他平台换成上表的文件名
curl -LO https://github.com/Jinxuans/AWS-Quick2API/releases/download/<版本>/quick2api_<版本>_linux_amd64.tar.gz
tar xzf quick2api_<版本>_linux_amd64.tar.gz && cd quick2api_<版本>_linux_amd64
./quick2api            # Windows：.\quick2api.exe
```

没有 `config.yaml` 时程序只用默认值与环境变量，并在工作目录下创建数据目录 `data/`（账号、自动生成的 Key、会话状态和请求日志都在其中）。要改监听地址等设置时，复制示例配置再启动：

```bash
cp config.example.yaml config.yaml    # 按需编辑；api_keys 保持空数组即可自动生成 Key
./quick2api -config config.yaml
```

### 找到管理密码与 API Key

首次启动会生成两个凭证，**只打印到标准错误 `stderr`**（终端、`journalctl -u quick2api` 或 `docker compose logs`），不会进入控制台的日志缓冲区：

| 凭证 | 在哪里找 |
| :--- | :--- |
| 管理员密码（用户名固定为 `root`） | stderr 里的 `generated random admin password -> …`。它不会落盘，没有设置时每次启动都会重新生成；想固定，就设置环境变量 `QUICK2API_ADMIN_PASSWORD`（Compose 里取消 `compose.yaml` 中对应行的注释）或 `config.yaml` 的 `admin_password`。 |
| 推理 API Key（`sk-q2a-` 开头） | stderr 里的 `generated API key -> …`，同时写入 `data/api_key.txt`（`0600`），之后每次启动复用，随时可以 `cat data/api_key.txt`（Docker 方式下该文件属于容器用户，用 `sudo cat`）。 |

只有 `api_keys` 为空（环境变量 `QUICK2API_API_KEYS` 与 `config.yaml` 都没设置）时才会自动生成；`/v1/*` 永远不会在没有 Key 的情况下对外开放。自己指定 Key 时不要保留示例里的占位符：`api_keys` / `admin_api_keys` 里含 `replace`、`change-me` 等字样的值会让启动直接报错；短于 16 个字符的 Key 只给出弱 Key 警告。

### 添加第一个账号

1. 打开 `http://127.0.0.1:18082/admin/`，用户名 `root`，密码见上。
2. 进入 **账号池**，点 **「添加账号」**，选「OAuth 登录」，再点 **「登录新账号」**；在打开的 `quick.aws.com` 页面登录，并在 AWS 授权页点 **「允许」**。账号写入 `data/accounts/`，并立即拉取配额。
3. 浏览器不在网关所在的机器上（例如远程 VPS）时，把浏览器停住的 `localhost` 地址粘贴回控制台，共两步；细节和其他接入方式（命令行登录、JSON 导入）见[账号接入与多账号池管理](#账号接入与多账号池管理)。

> 池里只放网关专用的账号：网关会关掉账号的内置技能、定期清理它的 Agent Files 与记忆，见[固定行为](#固定行为)。

### 发一个请求试试

```bash
export API_KEY="$(cat data/api_key.txt)"   # Docker 方式下该文件属于容器用户（UID 10001），用 sudo cat
curl http://127.0.0.1:18082/v1/chat/completions \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"quick-fast","messages":[{"role":"user","content":"Hello!"}]}'
```

OpenAI Python SDK 等示例见[客户端调用示例](#客户端调用示例)。

### 接入 Claude Code 与 Codex

**Claude Code**（`~/.claude/settings.json` 或环境变量）：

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

Claude Code 的默认模型名（`claude-*-sonnet-*` 等）也会按家族映射到 `balanced` / `smart` / `fast`，不配置模型别名也能用。

**Codex**（`~/.codex/config.toml`）：

```toml
model_provider = "quick2api"
model = "quick-smart"

[model_providers.quick2api]
name = "Quick2API"
base_url = "http://127.0.0.1:18082/v1"
wire_api = "responses"
env_key = "QUICK2API_API_KEY"
```

启动 Codex 前设置环境变量：`export QUICK2API_API_KEY="$(cat data/api_key.txt)"`（配置了 `api_keys` 时用其中的值）。两类客户端的兼容处理见[客户端兼容说明](#客户端兼容说明)。

### 启动后的地址

- OpenAI 兼容 API：`http://127.0.0.1:18082/v1`
- Web 管理控制台：`http://127.0.0.1:18082/admin/`（用户名 `root`）
- 健康检查：`http://127.0.0.1:18082/healthz`（匿名的远程调用者只得到精简输出，见「HTTP 接口速查」）

---

## 编译、发布与更新

预编译版本的下载与启动见[快速开始](#快速开始)。本节说明从源码编译、发布新版本，以及在控制台更新程序。

### 环境要求

- Go `1.27` 及以上（编译需要 Go 工具链；GOTOOLCHAIN=auto 会在首次编译时自动下载所需版本；编译产物为纯静态单文件，运行时无需任何依赖）。

### 从源码编译

```bash
git clone https://github.com/Jinxuans/AWS-Quick2API.git
cd AWS-Quick2API

# 运行单元测试
go test -count=1 ./...

# 编译当前平台二进制
go build -trimpath -ldflags="-s -w" -o quick2api ./cmd/quick2api
```

**交叉编译 Linux amd64 静态二进制**（适用于在 Windows / macOS 上打包后上传至 Linux 服务器）：

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o quick2api-linux-amd64 ./cmd/quick2api
```

查看当前程序的版本：

```bash
./quick2api -version
# quick2api v1.2.3 (commit 0123456789ab, go1.27.5 linux/amd64)
```

Release 里的程序会带上标签和提交；自己编译的显示 `dev` 和当前提交（工作区有未提交改动时带 `+dirty`）。要给自己编译的程序写上版本，用链接参数注入：

```bash
go build -trimpath -ldflags="-s -w -X quick2api/internal/buildinfo.Version=v1.2.3 -X quick2api/internal/buildinfo.Commit=$(git rev-parse HEAD)" -o quick2api ./cmd/quick2api
```

同样的版本也会出现在启动日志的第一行和 `quick2api doctor` 的 `runtime.version` 里。

### 发布新版本（维护者）

给要发布的提交打一个 `v` 开头的标签并推送，GitHub Actions 会先跑测试，通过后编译六个平台（Linux / macOS / Windows × amd64 / arm64），生成校验和，并把它们挂到同名的 Release 上（说明文字由 GitHub 按提交自动生成）：

```bash
git tag v1.0.0
git push origin v1.0.0
```

- 标签格式是 `v1.2.3`；带后缀的如 `v1.2.3-rc1` 会作为预发布版本，不会成为“最新版本”。
- 每次推送到 `main` 和每个 Pull Request 都会跑 `.github/workflows/ci.yml`：格式、编译、`go vet` 和全部测试。
- 想重新生成某个已有版本的文件，在 Actions 页面手动运行 `release`，填入那个标签。

### 在控制台更新

控制台「设置」页顶部的「版本与更新」卡片显示当前版本和 GitHub 上最新的稳定版（`v1.2.3` 形式的 Release；草稿和预发布版本不会被当作更新），并提供「检查更新」和「一键更新」两个按钮。

- **检查更新**不需要任何开关，同一次查询结果缓存 2 分钟，按钮最多每 10 秒强制重查一次。GitHub 匿名访问每个 IP 每小时只有 60 次，够用。服务器访问 GitHub 要走代理时，用 `proxy_url`。
- 发布仓库是私有的（或改了名、删除了）时 GitHub 匿名查不到，卡片显示「看不到仓库」，没法在线检查和一键更新，只能手动替换程序。
- **一键更新**在程序文件所在目录对运行用户可写时可用（见下文宝塔一节）；官方 Docker 镜像里程序文件不可写，升级用拉取新镜像。
- **只用管理员登录**：两个接口都只接受控制台的登录会话，API Key 一律返回 `403`。

点「一键更新」后依次发生：

1. 从该仓库自己的 Release 下载当前平台的压缩包和 `SHA256SUMS`，核对哈希；
2. 只取压缩包里 `quick2api_<版本>_<系统>_<架构>/quick2api`（Windows 是 `.exe`）这一个路径的文件，写成程序旁边的 `quick2api.new`；
3. 运行 `quick2api.new -version`，必须报出要安装的那个版本才继续（防止注入路径写错的程序混进来）；
4. 把当前程序改名为 `quick2api.prev`，再把新程序改名为 `quick2api`，两步都是改名，出错会自动恢复旧程序；
5. 开着无缝更新（Linux / macOS 默认）时交给新版本接管，不拒绝请求，见「无缝更新」；否则新的 `/v1/*` 请求先返回 `503 server_restarting`（带 `Retry-After`），已经在处理的请求最多等 60 秒，然后保存会话状态、关闭监听并重启。确认框按实际方式提示。

重启不会改变进程号：Linux 和 macOS 用原地替换进程映像的方式启动新程序，所以宝塔、systemd、supervisor、Docker 都看不到进程变化，容器不会重启；Windows 会另起新进程再退出旧进程。空闲的云端会话按数据目录里的会话状态文件接回，只有重启那一刻还没结束的请求会断开。控制台的登录会话保存在数据目录的 `admin_sessions.json`，更新和重启后不用重新登录；页面会等新版本报出版本号后自动刷新。

旧版本保留为 `quick2api.prev`（Windows 是 `quick2api.prev.exe`），新版本有问题时停掉服务，把它改名回 `quick2api` 即可。每次更新只保留上一个版本。

**宝塔「Go 项目 / Go 网站」**：

- 运行用户对程序所在目录必须可写（要在同一目录里新建、改名文件），目录属于 `root` 而服务以 `www` 运行时，一键更新会提示“没法替换程序文件”，这时用 `chown` 把目录交给运行用户，或者继续手动替换。
- 项目的启动命令要指向程序文件本身（如 `/www/wwwroot/quick2api/quick2api`），不要指向每次更新都变化的路径。
- 更新后面板里的进程号不变，不需要在面板里点重启。

**限制**：

- 新程序能通过 `-version` 自检，但自检过了、真正启动时才出错（比如配置不兼容）时，不会自动回滚：Linux 上它会继续崩溃，需要手动把 `quick2api.prev` 改名回来。启动本身失败（文件无法执行）会自动换回旧版本。
- 仓库固定为 `Jinxuans/AWS-Quick2API`。用自己的 fork 或镜像时，只能通过环境变量 `QUICK2API_UPDATE_REPO`（`owner/name`）和 `QUICK2API_UPDATE_API_URL` 设置，不能在控制台里改：谁能发布 Release，谁就能在所有部署上运行代码，所以这个来源不放进可以在网页上编辑的配置。
- Release 里的 `SHA256SUMS` 与程序来自同一个地方，只能防下载损坏，防不了仓库或账号被盗。需要更强保证时不要点一键更新，手动下载并核对。

### 无缝更新

在 Linux 和 macOS 上，更新默认是新旧版本交接（`seamless_update: true`）：新版本先起来并接管监听端口，旧版本只把已经在流式输出的请求跑完，更新期间不拒绝新连接，新连接只在端口队列里等新版本接手的那几毫秒（交接那一瞬间已经连到旧进程的少数连接，请求照常由旧进程处理，响应带 `Connection: close`，客户端的下一个请求走新进程）。设为 `false`（或环境变量 `QUICK2API_SEAMLESS_UPDATE=false`）则回到单进程方式：更新时新请求先收到 `503 server_restarting`，已经在处理的请求最多等 60 秒，再换进程。改动后需重启进程。

- **只支持 Linux 和 macOS**。Windows 上这个设置被忽略，启动日志写一行 `seamless_update is not supported on windows; an update restarts the process`，更新走上面的单进程方式。
- **`ps` 里有两个 `quick2api` 进程**：你启动的进程（保持原来的进程号，宝塔、systemd、supervisor、Docker 看到的就是它）是主进程，只持有监听端口、转发信号、协调更新，不处理请求，也不占数据目录；它启动的工作进程才是原来的网关，持有数据目录的锁并处理请求。更新交接期间还会有第三个：还在跑请求的旧工作进程。
- **触发方式**：控制台一键更新装好新文件后自动交接；手动替换程序文件的话，给**主进程**发 `SIGUSR2`（`kill -USR2 <主进程号>`）。新工作进程在加载配置、检查 TLS 证书之后才请求接管，启动失败时旧版本继续服务，日志里写明原因；已经接管后才失败的，主进程把 `quick2api.prev` 换回来再起。同一时间只能有一次交接，旧工作进程还没跑完时再触发会报错 `a handoff is already running`。
- **信号**：`SIGTERM`、`SIGINT`、`SIGHUP` 发给主进程，由它转给工作进程，行为和没开时一样（`SIGTERM` 先排空请求再退出）；旧工作进程在交接期间收到 `SIGTERM` 会立刻取消它还在跑的请求。主进程在更新成功且程序文件换了之后，会原地换成新版本，进程号不变，主进程和工作进程之后是同一个版本。
- **要完整重启的改动**：`listen_addrs`（监听端口由主进程持有，工作进程找不到新地址会直接退出）、`tls_cert_file`、`tls_key_file`、证书内容、`data_dir`。无缝更新交接的是进程，不是这些设置：改了它们要停掉主进程再启动。
- **不会带过去的东西**：
  - 旧工作进程在交接期间记下的冷却和失败计数（它的请求还在使用账号，但新工作进程已经读了交接那一刻的账号文件，之后旧进程的账号文件不再写入）；
  - 交接期间旧进程对虚拟提示缓存的更新（新进程用交接那一刻写下的 `prompt_cache.bin`，这期间旧进程服务的对话下一轮可能按缓存写入计）；
  - 在旧工作进程上等工具结果的会话：旧进程退出时会删掉它们，客户端带着工具结果再来时，新工作进程按历史重新导入（和没开无缝更新时的重启一样，会写一次缓存）。工具结果请求一般由新工作进程处理；交接那一瞬间正好落在旧进程连接上的，由旧进程同样按历史重新导入。
- **交接期间每个账号的连接数**：旧进程还没关的连接，和它为交接后才到的请求新开的连接，都占着账号 5 条的名额，新工作进程把它们当作已占用；旧进程退出后名额释放。旧进程看不到新工作进程的连接，两边恰好同时用掉某个账号最后一个名额时，Quick 拒绝其中一次连接，网关像遇到其他连接上限一样换一个账号。
- 旧工作进程最多再等 30 分钟：超时后取消仍在跑的请求，客户端收到和重启时一样的 `server_restarting` 错误。

---

## 核心特性

- **三种客户端协议**
  - OpenAI Chat Completions（`/v1/chat/completions`）与 OpenAI Responses（`/v1/responses`，Codex 使用）。
  - Anthropic Messages（`/v1/messages` 与 `count_tokens`，Claude Code 使用）。
  - 三者共用同一套原生工具通道与会话复用；流式事件分别按各自协议输出。
- **完整 OpenAI Chat Completions 兼容**
  - 支持非流式与 SSE 流式输出（`stream: true`、`stream_options.include_usage`、`reasoning_content` 思维链增量输出）。
  - 支持视觉多模态输入（`image_url`，兼容 Base64 Data URL 与远程图片）、`stop` 停止词、`response_format`（JSON Mode / JSON Schema）。
  - 工具结果里的图片同样支持（Anthropic `tool_result` 的 `image` 块、Responses `function_call_output` 的 `input_image`、Chat Completions `tool` 消息的 `image_url`）：网关把图片作为附件上传到云端会话，在工具结果里替换为文件路径，由云端 agent 读取，因此不受单帧 64 KB 上限影响。工具运行期间用户随工具结果一起发来的文字、图片和文件，同样上传后写进最后一个工具结果里的「用户追加消息」块。
  - Quick 的附件上传只接受 PNG 和 JPEG；WebP、GIF（取第一帧）、BMP、TIFF 图片由网关转成 PNG 再上传，SVG 等无法解码的格式会报不支持（工具结果里改为一条说明文字）。超过 2500 万像素的图片不转换。图片类型以文件内容为准：声明成 PNG、实际是 GIF 的同样转换。
  - 最后一条消息的附件一个都发不出去时（类型不支持，例如把音频当图片发；PNG、JPEG 的文件头损坏；图片太大无法转换），网关在选账号之前就返回 400，错误信息写明第几个附件、什么原因。这样的请求不占账号和连接，不计入 Key 的请求数，正在复用的会话也不受影响。只要还有一个附件可能发得出去，就照常发送，发不出去的会告诉模型。
  - **原生工具通道**：工具调用以 Quick 的结构化 `tool_call` 帧回传，不再从模型文本里解析标签；工具名按客户端声明原样回填。每轮预加载工具所在的技能，新建或导入的会话里模型第一次调用工具就能成功，不会先报 `Unknown tool` 再去加载技能（验证记录见 [`docs/preload-skills-experiment.md`](docs/preload-skills-experiment.md)）。Quick 偶尔不把技能装进新建或导入的会话（复用的会话不受影响），这类会话里模型拿不到工具；网关发现后丢弃该会话并换会话重试，失败率、已知缺口和各种补救办法的实测见 [`docs/preload-miss-investigation.md`](docs/preload-miss-investigation.md)。会话偶尔只用几句话回答“看不到客户端工具”（软拒绝，复用的会话也会）：带客户端工具的请求在还能重试时，网关先扣住回复开头（第一句或前 160 个字符），开头不像拒绝就照常输出、之后不再扣留；像拒绝则扣到回复结束（最多 600 个字符）。确认是拒绝、没有工具调用、客户端也还没收到任何内容（含思考过程）时，网关丢弃该会话，换一个账号（只有一个账号时换新会话）导入历史重试一次，重试的回复原样返回；请求日志记一条 `soft_refusal` 诊断，带命中的规则。匹配规则移植自 aws-quick2api。
  - **并行工具调用一次回齐**：模型一步里并行调用多个工具时，Quick 在模型写每个调用时先发 `tool_start` / `tool_arguments`，约 2 秒后再把这些调用逐条下发（实测相邻两条相隔 9–420 毫秒）。网关数出这一步宣布了几个调用，等全部到齐再结束这次响应，客户端可以并发执行（Claude Code 会并发跑只读工具）；以前每次响应只带第一个调用，其余的要等客户端交回上一个结果才一个个发出。宣布了却迟迟没下发的调用，最后一个到达 3 秒后不再等，按原来的方式随下一次请求发出。客户端声明不要并行调用时（OpenAI 的 `parallel_tool_calls: false`、Anthropic 的 `tool_choice.disable_parallel_tool_use: true`），照旧每次响应只带一个调用，其余的随之后的请求逐个发出。
  - **会话复用**：同一段对话历史命中后复用云端会话，只发送新增一轮；换账号或会话失效后自动通过官方历史导入接口续接。
  - **分支接续代替重新导入**：请求的历史在会话里某条用户文字消息处和会话对不上时（客户端的旁路请求（如回顾、输入预测）占用过会话，客户端重试或编辑了消息，或用户中途打断了回复），网关对那条消息发 `edit_message`，即桌面端的“编辑 / 重新生成”。Quick 从那里分出分支，之前的历史和提示词缓存都保留，网关在分支上继续，不再新建会话、导入整段历史。客户端中途断开时，网关停止生成但保留会话，等 Quick 结束那一轮（几秒）后，下一条请求从被打断的消息处分支。关闭会话时删除根会话，分支随之一起删除；分支后的会话不进入休眠。分支失败时自动重试，改为导入历史。只能从用户文字消息处分支：最后一条是工具结果的请求仍走导入。请求日志里 `path` 记为 `branch`。
  - **回顾请求走 Quick 原生回顾**：客户端发出的回顾旁路请求——omp 的 `<recap>` 和 Claude Code 的离开回顾（`The user stepped away and is coming back. Recap in under 40 words…`）只按客户端发出的固定格式识别，改发 Quick 的 `recap_session`，也就是桌面端用户离开后回来看到的那段回顾。它跟随对话语言，几秒内返回，不在会话上留下问答，所以用户的下一条消息直接复用会话。没有会话持有这段历史时，先导入历史再回顾；Quick 没给出回顾时，按普通一轮在同一会话上回答。请求日志里 `path` 记为 `recap`。
  - **输入预测旁路请求就地应答**：部分客户端（如 omp）每次回复后会带着整段对话再发一轮“预测用户下一句”的旁路请求（composer prediction）。这轮若发给 Quick，会在对话的云端会话上多出一问一答，用户真正的下一轮就对不上会话、只能重新导入整段历史（长对话要一到几分钟，还要重新写入提示词缓存、消耗配额）；omp 约 15 秒后放弃这轮时还会关掉会话。网关识别这种请求，直接回 `NO_PREDICTION`（该提示词允许的“没有把握”回答），不发给 Quick，所以 omp 不再显示输入预测。这条应答带一个很小的非零用量（输入 1、输出 3）：前置网关（new-api 等）收到零用量或没有用量时，会用自己的分词器把整段对话算一遍计费。这类请求不计入控制台的模型与总计统计。请求日志里记为 `side_channel`。
  - **连接名额管理与会话休眠**：按账号统计全部 Quick 连接（拨号中、处理中、空闲），不超过 Quick 每账号 5 条的上限；名额紧张、空闲超时或 Quick 主动断开时，空闲会话关闭连接但保留云端会话（休眠），下一轮用同一设备 ID 接回，只发送新增一轮。全部账号满时请求排队等待，不直接报错；排队的请求按到达顺序拿空出来的连接，后到的请求不会插队。拨号先占连接名额再调 REST 接口，账号满时不浪费 user-info 请求；user-info 的结果按账号和令牌缓存，令牌刷新或鉴权失败后重新获取。
  - 宽松参数：`temperature` / `top_p` / `top_k` 会被忽略而不是报错，`tool_choice` 与 `response_format` 转为提示指令，`stop` 在本地截断。Quick 不理会 `max_tokens` / `max_completion_tokens` / `max_output_tokens`，网关按估算在上限处截断，见「固定行为」。
  - 自动统计输入、缓存命中（`prompt_tokens_details.cached_tokens`）与输出 Token。
  - **响应里的 `model` 是实际服务的模型**：三种协议都按各自规范，用 Quick 每轮 `turn_usage` 报告的 `served_model_id` 填写响应的 `model`，而不是原样回显请求里的 `quick-smart`。Quick 报的是 Bedrock 模型 ID（如 `us.anthropic.claude-opus-5-5`），返回前去掉跨区域推理前缀（`us.` / `eu.` / `apac.` / `global.` 等）、`anthropic.` 与版本后缀 `-v1:0`，写成 Anthropic 官方 API 的名字（`claude-opus-5-5`），客户端据此识别上下文窗口与价格；非 Anthropic 模型原样返回。非流式响应用本轮的报告；流式响应要在本轮用量到达前就写出 `model`，所以用同一账号、同一档位上一轮报告的模型（Quick 可能在不同账号上用不同模型服务同一档位，例如某账号的 smart 改由 Sonnet 服务，因此不跨账号共用），某账号某档位第一次流式请求仍回显请求的模型名；Responses 流最后的 `response.completed` / `response.incomplete` / `response.failed` 改用本轮报告的模型。请求日志 `turn_end.served_model` 与控制台请求列表、请求详情按 Quick 的原始 ID 记录实际模型；`/v1/models` 与按模型统计仍按请求的模型名。
- **高可靠多账号池与调度**
  - **按剩余配额分配新对话**：后台每 10 分钟查询一次各账号的 `profile/usage`，账号每完成 20 轮也会立即重查；查询量按这个间隔均匀摊开，每分钟最多 30 个账号。月度已耗尽的账号在重置时间前最多每 6 小时重查一次，重置时间一过立即重查；会话窗口重置后也立即重查，不等下一个周期。新对话在可用账号中按权重随机选取，权重 = 会话配额剩余比例 × 月度配额剩余比例 × 空闲连接占比，最近连接失败的账号权重按 10 分钟半衰期下调；尚未查到配额的账号按中等权重参与。是加权随机而不是总选最高分，所以同时到达的新对话会分散到几个好账号上，各账号用量逐渐拉平。已有对话仍优先回到原账号以复用云端会话；冷却中或已禁用的账号不参与。
  - 自动后台提前刷新 AWS `sso-oidc` `access_token` 并原子持久化（`0600` 权限）。
  - **每个账号一个文件**：账号存放在数据目录的 `accounts/` 下，每个账号一个 JSON 文件，文件名为 `邮箱__账号ID.json`（没有邮箱时为 `账号ID.json`，邮箱转小写，文件名不允许的字符替换为 `_` 并附加哈希）。任何修改（刷新 Token、切换代理、启用 / 禁用、记录内置技能状态、学到邮箱后改名）只原子重写该账号自己的文件（`0600`），服务端与 `quick2api login` / `import-desktop` / Web 导入同时写入不同账号时互不影响；单个文件损坏或格式不对时跳过并记录日志，不影响其他账号，热重载时保留该文件原来的账号。
  - **差异化冷却策略**：区分瞬时限流 `rate_limited`（1m–15m 指数退避）与配额受限 `usage_blocked`（自动查询 `profile/usage` 接口，精准识别会话配额、月度配额耗尽或试用订阅过期并设置对应冷却时长）。冷却、额度读数和失败计数保存在账号文件的 `runtime` 里，重启后接着用（见「账号文件」）。
  - **429 + `Retry-After`**：没有账号可用（全部冷却、配额耗尽或限流），或请求因上游限流 / 配额受限而失败时返回 `429`，`Retry-After` 为最早一个账号冷却结束的秒数（向上取整，最少 1、最多 3600）；流式响应头已发出（已有输出或心跳）时改为在错误事件消息末尾附加 `(retry after Ns)`。连接数超限排队超时的 `429` 不带该头。
  - **单账号独立出口代理**：支持全局代理及单账号级 `proxy_url` 覆盖（`http` / `https` / `socks5` / `socks5h` / `direct` 强制直连），各账号的 OIDC 刷新、WebSocket 聊天、配额查询与出口探测均严格走各自代理通道。
  - **一个数据目录只能有一个进程**：启动时锁住 `data_dir/.quick2api.lock`（Linux 用 `flock`，Windows 独占打开），第二个进程等 15 秒后报错退出。两个进程跑同一批账号时，连接会撞上 Quick 每账号 5 条的上限，被上游断开（`stream ended before completion`），还会同时刷新同一批令牌。控制台一键更新重启时先释放锁再启动新进程。灰度或多实例要用各自的 `data_dir`，账号只移动不复制。
  - **零停机热重载**：支持 `kill -HUP <pid>` 或 `POST /admin/reload`，重新读取账号目录，平滑应用新增/禁用/删除及代理变更，同时保留运行中更鲜活的 Token 与配额状态。
  - **一键关闭内置技能**：账号卡片的「内置技能」一栏可检查该账号在 Quick 中开启了几个内置技能，并「全部关闭」或「还原」。网关的会话用不到这些技能，而每个开启的技能都会把目录条目加进每一轮的提示词：实测全部关闭后每轮输入少约 1.26 万 token（约 7 万 → 5.7 万），新会话需要写入的缓存少约 35%，客户端工具、图片、历史导入均不受影响。Quick 对每个技能有两处开关（技能本身与 `skill:<id>` 集成项，两者偶尔不同步），网关两处都关，并跳过网关自身注册的 `quick2api` 技能。关掉的项记录在账号文件的 `cloud_skills_restore`，「还原」只重新打开这些项，原本就关着的不动。开关保存在 Quick 账号里，同一账号在 Quick 网页 / 桌面端也会看到技能被关闭，只建议用于网关专用账号；网页「连接器」页的开关是另一套权限策略，网关不改动。
    网关自动关闭，不用逐个点击：网关在后台依次处理每个账号，启动时、新增账号（Web OAuth 登录、JSON 导入、热重载或 SIGHUP 带来的账号，以及重新启用的账号）时各一次，之后每天复查一次，Quick 新增的默认开启技能也会被关掉；已经全关的账号只读取状态、不做任何切换。在控制台点过「还原」的账号记为手动（账号文件的 `cloud_skills_manual`，卡片上显示「手动」），自动关闭不再处理它，再点一次「全部关闭」即恢复自动处理。失败只记日志，等下次复查重试。
- **多种账号接入方式**
  - **Web 控制台一键登录**：与官方桌面端相同的流程，点「登录新账号」后在打开的 `quick.aws.com` 页面登录、在 AWS 授权页点「允许」即可入库，`tenant_url`、Identity Center 与区域从登录回调中自动读取；浏览器不在网关机器上（如无浏览器 VPS）时，把浏览器停住的本机地址粘贴回控制台即可。
  - **Web 控制台 JSON 导入**：可多选文件（如其他工具导出的单账号文件，或旧版 `accounts.json`），也可粘贴单账号对象或账号数组，一次导入。
  - **命令行工具**：内置 `quick2api login`（同一流程，本机浏览器自动完成，远程时在终端粘贴地址）与 Windows 专用的 `quick2api import-desktop`（直接读取已登录的 Amazon Quick 桌面端 Windows 凭据管理器并自动重组分片凭证）。
- **内置极简 Web 管理控制台（`/admin/`）**
  - 单文件静态内嵌，零外部 CDN 资源，支持浅色/深色主题切换。
  - 提供 **概览（24 小时流量/Token 趋势图 + KPI + 最近请求）**、**账号池（月度/会话配额进度条、实时冷却倒计时、出口代理修改与 IP 探测、OAuth 登录、启停与删除）**、**模型与账号用量统计**、**实时运行日志（自动脱敏 Token 与代理密码）**。
  - 独立管理员登录保护（固定用户名 `root` + 密码），支持 `HttpOnly; SameSite=Strict` 会话 Cookie、CSRF 校验与防暴力破解限流。

---

## 支持的模型与推理控制

通过 `GET /v1/models` 暴露 Quick 的 3 个档位。ID 用档位名而不是 Claude 型号，Quick 更换底层模型后名字仍然准确：

| 模型 ID | 上游 `agent_mode` | `thinking_effort` 上限（默认 `off`） | 上下文窗口 | 最大输出 |
| :--- | :--- | :--- | :---: | :---: |
| `quick-fast` | `fast` | `high` | 900,000 | 64,000 |
| `quick-balanced` | `balanced` | `high` | 900,000 | 64,000 |
| `quick-smart` | `smart` | `max` | 900,000 | 64,000 |

三个档位都支持图像、工具调用和思考。`/v1/models` 的每一项用 `max_reasoning_effort` 标出这个上限，超过的 `reasoning_effort` 按上限运行。

上下文窗口报得比 Quick 的实际上限低。实测 `quick-fast` 的上限约 100 万 token，含 Quick 自己约 5.8 万的提示词；导入超过上限的对话时，Quick 不报错，而是把整段对话换成一份摘要照常回答，细节会丢失。按这个窗口压缩的客户端会赶在 Quick 摘要之前压缩；在客户端里自己配置窗口的（如 pi 的 `models.json`），也不要超过 900,000。

单条新消息同样以这个窗口为上限，按实际分词计（中文约一字一个 token，不是字节数的四分之一），超过时返回 400 上下文超长（Anthropic 格式为 `prompt is too long: N tokens > 900000 maximum`，Claude Code 据此自动压缩）。一帧装不下的消息，在新会话里除最后一段外都作为历史导入，只发最后一段，只调用一次模型；已有会话里分段发送，段数超过 16 时把对话导入新会话再发。请求日志的 `history_parts` 记录导入了几段。

### 思考强度

优先级：**模型名里写死的 > 请求参数 > `off`**。超过档位上限的值降为上限，例如 `quick-balanced` 收到 `max` 按 `high` 发送。

1. **模型名写死**：括号后缀 `quick-smart(max)`，或连字符后缀 `-off` / `-none` / `-low` / `-minimal` / `-medium` / `-high` / `-thinking`（= `high`）/ `-max` / `-xhigh`（= `max`）。写死后客户端发来的思考强度一律忽略。
2. **请求参数**（模型名没写死时生效）：
   - OpenAI 风格：`reasoning_effort`（`none`/`off`、`minimal`/`low`、`medium`、`high`、`max`/`xhigh`）或 `reasoning: { "effort": "high" }`。
   - Anthropic / 兼容风格：`thinking: { "type": "enabled", "budget_tokens": 16384 }`（按预算映射：≤4096 `low`，≤16384 `medium`，≤32768 `high`，更大 `max`）。

### 其他可用的模型名

- 旧 ID 仍可请求（不再出现在 `/v1/models`）：`quick-haiku-5.5` → `quick-fast`，`quick-sonnet-5.5` → `quick-balanced`，`quick-opus-5.5` → `quick-smart`；`quick-sonnet-5.5-thinking`、`quick-opus-5.5-thinking` 写死 `high`，`quick-opus-5.5-max` 写死 `max`。
- `fast` / `balanced` / `smart`，以及 `quick/`、`amazon-quick/`、`[quick]-`、`[aws]-` 前缀。
- 含 `haiku` / `sonnet` / `opus` 的名字（如 Anthropic 客户端发的 `claude-opus-4-5`）分别映射到 fast / balanced / smart。
- 其他名字返回 400 `model_not_found`。

---

## 配置说明

### `config.yaml` 配置项

配置文件为 YAML，可用 `#` 写注释；带逐项说明的完整示例见 [`config.example.yaml`](config.example.yaml)。未写的字段取默认值，未知字段（如拼错的键名）会让启动直接报错。账号文件由程序读写，仍为 JSON。

不带 `-config` 启动时读取工作目录下的 `config.yaml`；该文件不存在则只用默认值与环境变量（启动日志会提示）。显式指定的 `-config` 路径不存在会直接报错。

配置文件里只有随部署变化的设置：地址、密钥、并发上限、日志和告警。网关的其余行为是固定的，按「池里全是网关专用的账号、提供给别人调用」设计，见下文「固定行为」；旧版本的其余配置项已停用，见「从旧版本升级」。

**数据目录**：网关写的所有文件都在 `data_dir` 里，备份或迁移只需复制这一个目录：账号在 `accounts/`，自动生成的推理 Key 在 `api_key.txt`，Key 的限制与用量在 `api_key_policies.json`，请求日志在 `logs/`，会话状态和用量统计按第一个监听地址命名（如 `session_state_127.0.0.1_18082.json`、`usage_state_127.0.0.1_18082.json`），本地计数的虚拟提示缓存在 `prompt_cache.bin`。`data_dir` 写相对路径时按 `config.yaml` 所在目录解析（没有配置文件时按工作目录），与从哪个目录启动无关。同一个数据目录同时只能有一个进程使用。启动日志会打印实际的数据目录。

| 字段 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `listen_addrs` | `string[]` | `["127.0.0.1:18082"]` | 监听地址列表，可同时监听多个网卡/端口（如本机回环 + Docker 网桥）。 |
| `tls_cert_file` | `string` | `""` | 内置 HTTPS 的证书链路径，与 `tls_key_file` 成对设置；两者都设置时所有监听地址改用 HTTPS（最低 TLS 1.2），只设置一个会拒绝启动。写相对路径时按配置文件所在目录解析。前面已有 Nginx 等反向代理时留空。 |
| `tls_key_file` | `string` | `""` | 内置 HTTPS 的私钥路径，见 `tls_cert_file`。换证书后重启进程生效。 |
| `trusted_proxies` | `string[]` | `["127.0.0.1/32","::1/128"]` | 可信反向代理的 IP/CIDR。只有直连对端在列表里时，才相信它传来的 `client_ip_header`、`X-Forwarded-Proto` 和 `X-Forwarded-Host`；控制台的 Secure Cookie、登录限流与 `/v1` 鉴权失败限流按客户端 IP 计数、以及 Host 被反代改写时的 CSRF 校验都依赖它。Docker 中 Nginx 在宿主机上时，加的是这个容器所在网络的**网关地址**（`compose.yaml` 固定为 `192.168.250.1/32`），不是整个网桥子网：任何能从可信网段连进来的客户端都能自己写一跳。保存即生效。规则与各家反代的配置见下文「反向代理与客户端 IP」。 |
| `client_ip_header` | `string` | `"X-Forwarded-For"` | 采信哪个转发头作为客户端地址（只在对端属于 `trusted_proxies` 时生效）：从右往左读，跳过 `trusted_proxies` 里的跳，第一个不受信的跳就是客户端；空跳或无法解析的跳按直连对端计算，其它转发头（包括 `X-Real-IP`）一律不采信。只设 `X-Real-IP` 的反代填 `X-Real-IP`，Cloudflare 直连源站时填 `CF-Connecting-IP`。`allowed_ips`、登录限流、`/v1` 鉴权失败限流和请求日志都按这个地址匹配。保存即生效。见下文「反向代理与客户端 IP」。 |
| `data_dir` | `string` | `"data"` | 数据目录，见上文「数据目录」。不存在时启动自动创建。 |
| `api_keys` | `string[]` | `[]` | 访问 `/v1/*` 的推理 Key 列表（`Authorization: Bearer` 或 `x-api-key`），**不能**调用 `/admin/*`。留空时使用数据目录里 `api_key.txt` 的 Key：文件不存在则首次启动生成随机 Key 写入（`0600`），并只打印到 stderr；文件存在但为空或含多个 Key 会拒绝启动，不会被覆盖重建。每个 Key 的限制（可用模型，支持 `*` 通配；过期时间；每 UTC 日请求数；总 Token 数；来源 IP；计费方式）在控制台「设置 → 推理 API Key」里编辑，只存 Key 的哈希，文件损坏会拒绝启动；没设限制的 Key 不受限。超限返回 429（过期返回 401，模型不允许返回 403）。看起来像占位符的值（含 `replace`、`change-me` / `changeme`、`your-key` / `your_key` / `your-api-key`、`<…>`，或全是 `x` / `*`）会让启动直接报错，控制台保存配置时同样拒绝；短于 16 个字符的 Key 不会被拒绝，只在启动日志里给出弱 Key 警告。同一 IP 在 `/v1/*` 上的鉴权失败有限流，见「注意事项与许可证」。 |
| `admin_api_keys` | `string[]` | `[]` | 脚本调用 `/admin/*` 的管理 Key（`Authorization: Bearer` 或 `x-api-key`），与 `api_keys` 互相独立，不能访问 `/v1/*`；Prometheus 抓取 `/metrics` 也用它。留空则 `/admin/*` 只接受控制台登录会话。占位符规则同 `api_keys`。 |
| `admin_password` | `string` | `""` | Web 控制台 `root` 管理员密码；更推荐通过环境变量 `QUICK2API_ADMIN_PASSWORD` 注入。 |
| `proxy_url` | `string` | `""` | 全局默认出口代理，支持 `http://`、`https://`、`socks5://`、`socks5h://`（必须显式指定端口）；留空直连。 |
| `user_locale` | `string` | `"en-US"` | 上报给上游的用户语言（BCP 47 标签，如 `zh-CN`）。没有用户亲自输入的消息可参照时（例如最近一条只有工具结果或系统通知），模型按它选择回复语言。 |
| `user_timezone` | `string` | `"UTC"` | 上报给上游的用户时区（IANA 名称，如 `Asia/Shanghai`）。模型据此判断用户当地的日期和时间，例如“今天”“明天”；拼错的时区名会让启动报错。网关自己写出的时间也用它，不看服务器的系统时区：请求日志的日期目录和文件名、导出文件名、账号告警里的时间。API Key 的“每日”用量仍按 UTC 日切换。 |
| `max_concurrent_turns` | `int` | `200` | 同时在 Quick 上运行的对话数上限；满了的请求排队等待，最多 60 秒后返回 429。每个账号最多 5 条连接，实际并发还受可用账号数限制；这个上限防止账号很多时单机开出过多连接。保存即生效。 |
| `orphan_grace_sec` | `int` | `90` | 等工具结果的会话，在同一个调用方的另一条请求重发或替换了提出这些调用的那条消息（前面的历史相同）之后，还保留多少秒。并行的子任务共用同一段历史，彼此的请求看起来就是这样；立刻退役会让它们各自把整段历史重新导入新会话，写一次几十万 token 的缓存。超过这个时间还没收到结果的会话，在下一条这样的请求到来时退役；请求已带着这些调用自己的回复和结果（结果发到了别处，例如换了账号）时不等，立刻退役；等工具结果超过 240 秒的会话，在账号缺连接时仍会提前退役。`0` 表示一律立刻退役。保存即生效。 |
| `affinity_wait_sec` | `int` | `5` | 会话已休眠在某个账号上（连接为腾出名额而关闭，云端会话还在）、而该账号的连接全被占满时，请求最多等多少秒让出一条连接，等不到才换到别的账号；换号要把整段历史重新导入，写一次几十万 token 的缓存（实测 534k token 约 3 美元、导入 60–80 秒，续接一条在线会话只要 7–25 秒）。只有历史估算不少于 `affinity_wait_min_tokens` 时才等，更短的历史导入比等待便宜，仍然立刻换号。等待时不占连接，客户端中途断开立即返回；日志里 `waited … for a connection` 一行说明等了多久、等到没有。`0` 表示从不等待。保存即生效。 |
| `affinity_wait_min_tokens` | `int` | `50000` | 估算的历史长度（token，按字节除以 4 估算，图片每张按 1600）不少于这个数，才值得为休眠会话等连接，见 `affinity_wait_sec`。50000 token 的导入按上面的实测折算约 3 角钱、6–8 秒；再短的历史，导入比等待划算。保存即生效。 |
| `billing_mode` | `string` | `"upstream"` | 计费方式，决定返回给客户端的 usage、Key 的用量和总 Token 限额怎么算：`upstream` 用 Quick 上游报的用量；`local` 用网关自己数的客户端请求，见下文「接入 new-api 等聚合网关」里的「计费方式」。单个 Key 可在「Key 限制」里另设，覆盖这里的值。统计页的上游用量和成本两种方式下都不变。保存即生效。 |
| `log_retention_days` | `int` | `14` | 会话日志（请求元数据，不含正文）最后一次写入后保留的天数；设为 `< 0` 永久保留。保存即生效。 |
| `request_log_content` | `string` | `"off"` | 是否额外记录对话正文：`off` 不记；`errors` 只记失败请求；`all` 记全部请求。正文保留 3 天，`log_retention_days` 更短时随它；见下文「对话正文记录」。 |
| `alert_webhook_url` | `string` | `""` | 运维告警 Webhook 地址，留空关闭。事件：`pool_low`（可用账号少于 3 个）、`pool_exhausted`（请求因全部账号冷却被 429）、`account_auth_lost`（账号的登录被撤销或停用）、`error_rate`（5 分钟内成功率低于 50% 且至少 20 个请求）、`pool_runway_low`（按最近 6 小时的月度用量估算，剩余额度撑不过 24 小时；消息含剩余小时数与下次恢复时间/额度，最多每 6 小时一次）、`trial_ending`（有账号的免费试用 7 天内到期，最多每天一次）、`recovered`（`pool_low`、`error_rate` 恢复）；同一事件 15 分钟内不重复。飞书（`open.feishu.cn`、`open.larksuite.com`）、钉钉（`oapi.dingtalk.com`）、企业微信（`qyapi.weixin.qq.com`）、Slack（`hooks.slack.com`）的机器人地址按各自的消息格式发送，其他地址收到 `{"event","severity","message","time","details"}`。消息只发给所有者，可能包含账号邮箱；请求路径只做非阻塞入队，不会被拖慢或失败。修改后需重启生效。 |
| `seamless_update` | `bool` | `true` | 无缝更新（仅 Linux / macOS，Windows 忽略并在日志里提示）：进程分成主进程和工作进程，更新时新版本先接管监听端口，旧版本把已有的请求跑完再退出，只有交接那一刻刚连上旧进程的少数连接收到可重试的 `503`；`false` 回到单进程方式。见上文「无缝更新」。改动后需重启进程。 |
| `debug` | `bool` | `false` | 是否输出更详细的调试日志。 |

### 固定行为

下面这些不能配置，都按「池里全是网关专用的账号」选定：

**请求**

- 一次请求最长 10 分钟，思考强度 `max`（含 `xhigh`）最长 30 分钟，超时返回 504 `request_timeout`。max 的推理可能跑过 10 分钟：实测 `request_timeout` 大多出在 `max` 强度上。非流式请求在回复结束前没有任何输出，反代的 `proxy_read_timeout` 和 new-api 的渠道超时要不小于 1800 秒。
- 回复 120 秒没有任何进展即超时：Quick 的保活帧和其他会话的状态帧不算进展，Quick 自带工具运行期间不计时。超时后网关让 Quick 停止这一轮并丢弃会话；客户端还没收到内容、有别的账号、请求剩余时间不少于 60 秒时，换一个账号重试一次，否则返回 504 `stream_idle_timeout`。
- 流式等待期间每 15 秒发一次 SSE 心跳注释。
- 请求体上限 64 MB（含 Base64 图片），反向代理的上限要同步调大。
- 所有账号的连接都在用时，请求按到达顺序排队等待空闲连接（流式请求期间发心跳），最多 60 秒后返回 429。
- Quick 不理会请求里的输出上限，网关替它执行：Chat Completions 的 `max_tokens` / `max_completion_tokens`、Messages 的 `max_tokens`、Responses 的 `max_output_tokens`。网关估算回复正文的 token 数（每个中日韩字符算 1 个，其余约 4 字节 1 个；思考过程和工具调用不算），到了上限就截断正文、像停止序列一样让 Quick 停止生成并保留会话，按各协议报告到达上限（`finish_reason: "length"`、`stop_reason: "max_tokens"`、`status: "incomplete"`）。工具调用总是完整送出；没设上限的请求不受影响。
- 重复的简短请求（问候、一行算术探测）直接用内存里的回复应答，不占用 Quick 会话：只缓存单条纯文本消息、无工具、无图片、无逐轮指令的请求，且回复须正常结束；含时间、天气、随机、价格等随时变化内容的请求不缓存。回复保留 1 小时，距上次确认超过 10 分钟后，下一个相同请求重新发给 Quick 确认，失败则丢弃缓存；没有可用账号时不命中，照常返回真实错误。纯内存，重启后清空。
- `/v1/*` 接受任何浏览器来源（`Access-Control-Allow-Origin: *`），鉴权靠 API Key。
- 收到 SIGTERM / SIGINT 后，最多等 60 秒让处理中的 `/v1` 请求结束，期间新请求返回 `503 server_restarting`（带 `Retry-After`），之后取消剩余请求。等待前后都写一次全部状态文件，第二次信号立即退出。systemd 的 `TimeoutStopSec` 与 Compose 的 `stop_grace_period` 要大于 60 秒，推荐 90 秒。

**身份**

- 每轮提示词附加身份说明：被问到“你是谁 / 哪个模型 / 哪家公司”时回答自己是 Anthropic 的 Claude，不提及承载对话的平台、其厂商、内置技能，以及账号持有人的姓名、邮箱和账号 ID；客户端 system 里自己设定的角色优先。只影响发给 Quick 的提示词，仍可能偶尔漏出（`quick-fast` 档遵从度较低）。
- 回复里出现的服务账号身份换成中性占位：邮箱换成 `user@example.com`，邮箱用户名（8 个字符以上）单独出现时换成 `user`，显示名（两个词以上或 6 个字符以上）换成 `the user`，AWS 账号 ID 换成 `000000000000`，QuickSight 用户 ARN 换成占位 ARN。不区分大小写，只匹配完整的词；作用于正文、思考过程和工具调用参数，三种协议的流式与非流式响应都生效。
- 上报给 Quick 的客户端是 Windows 桌面端（`QUICK_WORK_DESKTOP_WINDOWS`），版本是程序内置的最近核对过的版本，随新版本更新。

**会话与连接**

- 每个账号最多 5 条 Quick 连接（Quick 的上限，含拨号中、处理中与空闲）；收到连接超限时按实际持有数临时下调 2 分钟。
- 空闲会话保持连接 10 分钟（每 25 秒心跳），每个账号最多保留 4 个；到期后可续接的会话转为休眠，30 分钟内用新连接接回、只发送新增一轮。接回前校验云端会话，不存在或消息数不足则改为导入历史。
- 会话关闭（空闲到期、出错、换账号）后删除上游的临时会话。
- 等工具结果超过 240 秒的会话，在账号缺连接时最先退役（先请 Quick 停止生成，再删除云端会话），之后才到的工具结果导入历史续接；实测 99.6% 的工具结果在 240 秒内到达。能确定对话已经走了时（同一个推理 Key 重发了那个请求、改写了那条消息或在别处接着聊了下去）会话随即退役。
- 提前拨好备用连接给下一次新对话，省掉拨号（实测新对话首字约快 2.2 秒）。备用连接的账号按新对话的选号规则抽定，数量按最近一分钟新对话的到达速率决定，每个账号最多一条，闲置 5 分钟关闭；它只占用账号的空闲名额，连接满时让位于真实请求。
- Token 在过期前 10 分钟刷新。

**账号**

- 每 10 分钟刷新一次各账号的配额（账号每完成 20 轮也会提前重查），新对话按「会话剩余 × 月度剩余」加权选号；配额用满才冷却。
- 首轮没装上客户端工具（`skill_preload_missing`）的账号少分到新对话，按 1 小时半衰期恢复，最少保留 5%。
- 每 30 分钟清理一次各账号里无用的设备记录（离线超过 1 小时、带有本网关连接器能力或旧版以 `Quick2API ` 开头、或名字等于自己的 ID 且没有任何能力的记录），同时清理 4 个账号；Quick 官方客户端、在线的、其他名字的、本网关仍持有的会话的设备都不动。
- 自动关闭各账号的 Quick 内置技能（每轮少约 1.2 万 token）：启动时、新增或重新启用账号时、之后每天一次；在控制台手动「还原」过的账号除外。
- 每 30 分钟删除各账号的 Agent Files，出现 Quick 从对话里提取的记忆时重置该账号的记忆；模型用过 Quick 自带工具的那一轮结束几秒后，还会单独检查一次该账号。Agent Files 是模型的文件工具写在账号里、跨对话保留的文件，一个调用方存进去的内容，同账号的其他调用方能列出、读出（实测），所以必须清。Quick 的接口只能删文件，清空的文件夹会留下。

> **池里只能放网关专用的账号。** 上面最后两项会关掉账号的内置技能、删掉它的 Agent Files、重置它的记忆，在 Quick 网页 / 桌面端也看得到。不要把自己日常使用的账号放进池里。

### 从旧版本升级

旧版本的 `config.yaml` 照样能用。已停用的配置项不再生效：启动日志会列出它们（`retired setting(s) have no effect any more`），控制台「设置」页也会列出并说明现在的行为，点「从 config.yaml 删除」就连同写在它们上面的注释一起删掉，其余内容原样保留。已停用的环境变量（`QUICK2API_ACCOUNTS_DIR`、`QUICK2API_PUBLIC_BASE_URL`、`QUICK2API_CLOUD_SKILLS_AUTO_DISABLE`、`QUICK2API_CLAUDE_IDENTITY`、`QUICK2API_REDACT_ACCOUNT_IDENTITY`、`QUICK2API_SELF_UPDATE`、`QUICK2API_REQUEST_LOG`）同样只提示。

以下几种情况会拒绝启动，避免悄悄改变行为：

- `isolation_sweep_sec` 小于 0，或 `cloud_skills_auto_disable: false`（含对应的环境变量）：旧版本这样设是为了保护池里自己日常使用的账号，而现在这两项清理总是执行。先把这些账号移出池子，再删掉这一行。
- `accounts_dir`、`api_key_file`、`api_key_policy_file`、`request_log_dir`、`session_state_file`、`usage_state_file`（或 `QUICK2API_ACCOUNTS_DIR`）指向的不是数据目录里的默认位置：错误信息会给出新位置，把文件搬过去再删掉这一行。写的就是默认位置时只提示。

其余变化：

- 实验（`device_pool`、`staging_mode`、`quick_system_prompt`、`prompt_affinity_sec`、`experiment_percent`）、`quota_weighting: stagger`、`quota_stop_percent` 和 `outpost_cleanup_dry_run` 已移除；请求日志不再记录 `cohort` 与 `staging_mode`。
- 回复缓存与 `max_tokens` 截断总是开启，以前默认关闭。
- 空闲会话保持连接 10 分钟，以前默认 5 分钟（`session_ttl_sec: 300`）。
- `/v1/models` 报的上下文窗口从 1,000,000 改为 900,000，见「支持的模型与推理控制」。
- 单条消息不再限制在约 25 万 token（16 段 × 63 KB，按字节数除以 4 估算）：新会话里超长消息的前面部分作为历史导入，上限改为上下文窗口，见「支持的模型与推理控制」。
- 回复被停止词或输出上限截断、而 Quick 一次用量都没报时，输入也按 `count_tokens` 的估算计费，以前只计估算的输出。
- 请求日志 `turn_end` 里 v1.7.0 的 `billed`（只有按本地计数计费的 Key 才有）换成了 `local`（每个请求都有）和 `billed_local`，控制台不再显示旧记录里的 `billed`。
- 本地计数把 `/v1/messages` 里客户端发回的思考块算进提示，缓存写和缓存读比 v1.8.0 多。历史里有思考块的对话，升级后下一轮多半只读到系统提示，其余按缓存写入计一次，之后照常。
- `/metrics` 只接受管理 Key 或控制台登录，原来的 `metrics_token` 不再有效。
- `max_concurrent_turns` 的默认值从 8 改为 200。
- 告警的消息格式按 Webhook 地址识别，`alert_webhook_format` 不再有效。
- 控制台的一键更新不再需要 `self_update`，程序文件所在目录对运行用户可写时即可使用；不想允许在线更新时，让运行用户对程序目录只读。官方 Docker 镜像里程序文件不可写，仍用拉取新镜像升级。

### 反向代理与客户端 IP

网关看到的客户端地址只来自一处：直连对端不在 `trusted_proxies` 里时就是对端本身，它传来的任何转发头都不看；直连对端在列表里时，只读 `client_ip_header`（默认 `X-Forwarded-For`）这一个头，从右往左走，跳过 `trusted_proxies` 里的跳，第一个不受信的跳就是客户端。空跳或解析不了的跳（既不是 `ip`，也不是 `ip:port` / `[v6]:port`）会让这次判断直接退回直连对端，不会越过它去信更左边、客户端自己写的内容。整条链都在 `trusted_proxies` 里时取最左边的跳。`X-Real-IP`、`CF-Connecting-IP` 等其它头不会参与，除非把 `client_ip_header` 设成它。`allowed_ips`、控制台登录限流、`/v1` 鉴权失败限流、CSRF 拒绝日志和请求日志都按这个地址。

各家反代：

* **Nginx**：`proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;`（下文「Nginx + Let's Encrypt」的样例里有）。如果只设了 `proxy_set_header X-Real-IP $remote_addr;` 而没有转发 `X-Forwarded-For`，把 `client_ip_header` 设为 `X-Real-IP`。
* **Caddy、Traefik**：默认就会追加 `X-Forwarded-For`，保持默认即可。
* **Cloudflare 在反代前面**：把 Cloudflare 的网段加进 `trusted_proxies`（这样 `X-Forwarded-For` 里 Cloudflare 追加的那一跳被跳过），或者只在源站只接受 Cloudflare 回源时把 `client_ip_header` 设为 `CF-Connecting-IP`。

> **警告**：反代既不改写也不追加 `client_ip_header` 指定的头时，客户端可以自己带上它，等于自己选地址；`allowed_ips` 也就失去意义。上面每家的配置都保证了这个头由反代产生。

`trusted_proxies` 里只列反代自己的地址：任何能从列表内的地址连进来的客户端都会被当成一跳反代，于是它自己写的左边那一跳就成了「客户端地址」，`allowed_ips` 也就拦不住它。所以优先写网关的单个地址（如 Docker 里的 `192.168.250.1/32`），不要写整个网段。

### 请求日志

每段对话一个 JSONL 文件，类似 Codex / pi 的会话记录。网关看不到客户端的会话边界，因此按历史推断：一轮结束时把「本轮之后的历史」哈希写入索引，下一个请求的历史前缀命中它就写进同一个文件。客户端回退或编辑历史会在同一文件里分叉（`turn_start.parent` 对应上一轮的 `turn_end.key`）；压缩历史（如 `/compact`）后则另起新文件。索引持久化，重启后仍能续接。

```
data/logs/
├── sessions/
│   ├── index.jsonl                               # 历史键 → 会话文件
│   └── 2026/11/23/2026-11-23T02-31-00_s_….jsonl  # 一段对话
└── rejected-2026-11-23.jsonl                     # 未进入对话就被拒绝的请求（Key 错误、请求体错误、未知模型）
```

每行带 `t`（毫秒时间戳）、`type` 与 `req`（请求 ID，同 `X-Request-Id` 响应头），事件依次为 `session` → `turn_start`（`/v1/messages` 的请求带 `cache_control: {"sent","used"}`：请求里有几个提示缓存断点、网关计费用了几个）→ `message` → `attempt` / `attempt_end`（每次尝试一对，含账号、会话复用路径 `path` 与未复用原因 `reason`；`attempt_end.usage_frames` 是这次尝试收到的 `turn_usage` 帧数，`usage_repeats` 是其中与前一帧完全相同、没有重复计入的帧数，`usage_mode` 说明同一条回复里第一帧之后的用量怎么合并：`single`（每条回复只有一帧）、`summed`（相加）、`cumulative`（当作累计值替换）或 `mixed`（两种都有））→ `message`（回复）→ `turn_end`（状态、结束原因 `stop`、会话去向 `close`、延迟、首字时间与上游原始用量）。

**默认只记元数据**：字符数、字节数、工具名与 ID、路由、错误与用量；对话文本、工具参数与工具输出不会落盘。上游错误信息会脱敏并截断。文件权限为 `0600`。回复中途断开（客户端离开或上游出错）时，回复的 `message` 行带 `"partial": true`，记录断开前已输出的部分；客户端离开时 `turn_end` 记为 `client_gone`（HTTP 499），其中的用量含按已发送文字估算的那部分。

常用查询：

```bash
# 今天哪些会话因心跳失败断开过
rg -l '"detail":"ping_failed"' data/logs/sessions/2026/11/23
# 为什么没复用云端会话
rg -o '"reason":"[a-z_]+"' data/logs/sessions -N | sort | uniq -c
```

### 对话正文记录

排查问题时可以打开 `request_log_content` 记录对话正文。正文写进会话日志旁的同名文件 `<会话文件名>.content.jsonl`（同样 `0600`），与元数据一一对应：每个 `message` 元数据行对应一行正文、块与块顺序一致；系统提示词按哈希每个会话文件只写一次。请求带的图片、文件和工具返回的图片也一并保存，见下文「图片与文件」。

```
data/logs/sessions/2026/11/23/
├── 2026-11-23T02-31-00_s_….jsonl           # 元数据
└── 2026-11-23T02-31-00_s_….content.jsonl   # 正文：系统提示词、输入、回复（含思考）、工具参数与工具结果
```

- **模式**：`errors` 先把请求正文暂存在内存，只有最终状态不是 `ok` 时才写盘；`all` 每个请求都写；`off`（默认）完全不记。
- **原样记录**：正文不截断、不脱敏，对话里的密钥、`.env` 内容、源码等会原样写盘；只有已登录的管理员和持 `admin_api_keys` 管理 Key 的脚本能读取，适合团队内部使用。
- **查看**：控制台请求详情中展示，对应接口 `GET /admin/requests/content?id=<请求 ID>` 接受已登录的管理员会话或 `admin_api_keys` 中的管理 Key（`Authorization: Bearer` 或 `x-api-key`）；`api_keys` 中的推理 Key 返回 `401`。
- **保留**：独立于元数据，保留 3 天（`log_retention_days` 更短时随它）；关闭正文记录后，之前留下的正文仍会按期清理。

#### 图片与文件

开启 `request_log_content`（`all`，或 `errors` 下失败的请求）后，请求里的图片、文件（PDF、文本等）和工具结果里的图片会连同正文一起保存，并在控制台请求详情里直接显示：

```
data/logs/
├── sessions/…                       # 元数据与正文
└── media/ab/<sha256>.png            # 附件本身，文件名是内容的 sha256
```

- **去重**：按字节的 sha256 命名，同一个附件无论发几次、在哪个会话里发，只存一份。正文行里只记类型、文件名、大小和 sha256，不含字节。
- **大小**：单个附件超过 32 MB 只记录条目，不保存内容，控制台里会说明原因。
- **链接附件**：用 URL 引用的文件网关没有下载过，只保留链接。
- **历史里的附件**：后续请求重发历史时只带摘要。如果之前的请求保存过它，就能显示，并刷新它的保留时间；没有保存过的显示为“没有拿到原始内容”。
- **保留**：与正文一致，保留 3 天（`log_retention_days` 更短时随它）。一个会话反复重发的附件不会过期。
- **查看**：接口 `GET /admin/requests/media?digest=<sha256>` 同样**只接受已登录的管理员会话**，API Key 返回 `403`。PNG、JPEG、GIF、WebP 在控制台里直接显示；其他文件（PDF、HTML、SVG 等）一律作为下载返回（`application/octet-stream` + `attachment`），并带 `nosniff` 和 `sandbox` 头，调用方发来的页面或矢量图不会以控制台的身份运行。是不是图片看文件内容，不看声明的类型和文件名：声明成图片、实际是音频之类的附件按实际类型保存、作为下载返回，下载的文件名也换成实际的扩展名（例如 `image-1.png` 下载为 `image-1.wav`）。

> 开启后启动日志会打印提醒。团队内部使用时建议告知成员对话会被记录、保留多久以及谁能查看。

### 环境变量覆盖

环境变量优先级高于 `config.yaml` 中对应字段：

| 环境变量 | 对应配置 | 说明 |
| :--- | :--- | :--- |
| `QUICK2API_LISTEN` | `listen_addrs` | 逗号分隔的监听地址，如 `127.0.0.1:18082,172.17.0.1:18082`（后者是宿主机在 docker 默认网桥 `docker0` 上的地址，与 `compose.yaml` 里本服务自己的网段无关；网关在自己的 compose 网络里时，用 `docker network inspect <网络名>` 查到的网关地址） |
| `QUICK2API_API_KEYS` | `api_keys` | 逗号分隔的推理 API Key 列表 |
| `QUICK2API_ADMIN_API_KEYS` | `admin_api_keys` | 逗号分隔的管理 API Key 列表 |
| `QUICK2API_ADMIN_PASSWORD` | `admin_password` | Web 控制台 `root` 登录密码（推荐使用 `EnvironmentFile` 注入） |
| `QUICK2API_DATA_DIR` | `data_dir` | 数据目录路径（相对路径按工作目录） |
| `QUICK2API_TLS_CERT_FILE` | `tls_cert_file` | 内置 HTTPS 证书链路径（与 `QUICK2API_TLS_KEY_FILE` 成对） |
| `QUICK2API_TLS_KEY_FILE` | `tls_key_file` | 内置 HTTPS 私钥路径（与 `QUICK2API_TLS_CERT_FILE` 成对） |
| `QUICK2API_TRUSTED_PROXIES` | `trusted_proxies` | 逗号分隔的可信代理 IP/CIDR，如 `127.0.0.1/32,192.168.250.1/32` |
| `QUICK2API_PROXY_URL` | `proxy_url` | 全局默认出口代理 |
| `QUICK2API_SEAMLESS_UPDATE` | `seamless_update` | `true` / `1` 开启、`false` / `0` 关闭无缝更新（仅 Linux / macOS） |
| `QUICK2API_DEBUG` | `debug` | 设为 `true` 或 `1` 开启调试日志 |
| `QUICK2API_REQUEST_LOG_CONTENT` | `request_log_content` | `off` / `errors` / `all` |

### 账号文件

账号目录中的每个 `*.json` 文件是一个账号对象（以 `.` 开头的文件和其他扩展名忽略）。程序写入时命名为 `邮箱__账号ID.json`，手工放入的文件可以叫任何名字，下次该账号被修改时改为规范文件名。目录按文件名排序，控制台账号列表即此顺序；新对话按配额权重随机选账号，与顺序无关。

```json
{
  "id": "account-1",
  "disabled": false,
  "proxy_url": "socks5h://user:pass@127.0.0.1:1080",
  "tenant_url": "https://your-cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev",
  "region": "us-east-1",
  "client_id": "REPLACE_WITH_SSO_OIDC_CLIENT_ID",
  "client_secret": "REPLACE_WITH_SSO_OIDC_CLIENT_SECRET",
  "access_token": "REPLACE_WITH_ACCESS_TOKEN",
  "access_token_expiry": 1760000000,
  "refresh_token": "REPLACE_WITH_REFRESH_TOKEN"
}
```

- 必须有 `id` 和 `tenant_url`；不认识的字段（其他工具导出的 `account_name`、`actor_arn` 等）忽略，程序重写文件时不再保留。
- **`runtime`（程序写入，不必手写）**：账号当前的冷却（类型、到期时间、原因）、最近一次额度读数、连接失败计数和首轮技能装载计数。重启后据此恢复：到期的冷却丢弃，其余的计数按各自的半衰期继续衰减，所以重启不会让刚被限流或配额用尽的账号立刻重新参与调度。变化先只做标记，约每 30 秒写一次变过的账号文件，退出时再写一次；刷新 Token、启用 / 禁用等本来就要重写文件的操作会顺带带上最新状态。控制台的导出、`/admin/accounts` 等接口不返回这一项。账号重新登录时保留额度读数，但去掉由旧 Token 引起的冷却。如果你手工改了某个账号文件、还没热重载，程序不会用状态写入覆盖它，等热重载读到改动后再写。
- 以下文件会被跳过并在运行日志中给出原因，不影响其他账号：JSON 无效、缺少 `id`、`proxy_url` 无效、一个文件里有多个账号（数组或 `{"accounts":[...]}`，请在控制台导入拆分）、`id` 与排在前面的文件重复。热重载时，原来由该文件提供的账号保持不变。
- 旧版单文件 `accounts.json` 不再读取，`accounts_file` 配置项也已移除（写在 `config.yaml` 里会让启动报未知字段）。迁移方法：启动新版本后在控制台「导入 JSON」中选择旧 `accounts.json` 文件导入，每个账号会拆成一个文件，ID、代理、内置技能状态均保留。
- 从没有 `data_dir` 的版本升级时，原来放在 `config.yaml` 旁边的 `accounts/`、`logs/`、`api_key.txt`、`api_key_policies.json`、`session_state_*.json` 需要移进 `data/`（或把对应配置项改成绝对路径）；请求日志索引里存的是相对路径，整个 `logs/` 目录搬过去后旧会话照常续接。

- **`proxy_url` 语义**：
  - `""`（留空或省略）：继承全局 `config.yaml` 中的 `proxy_url`。
  - `"direct"`：强制直连，绕过全局代理。
  - `"http://..."` / `"https://..."` / `"socks5://..."` / `"socks5h://..."`：该账号独占此出口代理（需包含显式端口）。

---

## 账号接入与多账号池管理

提供三种方式添加账号，可按部署环境自由组合：

### 方式一：Web 控制台登录（推荐）

每个 Amazon Quick 账号绑定专属的后端单元域名（`tenant_url`，**没有通用地址**）和 Identity Center 实例。控制台使用与官方桌面端相同的流程，这些信息都从登录回调中读取，不需要手动填写：

1. 登录 Web 控制台（`/admin/`），进入 **账号池** 页面，点击右上角 **「添加账号」**，选择「OAuth 登录」。
2. 可选填写账号 ID 和单账号出口代理（OIDC 注册与换取 Token 均经该代理出站，默认作用域为官方 `quicksight:read_write`），点击 **`登录新账号`**，浏览器打开 `quick.aws.com` 登录页。
3. 登录要添加的账号，再在 AWS 授权页点 **「允许」**。后端换取 Token 后原子写入该账号的文件、触发热重载并立即拉取初始配额，控制台自动显示结果。

浏览器与网关在同一台机器上时全程自动完成：两步的回调都由本机监听器直接接住，控制台轮询到结果即可，不需要粘贴任何地址。

浏览器在另一台机器上（远程 VPS）时，回调地址指向网关的本机回环端口，浏览器打不开，登录需要**两次粘贴**。弹窗里会列出两步，当前一步高亮，并给出带本次登录端口的地址样式：

1. **第 1 步**：打开登录链接并在 `quick.aws.com` 完成登录，浏览器会停在 `http://localhost:<port>/callback?nonce=...`。页面打不开是正常的，把**地址栏里的完整地址**粘贴到「第 1 步」输入框并提交。控制台随即给出 `authorize_url`，并在新标签页打开 AWS 授权页（也可点弹窗里的 **「打开 AWS 授权页」**）。
2. **第 2 步**：在 AWS 授权页点 **「允许」**，浏览器会停在 `http://127.0.0.1:<port>/?code=...&state=...`。同样复制地址栏里的完整地址，粘贴到「第 2 步」输入框并提交。后端换取 Token、写入账号、触发热重载并拉取初始配额，控制台显示结果。

提交按钮在请求期间显示加载中并禁用（第 1 步要注册 OIDC 客户端，最长约 25 秒），不会重复提交。下面三种粘错的地址只会被拒绝，不会结束登录，控制台会说明下一步该做什么：

- 粘的是 `quick.aws.com` 的登录链接本身（带 `qwSurface`）：提示先打开它完成登录，再粘浏览器停住的 `localhost` 地址；
- 粘的是 AWS 授权页本身（带 `client_id`、`response_type` 的 `/authorize` 链接）：提示先打开它点「允许」，再粘 `http://127.0.0.1:<port>/?code=...` 地址；
- 在第 2 步又粘了一次第 1 步的地址：提示第 1 步已完成，现在需要第 2 步的地址。

以上三种只是被拒绝，登录继续；10 分钟的有效期从点击「登录新账号」时开始计算，不从粘错的时间算起。但第 2 步的地址里 `code` 被 AWS 拒绝或已经过期，以及用户在授权页点了拒绝（`error=access_denied`），都会结束这次登录，恢复不了，只能重新点「登录新账号」发起一次。

网关无需开放额外端口。

已在池中的账号（同一 `tenant_url`、同一邮箱）再次登录会更新原账号并保留原 ID。

> **排查提示**：若 AWS 授权页提示 `Your session has expired`，不要点浏览器后退或复用旧链接，点「重新登录」并在新标签页（或无痕窗口）一次完成。
> 在同一弹窗内也可切换到 **「导入 JSON」** 标签页，选择一个或多个账号文件，或粘贴单账号对象 / 数组导入，并支持导入时统一覆盖出口代理。导入的账号与已有账号 ID 相同、或在同一 `tenant_url` 下邮箱 / `external_id` 相同时更新原账号（保留原 ID），否则新增；没有 `id` 的账号自动分配 `account-xxxxxxxx`。

### 方式二：命令行登录（`quick2api login`）

与 Web 控制台相同的流程：打印并在浏览器打开登录链接，浏览器在本机时自动完成；在 SSH 等远程终端中，把浏览器停住的两个本机地址依次粘贴到终端回车即可。

```bash
# 本机有浏览器：自动打开登录页
./quick2api login -config config.yaml -id my-account-1 -proxy socks5h://127.0.0.1:1080

# 远程 SSH / 无图形界面服务器：只打印链接，在终端粘贴地址
./quick2api login -config config.yaml -no-browser
```

参数：`-config`（从中读取数据目录、账号目录与全局代理；不传时用默认值与环境变量，即工作目录下的 `data/accounts`）、`-accounts-dir`（直接指定账号目录，相对路径按工作目录）、`-id`（新账号 ID，默认 `social-<随机>`；已有账号再次登录保留原 ID）、`-proxy`、`-no-browser`。

> **官方端点校验**：Web 控制台与命令行登录读到的端点，以及「导入 JSON」的账号，只接受官方端点，否则直接拒绝并指出具体主机（如 `tenant_url host "evil.com" is not an Amazon Quick endpoint`）：`tenant_url` 须为不带端口、路径、查询参数与用户信息的 `https://` 地址，主机属于 `*.plato.ai.aws.dev`、`*.quicksuite.aws.dev`、`*.quick.aws.dev`、`*.quick.aws.com` 或 `quick.aws.com`；`issuer_url` 主机须为 `identitycenter.amazonaws.com`、`*.awsapps.com` 或 `oidc.<region>.amazonaws.com`；`region` 须为 AWS 区域名（如 `us-east-1`）。启动或热重载时直接读取的账号文件不做此校验。

### 方式三：Windows 桌面端一键导入（`quick2api import-desktop`）

若你的 Windows 电脑已登录官方 Amazon Quick 桌面客户端，可直接从 Windows 凭据管理器读取并重组分片凭证，安全写入账号目录（不向终端输出任何明文 Token 或邮箱信息）：

```powershell
# 导入到本地账号目录（可选同时绑定单账号代理）
.\quick2api.exe import-desktop -config config.yaml -proxy socks5h://127.0.0.1:1080
```

导出后可把账号文件复制到服务器的账号目录再热重载，或在 Web 控制台「导入 JSON」中选择这些文件导入。

### 零停机热重载

手动增删或修改账号目录中的文件后，无需重启进程，可通过任意一种方式立即热重载：

```bash
# 方式 A：向进程发送 SIGHUP（Unix/Linux）
kill -HUP $(pidof quick2api)
# 或配合 systemd：
systemctl reload quick2api

# 方式 B：调用管理接口（需 admin_api_keys 中的管理 Key）或点击 Web 控制台「热重载账号」按钮
# ADMIN_API_KEY 是 admin_api_keys 里配置的某个管理 Key
curl -X POST http://127.0.0.1:18082/admin/reload \
  -H "Authorization: Bearer $ADMIN_API_KEY"
```

### 故障诊断（`quick2api doctor`）

排查登录或上游问题时，可生成一份可直接贴到 issue 的 JSON 诊断报告：

```bash
./quick2api doctor -config config.yaml          # 只读本地配置与账号目录
./quick2api doctor -config config.yaml -online  # 另对每个启用账号发一次只读的 profile/usage 请求
```

报告包含版本与平台、配置摘要（Key 只给数量）、每个账号的端点形状、区域、代理类型、各凭证是否存在及剩余有效期，`-online` 时附上请求状态、延迟与配额百分比。报告不含任何 Token、client_secret、API Key、密码、邮箱或显示名；租户与 issuer 的专属部分会截短，上游错误信息会脱敏并截断。`doctor` 不刷新 Token，也不写任何文件；Token 已过期的账号会标注跳过。

### 部署后自检（`quick2api smoke`）

部署或升级后，用真实客户端身份把对外协议跑一遍（每次运行都会消耗真实配额）：

```bash
./quick2api smoke -base http://127.0.0.1:18082 -key sk-... [-model quick-fast] [-timeout 120s]
```

逐项打印 `PASS` / `FAIL`、延迟与上游报告的 usage，覆盖 OpenAI 与 Anthropic 两种形状的 `/v1/models`、`/v1/key`、Chat Completions（非流式与带 `include_usage` 的流式）、`/v1/messages`（非流式与流式事件顺序）、`/v1/messages/count_tokens`、Responses（流式、`previous_response_id` 追问、读取与删除）、Chat 与 Messages 的 `get_time` 工具往返，以及错误 Key 在两种协议下各自的 401 形状。任一项失败时退出码非零。默认使用最便宜的 `quick-fast` 和极短提示；不要把它放进定时任务。

### 重新测量计数器（`quick2api calibrate`）

`billing_mode: local` 的计数器带有一份内置校准。Quick 换了底层模型或分词方式时，对着运行中的网关重新测一遍。每段文本都是一次真实请求，会消耗配额：默认 200 段约发 240 个请求，Quick 每个请求报约 6 万 token（几乎都是它自己提示词的缓存读），合计约 1400 万 token。

```bash
./quick2api calibrate -config config.yaml -key sk-... [-base http://127.0.0.1:18082] [-samples /path/to/repo,/path/to/docs] [-n 200]
```

文本来自请求日志里记下的正文（`request_log_content` 为 `errors` 或 `all` 时，系统提示、消息、工具调用和工具结果，最新的会话优先；`-logs=false` 不用），加上 `-samples` 指定的文件或目录里的源码和文档；600 字节以下的不用，超过 12 KB 的随机截取 1.5–12 KB 的一段；另有一组生成的数字、哈希、base64、emoji、日文、韩文、俄文等文本，只用来拟合，不参与评分。日志里的正文会再发给上游一次，输出里只有文件名和请求 id，不会打印正文；`-dump` 会把每段文本和测量结果写进指定文件。每段文本放在系统提示里发给 `-model`（默认 `quick-fast`），放在用户消息里会被 Quick 附上日历，干扰测量。运行中会穿插空文本测 Quick 自己的提示词大小，各次结果相差超过 100 token 时报错，不保存。

结果按文本类型打印交叉验证误差、最差的几段，以及内置校准在这批文本上的误差，然后写入数据目录的 `token_calibration.json`（或 `-out` 指定的路径）。网关下次启动时读取它，启动日志会打印正在用哪份校准；文件不存在用内置校准，文件损坏或版本不符会告警并改用内置校准。

### Prometheus 指标（`/metrics`）

`GET /metrics` 输出 Prometheus 文本格式（无第三方依赖），只接受管理员会话或管理 Key（`admin_api_keys`），抓取端用 Bearer：

```yaml
scrape_configs:
  - job_name: quick2api
    metrics_path: /metrics
    authorization:
      credentials: "<admin_api_key>"
    static_configs:
      - targets: ["127.0.0.1:18082"]
```

指标：`quick2api_build_info`、`quick2api_requests_total`（protocol/status/code/model，模型标签在 Quick 报告实际模型时用它，否则用请求解析到的档位 ID（如 `quick-smart`），两者都没有时用 `unknown`；绝不使用客户端自己写的模型名，标签值会截断清洗）、`quick2api_request_duration_seconds` 与 `quick2api_ttft_seconds`（按 protocol 的直方图，桶 0.5–600 秒）、`quick2api_tokens_total`（kind=input/cache_read/cache_write/output, model）、`quick2api_accounts{state}`、`quick2api_connections_active`、`quick2api_capacity_monthly_units_left` / `_burn_per_hour` / `_runway_hours`（未知时不输出该样本）、`quick2api_alerts_sent_total{event}`。请求计数只覆盖进入完成流程的请求；在 `internal/quick` 里没有新增计数器。

计数器在请求结束时记录。`POST /admin/metrics/reset` 清空控制台的统计与请求列表，但**不清空** Prometheus 计数器：它们是只增不减的累计值，由 Prometheus 自己按抓取区间求速率，重启进程后才从零开始。

示例告警规则：

```yaml
groups:
  - name: quick2api
    rules:
      - alert: Quick2APIRunwayLow
        expr: quick2api_capacity_runway_hours < 24
        for: 30m
        annotations:
          summary: "Quick 月度额度跑道不足 24 小时"

      - alert: Quick2APIHigh5xx
        expr: |
          sum(rate(quick2api_requests_total{status=~"5.."}[10m]))
            / sum(rate(quick2api_requests_total[10m])) > 0.10
        for: 10m
        annotations:
          summary: "Quick2API 5xx 比例超过 10%"
```

---

## 内置 Web 管理控制台

访问 `http://<host>:18082/admin/`（或反向代理后的 `https://quick.example.com/admin/`），使用用户名 `root` 与配置的管理密码登录：

- **概览**：账号池状态条（每个状态一段，宽度即真实数量，点击直接跳到该状态的账号列表）、池提醒（可用账号偏低、月度配额批量耗尽、需要重新登录、刷新令牌即将到期、上游异常）、池内月度配额与下次重置时间、累计请求/Token/缓存命中/平均延迟、24 小时流量图（请求/Token 双视图）、模型分布及最近请求（仅记录元数据，点击一行查看处理过程）。
- **账号池**：为几百个账号设计，不再是一账号一张卡片。
  - 状态条 + 图例按状态筛选；搜索（邮箱、名称、ID、代理、标签、备注、错误）、区域筛选、标签筛选、按状态/配额用量/冷却剩余/Token 剩余/技能装载落空率排序；服务端分页（25/50/100/200 条），列表只带摘要，轮询开销与账号总数无关。
  - **标签与备注**：在详情抽屉里给账号打标签（如采购批次、供应商，最多 8 个）、写备注；列表里点标签只看这一批，再「选择全部 N 个匹配账号」即可整批启用、禁用、刷新配额或删除。标签和备注写在账号文件里，导出的 CSV 也有，不影响调度。接口：`POST /admin/accounts/meta {"id","tags","note"}`，列表与批量操作的筛选参数是 `tag`（逗号分隔，任一匹配）。
  - 勾选本页或「选择全部 N 个匹配账号」后做批量操作：启用、禁用、清除冷却、设置代理、刷新配额、清理设备记录、删除；每个操作先写明作用范围（例如「全部 292 个匹配账号（当前筛选：月度配额用尽）」）再执行，删除必须带筛选条件。
  - 点击一行打开详情抽屉：月度/会话配额与重置时间、免费试用到期日、冷却与最近错误、令牌有效期、出口代理与一键探测、技能装载落空率、跨对话数据（删除过的 Agent Files、留下的空文件夹）、内置技能（检查/全部关闭/还原）、设备记录（读取、立即清理，清理在后台进行，数字随进度更新）、统计以来的用量。
  - 在线 **OAuth 回调登录 / JSON 导入**、**热重载账号**，以及按当前筛选 **导出 CSV / JSON**（不含任何令牌，CSV 单元格做了公式注入防护）。
- **请求记录**：最新 50 条请求（重启后保留，重置统计后清空），可按模型、状态筛选，也可搜请求 ID、账号、会话；每行并列 Quick 报的上游 Token 和网关自己数的本地 Token（见「计费方式」里的「对照」）；点击一行打开请求详情抽屉（处理过程、所用的 API Key、记录下来的对话正文、所在会话的全部请求），点击会话标签只看该会话。
  - **搜索对话内容**：在已记录的对话正文里搜索（不区分大小写、按字面匹配，不搜系统提示词），可限定只搜输入或只搜回复，以及最近 1 小时 / 24 小时 / 3 天 / 7 天。结果给出命中处前后的文字，点击后打开对应请求并定位到那条消息，正文里的匹配处会标出。需要 `request_log_content` 为 `errors`（只能搜到失败请求）或 `all`，只能搜到仍在保留期内的正文（3 天，`log_retention_days` 更短时随它）。一次搜索最多返回 200 处（默认 50）、最多扫 2000 个会话文件和 512 MB、8 秒超时；碰到任何一个上限，结果会明确说明搜到了哪里。
- **用量统计**：按模型汇总、按账号分摊及最新 50 条请求明细（支持按模型与状态筛选、支持重置统计；统计保存在数据目录里，重启后接着计）。请求详情在右侧抽屉打开，链接形如 `#/?req=<请求 ID>`，可以分享给同一台控制台的其他管理员。页面顶部可以切到三个视图：**总览**——累计、按模型、按账号（和以前一样）；**账号 × 模型**——展开一个账号看它用过的每个模型的请求数、输入/输出 Token、缓存读和命中率、成本、首字延迟、平均输出耗时和输出总时长（账号抽屉里也有同样的一块），可按输出总时长、成本、Token 等排序；**配额对照**——Quick 的配额按模型工作的时间计量时，已用量的增长应该和输出耗时成正比，这里把每个账号两次配额读数之间的增长和期间的耗时放在一起，看哪一项（输出耗时、总耗时、Token）在账号之间最一致，并标出配额涨了但没有请求经过本网关的用量。按模型的记录从这个功能上线后的第一个请求开始，更早的请求只有账号合计，展开账号能看到「升级前的累计」一行，Token 和请求数都在，只是没有模型、成本和耗时拆分；配额对照要每个账号至少 3 个窗口才参与比较，数据积累得越久越有参考价值。
- **运行日志**：内存环形缓冲（最近 1000 条），支持按级别（`INFO`/`WARN`/`ERROR`）、模块标签与关键字实时过滤、暂停跟踪与一键复制；所有日志在入缓冲前自动对 `Bearer`、`aoa_`/`aor_` Token 及代理账密进行脱敏。
- **设置**：在线编辑 `config.yaml`。保存时先按启动时的规则校验，不通过则不写盘；通过后只改写修改过的那几行（注释、空行和顺序保留），然后生效。每项的说明是当前版本内置的，不显示文件里的注释（旧版本写的注释可能还在讲已停用的配置项）。每项标出生效方式：
  - **保存即生效**：`proxy_url`（使用全局代理的账号断开旧连接后改走新代理）、`trusted_proxies`、`client_ip_header`、`max_concurrent_turns`、`orphan_grace_sec`、`affinity_wait_sec`、`affinity_wait_min_tokens`、`log_retention_days`、`request_log_content`（开启时二次确认并写一条 WARN 日志）、`debug`。
  - **新会话生效**：`user_locale`、`user_timezone`，已在池中的云端会话不受影响；`user_timezone` 对请求日志新建的文件、导出文件名和告警时间保存即生效。
  - **重启后生效**：`listen_addrs`、`data_dir`、`tls_cert_file`、`tls_key_file`、`alert_webhook_url`、`seamless_update`；保存后标记「待重启」，进程继续用原值。
  - 被 `QUICK2API_*` 环境变量覆盖的项锁定并注明变量名；改文件不会生效。
  - 推理 Key 与管理 Key 只显示打码形式，可「生成新 Key」（完整 Key 只显示一次）和「吊销」（立即失效，最后一个推理 Key 不能吊销）；修改管理员密码需输入当前密码，改后其他控制台会话退出。Key 与密码只能通过登录会话修改，管理 API Key 不行。
  - 读取时带回文件哈希；期间文件被手工改过则拒绝保存（`409`），界面重新载入后再改。手工改过文件后可点「从文件重新加载」应用（Windows 没有 SIGHUP）。

**安全机制**：
- 登录成功后下发 `HttpOnly; SameSite=Strict; Path=/admin/` 会话 Cookie（HTTPS 下自动启用 `Secure`），支持默认 24 小时或勾选 14 天保持登录。
- 同一 IP 连续 8 次登录失败触发 5 分钟 `429` 锁定；基于 Cookie 的写操作强制校验 `X-Requested-With: quick2api-ui` 请求头防范 CSRF；`/admin/*` 严禁通配 CORS 且固定返回 `Cache-Control: no-store`。
- 自动化脚本需使用 `admin_api_keys` 中的管理 Key（`Authorization: Bearer <admin_api_key>`）调用 `/admin/*`；`api_keys` 中的推理 Key 一律返回 `401`。未配置 `admin_api_keys` 时只能通过控制台登录管理。

---

## 客户端调用示例

以下示例的 Key 都是推理 Key（`data/api_key.txt` 里自动生成的值，或 `api_keys` 中配置的值）。Claude Code 与 Codex 的配置片段见[快速开始](#接入-claude-code-与-codex)；接入 new-api 等聚合网关见[下一节](#接入-new-api-等聚合网关)。

### `curl` 流式调用（含思考过程）

```bash
# API_KEY：data/api_key.txt 里自动生成的 Key，或 api_keys 里配置的 Key
export API_KEY="$(cat data/api_key.txt)"

curl -N http://127.0.0.1:18082/v1/chat/completions \
  -H "Authorization: Bearer $API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "quick-smart(high)",
    "stream": true,
    "stream_options": {"include_usage": true},
    "messages": [
      {"role": "user", "content": "简述 Go 中 channel 与 mutex 的选型原则"}
    ]
  }'
```

### Python（OpenAI SDK）

```python
import os

from openai import OpenAI

client = OpenAI(
    base_url="https://quick.example.com/v1",
    api_key=os.environ["QUICK2API_API_KEY"],  # 推理 Key
)

resp = client.chat.completions.create(
    model="quick-balanced",
    reasoning_effort="medium",
    messages=[{"role": "user", "content": "Hello!"}],
)
print(resp.choices[0].message.content)
```

---

## 接入 new-api 等聚合网关

把 quick2api 作为渠道接入 [new-api](https://github.com/QuantumNous/new-api)、One API、CLIProxyAPI 等聚合网关，让自己的应用或团队用一个入口、一套 Key 统一调用时，建议按下面配置。原因来自对 new-api 当前实现的核对：渠道错误会触发自动禁用和重试，用量字段决定计量。quick2api 不提供账号，使用的 Quick 账号须是自己持有的，并遵守 AWS 的服务条款（见页首的合规声明）。

### 渠道配置

- **渠道类型**：OpenAI Compatible
- **Base URL**：`http://127.0.0.1:18082/v1`（若聚合网关运行在 Docker 容器内，可在 `listen_addrs` 中增加宿主机在 docker 默认网桥 `docker0` 上的地址如 `172.17.0.1:18082`，或直接填公网 HTTPS 地址；这与 `compose.yaml` 里本服务自己的网段无关，网关在自己的 compose 网络里时用 `docker network inspect <网络名>` 查到的网关地址）
- **API Key**：网关的推理 Key（`data/api_key.txt` 里自动生成的值，或 `api_keys` 中配置的值）
- **模型列表**：可直接拉取 `/v1/models`，或按需映射 `quick-fast`、`quick-balanced`、`quick-smart`，以及带思考强度后缀的名字（如 `quick-smart(max)`，见「思考强度」）

> 响应里的 `model` 是上游实际模型（如 `us.anthropic.claude-opus-5-5`），不是请求的 `quick-smart`。若聚合网关按响应的 `model` 计费或做模型映射，需要为这些名字配置对应规则，或改用请求的模型名计费。

### 建议设置与计量

- **自动禁用**：把 `401` 从该渠道的自动禁用状态码里去掉（默认只禁用 `401`），或直接关闭该渠道的自动禁用。quick2api 的 `401` 只表示调用方 Key 过期或填错，不代表渠道失效；换 Key 或重启后第一次请求就可能把整条渠道禁用。
- **重试次数**：`RetryTimes` 至少设为 `1`。new-api 默认不重试；quick2api 在账号轮换、临时超时等情况下需要一次重试才能落到健康的账号上。
- **`504` 不会重试**：new-api 把 `504` 列为永不重试。quick2api 的 `504` 表示请求超过了时限（10 分钟，`max` 强度 30 分钟）或回复长时间没有进展，属于可重试的临时失败；在 new-api 的重试状态码里加上 `504`。
- **`Retry-After` 不被遵守**：quick2api 在全部账号冷却时返回 `429` 并带 `Retry-After`，new-api 的重试不看这个头，会立即重试。把 `RetryTimes` 控制在 1–2 次，避免在冷却期空转。
- **渠道测试阈值**：`ChannelDisableThreshold` 默认 `5.0`，渠道测试连续失败会禁用渠道；quick2api 的健康检查依赖至少一个可用账号，新部署或账号全部冷却时测试会失败，调大阈值或先加好账号再启用自动测试。
- **计费方式**（`billing_mode`，单个 Key 可另设）：
  - `upstream`（默认）把 Quick 报的用量原样转给客户端、记进 Key。其中有不少不是客户端发的：Quick 自己的提示词和工具每次模型调用约 5.8 万 token；大请求分段发送时每一段都再算一遍；会话导入、换账号、过期重建都要重新写一遍缓存；工具名和工具结果也被 Quick 包装过。
  - `local` 改用网关自己数的客户端请求：工具定义、系统提示、每条消息的文字、工具调用和工具结果，以及 `/v1/messages` 里客户端随助手消息发回的思考块（Anthropic 从 Claude Opus 4.5 起把之前各轮的思考留在上下文里，照提示计费），按下面的计数器数；图片按 Anthropic 的规则，宽 × 高 / 750，长边先缩到 1568 像素，最多 1600，拿不到图片原始字节时按 1600 算。数出的输入再按客户端所用 API 的提示缓存规则拆开，每个 Key 每个模型一份：`/v1/messages` 照 Anthropic，只缓存 `cache_control` 断点标记的前缀，最少 1024 token，在断点及其前 19 个块里找已缓存的最长前缀算缓存读，断点之间新增的算缓存写，`ttl: "1h"` 的写入单独报在 `cache_creation.ephemeral_1h_input_tokens`，5 分钟内（1 小时断点 1 小时内）没再用到就过期，每次命中重新计时；Chat Completions 和 Responses 照 OpenAI，自动缓存所有前缀，按 128 token 一档算缓存读，写入不另收费。最后一个断点之后的部分算普通输入：Claude Code 这类把断点打在最后一条消息上的客户端，输入通常是 0，每轮新增的内容都在缓存写里，和 Anthropic 官方 API 报的一样（官方报个位数）；完全不打断点的请求不缓存，每轮整段都算输入。请求详情的「缓存断点」一行列出请求带了几个 `cache_control`、计费用了几个：带 0 个说明断点没到网关，客户端没发或中转删了；带的比用的多，是有断点落在网关不用的地方（思考块、服务端工具块、对话中间的 `system` 消息、工具结果内部），或和别的断点合并了（系统提示的几个块、相邻的文字块）。输出仍用 Quick 报的数字，包括思考过程，只扣掉分段发送时 Quick 对每一段的确认回复。`count_tokens` 也改用同一个计数器。
  - 两种方式下都不计费的情况不变：本地应答的旁路请求和重复短请求、Quick 没跑模型就交出的排队工具调用（只报 1 / 1）、失败且 Quick 没报用量的请求。失败的请求不写虚拟缓存，下一次照样算缓存写入。
  - 计数器是在 Quick 上实测拟合的：把一段文本放进系统提示发一次，Quick 报的提示总量减去空文本时的总量，就是这段文本的 token 数。内置的校准测了 240 段真实文本（Go、TS/JS、Python、Markdown、中文文档、JSON、diff、命令输出、实际客户端的系统提示）和 28 段生成的特殊字符文本，5 折交叉验证：合计误差 −0.6%，单段平均误差 4.3%，90% 的文本在 8.8% 以内，最差 23.8%（TypeScript 声明文件）。Quick 各档位共用一个分词器。Quick 换了模型或分词方式后，用 `quick2api calibrate` 重新测，见「重新测量计数器」。
  - 注意：`local` 下记到 Key 上的用量少于账号池实际消耗的量，差额是 Quick 自身的开销；规划账号池容量时按统计页的上游用量，不要按 `local` 的计量。多个实例时同一个 Key 要固定落在同一个实例上。
  - 对照：两种方式下网关都算一份本地计数，`upstream` 的 Key 只记录、不计费，切到 `local` 之前可以先看两边差多少。控制台「请求记录」在上游 Token 旁多一列本地 Token，按本地计数计费的请求标「计费」，鼠标停在数字上显示输入、缓存读、缓存写、输出的拆分；「请求详情」两份都列出。请求日志的 `turn_end` 里 `usage` 是 Quick 报的，`local` 是本地计数，`billed_local: true` 表示按 `local` 计费。
  - 虚拟缓存跨重启：每分钟和退出时写进数据目录的 `prompt_cache.bin`，启动时读回并丢掉已过期的前缀，所以更新或重启后，进行中的对话照常按缓存读计。进程被强杀或断电时丢掉最近一分钟的写入，这些对话下一轮按缓存写入计。文件只存前缀的哈希、过期时间和「Key + 模型 + 协议」的哈希，没有对话内容和 Key；文件损坏时启动日志告警，缓存从空开始。
- **用量与计费**：OpenAI 格式的 `prompt_tokens` 已包含缓存读取与缓存写入，`prompt_tokens_details.cached_tokens`、`cache_creation_input_tokens` 和 `cache_write_tokens` 给出拆分；Anthropic 格式的 `input_tokens` 不含缓存，`cache_read_input_tokens` / `cache_creation_input_tokens` 单独计费。没有 5 分钟/1 小时缓存写入的拆分时，new-api 会把全部写入按 5 分钟档计价，1 小时缓存写入会少算。Quick 按每次模型调用报用量：分段发送时每一段是一条单独的用户消息，各报各的，网关逐项相加；同一条回复里有几帧用量时（中间调用了内置工具），只有一帧的每一项计数都不小于这条回复已计的用量、且费用在 1e-9 容差内不小于已计费用（小数额取绝对值，大数额按已计费用的相对值），才当作累计值替换，否则相加，同一笔用量不会算两次；判断不看 message id，同一 id 的两帧可能正是两次调用。反过来，后一帧若在每一项上都盖过前一帧，会被当作累计值而少算，这种情形没有在抓到的帧里出现过。回复被停止词或输出上限截断、或客户端在回复中途断开时，Quick 已报的用量（含分段）照常计入，还没报的那次调用按已收到的文字估算输出；Quick 一次都没报时，输入也按 `count_tokens` 的估算计入（`billing_mode: local` 时输入按本地计数和虚拟缓存计）。客户端断开的请求记为 `client_gone`（HTTP 499）。
- **调用方之间的数据隔离**：多个用户或应用共用同一个网关时，同一个 Quick 账号会轮流服务它们。网关建的会话都是无痕的，Quick 不会从中提取记忆（抽查过的账号里，每个只有 7 条账号自带的种子记忆，没有一条来自对话）；但模型文件工具写的 Agent Files 跨对话保留，一个调用方存的文件别的调用方能列出、读出。网关会在用过 Quick 自带工具的那一轮结束后、以及每 30 分钟删掉这些文件，所以池里只能放网关专用的账号。空间（Spaces）、应用等账号级资源要模型按调用方指示专门去建，网关没有清理。
- **`max` 强度的超时**：`max` 请求最长可运行 30 分钟，new-api 的渠道超时要不小于 1800 秒，否则 new-api 先断开。
- **错误文案**：发给客户端的错误只说明失败类型并带 `(request id: …)`，不含上游厂商、账号或凭据信息；原始错误在服务端日志和「请求日志」里按该 request id 可查。

---

## 生产环境部署指南

推荐架构：**`quick2api` 仅监听本机回环 `127.0.0.1:18082` + `systemd` 守护进程 + `Nginx` TLS 反向代理**。

### 1. 准备目录与文件权限

```bash
sudo mkdir -p /opt/quick2api
sudo cp quick2api-linux-amd64 /opt/quick2api/quick2api
sudo chmod 0755 /opt/quick2api/quick2api

# 放置 config.yaml 并建立数据目录 data/（账号与自动生成的 API Key 都在其中，之后通过控制台登录或导入添加账号）
sudo cp config.example.yaml /opt/quick2api/config.yaml
sudo install -d -m 0700 /opt/quick2api/data

# 使用独立环境文件存放管理密码，避免明文写入 systemd unit 或 config.yaml
cat <<'EOF' | sudo tee /opt/quick2api/quick2api.env >/dev/null
QUICK2API_ADMIN_PASSWORD=请替换为高强度随机密码
EOF

# 严格收紧凭证文件权限
sudo chown -R root:root /opt/quick2api/{config.yaml,data,quick2api.env}
sudo chmod 0600 /opt/quick2api/{config.yaml,quick2api.env}
```

### 2. 配置 `systemd` 服务

创建 `/etc/systemd/system/quick2api.service`：

```ini
[Unit]
Description=quick2api OpenAI-compatible gateway for Amazon Quick
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=/opt/quick2api
EnvironmentFile=/opt/quick2api/quick2api.env
ExecStart=/opt/quick2api/quick2api -config /opt/quick2api/config.yaml
ExecReload=/bin/kill -HUP $MAINPID
Restart=always
RestartSec=3
LimitNOFILE=65535
# SIGTERM 后网关会等待处理中的请求，最长 60 秒。
# systemd 必须在这之后才发 SIGKILL，所以超时要比宽限期长。
TimeoutStopSec=90

[Install]
WantedBy=multi-user.target
```

启用并启动服务：

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now quick2api
sudo systemctl status quick2api

# 验证本机健康检查
curl -fsS http://127.0.0.1:18082/healthz
```

`config.example.yaml` 里的 `api_keys` 是空数组：首次启动会生成 `sk-q2a-` 开头的随机 Key，写入 `/opt/quick2api/data/api_key.txt`（`0600`），也只打印一次到服务日志（`journalctl -u quick2api`）。把这个 Key 交给客户端即可；自己指定 Key 时不要保留占位符，含 `replace`、`change-me` 等字样的值会让启动失败。

### 3. 配置 Nginx + Let's Encrypt HTTPS 反向代理

创建 `/etc/nginx/sites-available/quick.example.com`（将域名替换为你的实际域名）：

```nginx
server {
    listen 80;
    listen [::]:80;
    server_name quick.example.com;

    location /.well-known/acme-challenge/ {
        root /var/www/html;
    }

    location / {
        return 301 https://$host$request_uri;
    }
}

server {
    listen 443 ssl http2;
    listen [::]:443 ssl http2;
    server_name quick.example.com;

    ssl_certificate     /etc/letsencrypt/live/quick.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/quick.example.com/privkey.pem;
    ssl_protocols       TLSv1.2 TLSv1.3;

    # 允许上传较大的多模态图片请求（网关的请求体上限是 64 MB）
    client_max_body_size 64m;

    # 通用代理头（确保后端识别 HTTPS 以自动下发 Secure Cookie）
    # 客户端地址取 X-Forwarded-For 最右侧不受信的跳，这里两行都要保留；
    # 只设 X-Real-IP、不转发 X-Forwarded-For 时把 client_ip_header 设为 X-Real-IP。
    proxy_http_version 1.1;
    proxy_set_header Host              $host;
    proxy_set_header X-Real-IP         $remote_addr;
    proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;

    # /v1/ 聊天补全接口：关闭缓冲以保证 SSE 流式输出零延迟
    location /v1/ {
        proxy_pass http://127.0.0.1:18082;
        proxy_buffering off;
        proxy_cache off;
        # 不小于 1800 秒：max 强度的请求最长 30 分钟，非流式请求在结束前没有输出
        proxy_read_timeout 1800s;
        proxy_send_timeout 1800s;
        chunked_transfer_encoding on;
    }

    # 管理面板与健康检查
    location / {
        proxy_pass http://127.0.0.1:18082;
        proxy_read_timeout 120s;
    }
}
```

启用站点并签发证书：

```bash
sudo ln -s /etc/nginx/sites-available/quick.example.com /etc/nginx/sites-enabled/
sudo nginx -t && sudo systemctl reload nginx

# 若尚未签发证书，可使用 certbot 签发（推荐 ECDSA）：
sudo certbot certonly --webroot -w /var/www/html -d quick.example.com --key-type ecdsa
sudo systemctl reload nginx
```

> **反向代理注意点**：
> 1. `/v1/` 路由必须配置 `proxy_buffering off;` 和足够长的 `proxy_read_timeout`（不小于 `1800s`，`max` 强度的请求最长 30 分钟），否则深度思考（`thinking` / `max`）长耗时流式响应容易被代理提前掐断或整块缓冲。
> 2. 务必透传 `X-Forwarded-Proto $scheme`，`quick2api` 在检测到本机反代透传 HTTPS 时会自动为管理员会话 Cookie 启用 `Secure` 标记。

**不用 Nginx 的内置 HTTPS**：没有反向代理时，直接在 `config.yaml` 里设置证书和私钥，所有监听地址都会用 HTTPS（最低 TLS 1.2），控制台与 `/v1/*` 都走加密连接，管理员会话 Cookie 自动带 `Secure`：

```yaml
tls_cert_file: /etc/letsencrypt/live/quick.example.com/fullchain.pem
tls_key_file:  /etc/letsencrypt/live/quick.example.com/privkey.pem
```

只设置其中一个会拒绝启动。证书由 certbot 续期后需要重启进程（证书在启动时读入）；`listen_addrs` 仍建议只监听本机回环，或按需监听内网地址。

> **反向代理与 CSRF**：控制台的写请求会核对 `Origin` 是否等于 `Host`，或等于可信代理传来的 `X-Forwarded-Host`。Nginx 请保留 `proxy_set_header Host $host;`；如果面板或隧道改写了 Host，要么补上这个头，要么把代理地址加入 `trusted_proxies`。代理不在 `trusted_proxies` 里时，它传来的 `client_ip_header`、`X-Forwarded-*` 一律不采信（登录限流会把所有客户端当成同一 IP）。

### 4. Docker 部署（可选）

仓库根目录的 `Dockerfile` 构建一个非 root 运行的静态镜像（`linux/amd64` / `linux/arm64`），`compose.yaml` 给出可直接启动的配置；推送 `v` 开头的版本标签后，`.github/workflows/docker.yml` 会把镜像发布到 `ghcr.io/<仓库>`。最短步骤见[快速开始](#快速开始)的方式 A，这里补充配置文件、账号文件与反向代理的细节。

```bash
# 宿主机 ./data 即容器的 /data：config.yaml、accounts/、logs/ 和状态文件都直接放在这里
mkdir -p data
# Linux 上把目录交给容器内的用户（UID/GID 10001），否则程序无法写入
sudo chown -R 10001:10001 data

# 可选：放入配置文件与账号文件；不放则使用默认值与环境变量。
# config.example.yaml 的 api_keys 是空数组，首次启动会自动生成 Key 到 data/api_key.txt
cp config.example.yaml data/config.yaml
mkdir -p data/accounts && cp accounts.example.json data/accounts/my-account.json

export QUICK2API_ADMIN_PASSWORD='请替换为高强度管理密码'
docker compose up -d

# 健康检查
curl -fsS http://127.0.0.1:18082/healthz
```

- 镜像内固定 `QUICK2API_LISTEN=0.0.0.0:18082`（默认只监听容器回环，映射端口也访问不到）和 `QUICK2API_DATA_DIR=/data`（数据目录就是挂载点，`config.yaml` 与 `accounts/`、`logs/` 同级）。这两项由环境变量覆盖，控制台里不能改。镜像里的程序文件对运行用户不可写，控制台的一键更新不可用；升级用 `docker compose pull && docker compose up -d`。
- **Nginx 在宿主机上时**：容器看到的直连对端是 compose 网络（`<项目名>_default`，不是 docker 的 `bridge`）的**网关**，不是回环。只把这一个地址加入可信代理，而不是整个子网——子网里任何别的容器都能自己写一跳、自选地址。`compose.yaml` 给默认网络固定了 `192.168.250.0/24`、网关 `192.168.250.1`，并设置 `QUICK2API_TRUSTED_PROXIES=127.0.0.1/32,192.168.250.1/32`；自己改了子网时这三处一起改（`docker network inspect` 可查已占用的网段），否则 HTTPS 反代后的 Secure Cookie 不会启用、登录限流会把所有客户端当成同一个 IP。旧配置里写 `172.17.0.0/16` 的做法信任整个默认网桥，不要再用。
- `compose.yaml` 只把端口发布到宿主机回环 `127.0.0.1:18082`，对外仍按上面的 Nginx + Let's Encrypt 配置提供 HTTPS；`/v1/` 的 `proxy_buffering off` 与长超时同样适用。需要局域网直连时把端口改为 `18082:18082`：这时信任网关只在宿主机 nginx 是唯一经它访问容器的东西时成立——Docker Desktop、rootless Docker 用 userland proxy 转发发布端口，所有局域网客户端都会以网关地址出现，也就能用 `X-Forwarded-For` 自选地址；Linux 上 rootful docker 会保留每个客户端自己的地址。
- 首次启动生成的管理密码与 API Key 只打印到 stderr，用 `docker compose logs -f` 查看。备份只需复制宿主机的 `./data`。

---

## HTTP 接口速查

### 公开 / 兼容接口

| 方法与路径 | 鉴权 | 说明 |
| :--- | :--- | :--- |
| `GET /healthz` | 无（输出按调用方不同） | 匿名的远程调用者只得到 `{"status","service"}`。完整信息（版本、可用账号数 `enabled_accounts`、活跃连接数、复用中的云端会话数与上游状态）只返回给：直接来自本机回环地址、且不带转发头的请求；已登录的控制台会话；带管理 Key（`admin_api_keys`）的请求。经反向代理转发的匿名请求带有转发头，同样只得到精简输出 |
| `GET /v1/models` | `Bearer <api_key>` | 返回可用模型列表 |
| `GET /v1/models/{id}` | `Bearer <api_key>` | 查询单个模型信息 |
| `GET /v1/key` | `Bearer <api_key>` | 查询**本 Key** 的限额与用量：模型白名单、到期时间、日请求数、Token 配额、并发与 RPM、实际生效的计费方式（`billing_mode`），以及今日 / 本月用量。没有策略的 Key，各项 limit 为 `null`（不限）；不会返回 Key 本身或其他 Key |
| `POST /v1/chat/completions` | `Bearer <api_key>` | OpenAI Chat Completions（流式/非流式） |
| `POST /v1/messages` | `Bearer <api_key>` 或 `x-api-key` | Anthropic Messages（流式/非流式，Claude Code 可用） |
| `POST /v1/messages/count_tokens` | 同上 | token 估算（响应头 `x-quick2api-token-count: estimated`）：计费方式为 `upstream` 的 Key 得到按字节的保守估算，`local` 的 Key 得到计费用的本地计数 |
| `POST /v1/responses` | `Bearer <api_key>` | OpenAI Responses（流式/非流式，Codex 可用） |
| `GET /v1/responses/{id}` | `Bearer <api_key>` | 取回由同一 Key 创建、仍在内存中的 Responses 响应；保留期是最后一次使用后 1 小时，读一次就重新计时（`get` 把整条链上的每个条目都延长，按 `previous_response_id` 回溯时同样如此） |
| `DELETE /v1/responses/{id}` | `Bearer <api_key>` | 删除该响应；之后再用它的 `previous_response_id` 会返回 `previous_response_not_found` |

三个对话接口共用同一条会话通道：工具调用是 Quick 的结构化 `tool_call`，历史前缀命中后复用同一个云端会话。工具调用 ID 原样是 Quick 给的 UUID；前面的转发层或客户端给它加上 `toolu_`、`call_` 或 `fc_` 前缀、去掉连字符或改了大小写再发回来时，匹配历史和对应工具结果都按原 ID 算，发回 Quick 的仍是它自己的 ID，会话照常复用。历史别处被客户端改动、哈希对不上时，只要最后一条的工具结果正好回答某个等待中会话的全部工具调用，且账号、档位、system 与工具定义相同，也接着用那个会话（请求日志里 `reason` 记为 `tool_ids`），之后按客户端的历史续接。客户端压缩过历史时例外：请求里发起这些调用之前的历史和那个会话对不上，消息变少了，或者更早的消息被改过（pi 自动压缩后只留摘要和最近的消息，等待中的工具调用也在其中；Kilo 在两次工具调用之间把旧的工具结果清空），会话里却还留着原来的内容，接着用的话模型照旧读它们，报回的用量也降不下来，客户端看到上下文没有变小，每轮都再压缩一次。这时网关关掉那个会话，把客户端的历史导入新会话（`reason` 记为 `compacted`）。只是回显的回复不一样（Claude Code 会去掉 Bash 命令开头的 `cd <目录> && `），或者发起调用的那条消息有改动，仍接着用原会话。这个判断不认任何客户端的摘要格式，只比对历史。

未命中时历史导入新的云端会话。Quick 的历史只能表示「助手先文本后工具调用、下一条用户消息先给出全部工具结果再写文本」的形状：有 `tool_use` 却缺对应 `tool_result`、同一轮助手消息在 `tool_use` 之后还有文本、用户文本插在工具结果之前、工具结果含文本和图片以外的块、同一轮重复的 `tool_use` ID，都会直接返回 400（`invalid_request`）而不是改写历史，也不会换账号重试。思考块（含签名 / `redacted_thinking`）照常丢弃；历史中的图片无法回放，纯图片的用户消息以占位文本导入。

Quick 拒绝登记请求里的工具时（`putOutpost` 返回 401、403、429 以外的 4xx），网关换一个账号再试一次；还被拒绝就返回 400（`invalid_request`，提示工具定义被拒），不再继续换号。Quick 给出的原因记在服务端日志和请求日志里。

### 客户端兼容说明

Claude Code 与 Codex 的接入配置见[快速开始](#接入-claude-code-与-codex)。下面是网关为这两类客户端做的兼容处理。

**Claude Code**（新版本）：对话中的 `role: "system"` 消息会以 `<system-reminder>` 文本并入相邻的 user 轮（位于 `tool_result` 之后），不改动系统提示词以保持会话复用；带 `clear_at: "next_user_message"` 且之后已有 user 轮的会被丢弃，剩余运行预算（`<total_tokens>…`）提示被忽略，`tool_addition` 声明的工具会追加注册。`cache_control`、`context_management`、`mcp_servers`、`container` 等第一方字段被忽略；纯文本 `document` 转为正文，PDF 等无法读取的文档保留占位提示；`thinking` / `redacted_thinking` 与服务端工具块（`server_tool_use`、`web_search_tool_result` 等）不回放。

**Codex**：`previous_response_id` 现在可用：网关在内存里保留响应，只记录本轮新增的输入并指向上一轮，按需回溯整条链；保留期是最后一次使用后 1 小时，每次回溯或 GET 都把整条链重新计时，所以进行中的 agent 不会丢掉根响应。总量 64 MB，单个 Key 最多 16 MB；超出时先丢该 Key 最旧的条目，仍超出再按全局最旧丢。单个响应超过一个 Key 的份额（16 MB）时不存储，它的 id 当作不存在：`previous_response_id` 返回 400 `previous_response_not_found`，GET 返回 404，该 Key 的其他条目不受影响。回溯没有固定的跳数上限，只受存储的条目数限制。条目只对创建它的 Key 可见，过期、被淘汰或祖先已被淘汰时同样返回 400 `previous_response_not_found`，此时请重发完整输入。`conversation` / `prompt` 这类需要服务端状态的字段仍返回 400。

Codex 的工具会按 Quick 能接受的形式展开后注册：`namespace` 工具（如 MCP 服务器）中的每个子工具扁平化为 `<namespace>__<name>`（命名空间以 `_` 结尾时直接拼接；含非法字符或超过 64 字符的名字会替换字符并追加哈希后缀），模型发起的调用会还原为原始的 `name` + `namespace` 与 `function_call` / `custom_tool_call` 类型；`custom`（自由格式）工具改为单个 `input` 字符串参数，其 `format` 中的语法（如 lark grammar）会写入工具描述供模型遵循。`web_search`、`file_search` 等托管工具由 OpenAI 服务端执行，会被直接忽略；扁平化后名字冲突、嵌套命名空间返回 400。

### Web 控制台与管理接口

以下 `/admin/*` 接口支持 **管理员会话 Cookie（非 GET 需附带 `X-Requested-With: quick2api-ui`，且 `Origin` / `Referer` 必须是控制台自身地址）** 或 **`Authorization: Bearer <admin_api_key>`**（`x-api-key` 亦可，Key 来自 `admin_api_keys`）。`api_keys` 中的推理 Key 不能调用这些接口：旧版本允许，升级后脚本需改用 `admin_api_keys`。标「**仅管理员会话**」的几项例外——它们能读取或交出密钥、对话正文、更新程序，管理 API Key 会被拒绝（`403 admin_session_required`）。

| 方法与路径 | 说明 |
| :--- | :--- |
| `GET /`、`GET /admin`、`GET /admin/` | Web 管理控制台入口 |
| `POST /admin/auth/login` | 管理员登录（`{"username":"root","password":"...","remember":false}`） |
| `POST /admin/auth/logout` | 退出登录并吊销当前会话 |
| `GET /admin/auth/me` | 查询当前登录状态 |
| `GET /admin/status` | 获取账号池实时状态与配额快照（附加 `?usage=1` 立即向远端拉取最新配额） |
| `GET /admin/onboarding?key=<id>` | 客户端接入片段：基础地址、该 Key 的打码信息与可用模型，以及 Claude Code / Codex / OpenAI / CC Switch 的模板（Key 位置是占位符） |
| `POST /admin/onboarding` | `{"id":"<key id>"}`，返回同一份片段但填入完整 Key 与 CC Switch 导入链接；仅在管理员点「复制」时调用 |
| `GET /admin/info` | 控制台用的常量：版本、提交、`request_log`、`request_log_content`、`request_log_content_days`、是否管理员会话；不含账号列表，几乎没有开销 |
| `GET /admin/accounts` | 账号列表，服务端筛选/排序/分页：`q`（邮箱、名称、ID、代理、区域、错误的子串）、`state`（逗号分隔：`available` `rate_limited` `session_quota` `monthly_quota` `subscription_expired` `auth` `disabled`）、`region`、`sort`（`email` `state` `monthly_percent` `session_percent` `cooldown` `access_expires` `preload_miss`）、`order`、`page`、`page_size`（默认 50，最大 500）。每项带派生的 `state`，不含租户、内置技能、设备记录（用 `/detail` 取）；同时返回全池 `summary` |
| `GET /admin/accounts/detail?id=` | 单个账号的完整状态，含租户、内置技能、设备记录 |
| `GET /admin/accounts/summary` | 全池摘要：各状态数量、配额合计、区域分布、下次配额重置时间、刷新令牌即将到期数、提醒列表（`pool_empty` `pool_low` `quota_exhausted` `auth_attention` `subscription_expired` `refresh_expiring` `preload_misses` `upstream_degraded`），以及活跃连接/会话与上游健康；轮询用它代替 `/admin/status` |
| `POST /admin/accounts/bulk` | 批量操作（`{"action":"enable" \| "disable" \| "delete" \| "reset-cooldown" \| "set-proxy" \| "refresh-usage" \| "clean-outposts","ids":[…]}` 或 `"filter":{"q","state","region"}`，二选一；`set-proxy` 另带 `proxy_url`）。一次最多 1000 个 id；`delete` 按筛选时筛选不能为空；`refresh-usage` 一次最多 100 个。`clean-outposts` 在后台清理这些账号的设备记录，规则与后台定期清理相同，同时清理 4 个账号；马上返回 `202`，`succeeded` 是已排队的账号数，`skipped` 是跳过的（`busy` 正在读取或清理、`unusable` 不存在、已禁用或需重新登录），进度看账号状态里的 `outposts_busy` 和 `/admin/accounts/summary` 的 `outposts_busy`（正在读取或清理的账号数）。部分失败也返回 200，失败项在 `failed`（最多 50 条，总数见 `failed_total`） |
| `GET /admin/accounts/export` | 按与列表相同的筛选导出账号清单：`format=csv`（默认，带 UTF-8 BOM）或 `json`；不含令牌与密钥 |
| `GET /admin/metrics` / `POST /admin/metrics/reset` | 查询或重置 24h 趋势、模型与账号用量统计（重启后保留） |
| `GET /admin/usage/accounts` | 每个账号用了哪些模型，以及各自的请求、输入/输出/缓存 Token、缓存命中率、成本、流式和带工具请求数、耗时；参数 `q`（邮箱、名称或 ID 的一部分）、`account_id`（精确一个）、`sort`（`output_ms` 默认、`requests`、`tokens`、`cost`、`errors`、`avg_output_ms`、`avg_latency_ms`）、`limit`（默认 50，最多 500）。耗时分首字延迟（请求到第一个字）和输出耗时（第一个字到回复结束），没有产出的请求只计入总耗时。每个账号最多保留 64 个模型名，超出的并入 `(other)`。按模型记录上线前的请求只有账号合计，作为 `legacy: true` 的一行（`(pre-breakdown)`）列在模型里，没有成本和耗时拆分，所以账号合计与 `GET /admin/metrics` 的 `by_account` 一致 |
| `GET /admin/usage/reconcile` | 把账号每次拉到的配额读数和期间的请求对照：已用量涨了多少、这段时间里请求的输出耗时、总耗时和 Token 是多少。参数 `q`、`account_id`、`limit` 只缩小账号列表，汇总与按模型的行始终覆盖全部账号；`sort`：`units` 默认、`ratio`、`windows`、`outside` |
| `GET /admin/keys/<id>/usage.csv` | 导出该推理 Key 最近 31 天按实际服务模型拆分的每日用量（`day,model,requests,input_tokens,cache_read_tokens,cache_write_tokens,output_tokens`）。`<id>` 是控制台 Key 后面的 `#id`（Key 的哈希前缀）；管理员会话或管理 Key 均可。Key 列表同时显示今日和本月合计 |
| `GET /admin/logs` / `POST /admin/logs/clear` | 查询（支持 `since`/`level`/`tag`/`q`/`limit`）或清空脱敏运行日志 |
| `POST /admin/reload` | 零停机热重载账号目录；返回中的 `skipped` 列出无法读取的文件及原因 |
| `GET /admin/config` | 读取 `config.yaml` 各项的当前值、生效方式、环境变量锁定与文件哈希；API Key 只返回打码形式，不返回管理员密码 |
| `PUT /admin/config` | 修改配置项（`{"hash","values":{"key":value}}`）：校验、只改写对应行、生效；返回 `applied`（已生效）与 `restart`（重启后生效）；文件在读取后被改过返回 `409` |
| `POST /admin/config/reload` | 按磁盘上的 `config.yaml` 重新应用配置（手工编辑后使用），返回同上 |
| `POST /admin/config/retired` | 从 `config.yaml` 删掉已停用的配置项和写在它们上面的注释（`{"hash"}`），其余内容原样保留，返回同上；已停用的环境变量不在文件里，不受影响 |
| `POST /admin/config/keys` | 生成或吊销推理 / 管理 Key（`{"hash","kind":"api_keys" \| "admin_api_keys","action":"create" \| "revoke","id"}`）；新 Key 只在本次响应中返回（**仅管理员会话**） |
| `POST /admin/config/password` | 修改管理员密码（`{"hash","current","new"}`，新密码至少 12 个字符），其他控制台会话退出（**仅管理员会话**） |
| `POST /admin/oauth/login` | 发起一次登录（`{"id","proxy_url"}`，均可选），返回 `login_id` 与 `quick.aws.com` 登录链接 `url`；默认作用域 `quicksight:read_write` |
| `GET /admin/oauth/login?login_id=` | 查询登录进度：`phase` 为 `login` / `authorize` / `saving` / `done` / `failed`，`callback_port` 为本次登录的回环端口，`authorize` 阶段附 `authorize_url`，`done` 时附入库的账号、`added` 与初始配额结果 |
| `POST /admin/oauth/paste` | 浏览器不在网关机器上时提交它停住的本机地址（`{"login_id","url"}`），返回同上；不属于当前步骤的地址（另一个登录、顺序颠倒、授权页本身、登录链接本身、缺 `code`）返回 400 `oauth_paste_rejected`，登录继续 |
| `POST /admin/oauth/cancel` | 取消一次登录（`{"login_id"}`） |
| `POST /admin/accounts/import` | 导入账号（`{"payload": ..., "files":[{"name","payload"}], "proxy_url": "..."}`）：`payload` 为粘贴的 JSON，`files` 为选择的文件，每项可以是单账号对象、数组或 `{"accounts":[...]}`；出错时指出具体文件 |
| `POST /admin/accounts/proxy` | 修改单账号出口代理（`{"id","proxy_url"}`）并立即断开旧连接 |
| `POST /admin/accounts/probe-proxy` | 经指定账号出口探测公网 IP 与延迟（`{"id"}`） |
| `POST /admin/accounts/toggle` | 启用或禁用指定账号（`{"id","disabled"}`） |
| `POST /admin/accounts/delete` | 永久删除指定账号（`{"id"}`）并原子持久化 |
| `POST /admin/accounts/reset-cooldown` | 清除单个账号（`{"id"}`）或全部账号（`{}`）的冷却状态 |
| `POST /admin/accounts/cloud-skills` | 检查、全部关闭或还原账号的 Quick 内置技能（`{"id","action":"check" \| "disable" \| "restore"}`）；关闭约需 1 分钟，同一账号同时只运行一个操作 |
| `POST /admin/accounts/outposts` | 只读：读取账号在 Quick 里的全部设备记录并按类型计数（`{"id"}`），结果放进账号状态的 `outposts` 字段，控制台「账号池」的「设备记录」一行用它；不删除任何记录，同一账号同时只运行一个读取或清理，记录多时约需 1 分钟 |
| `POST /admin/accounts/outposts/clean` | 立即清理单个账号（`{"id"}`）里已确认无用的设备记录，规则与后台定期清理相同（离线超过 1 小时的网关设备和空记录；官方客户端、在线的、其他名字的、本网关仍持有的一律保留）。清理在后台进行（每条约 1 秒，最长 2 小时），马上返回 `202`，账号状态里 `outposts_busy` 为 `true`，`outposts` 的数字随进度更新，结束后 `outposts_busy` 消失。该账号的设备记录正被读取或清理时返回 `409`；网关退出时清理中止 |
| `GET /admin/logs/export?days=` | 下载运行日志缓冲与最近 `days`（默认 1）天请求日志元数据的 ZIP；不含对话正文 |
| `GET /admin/debug/pprof/` | Go 运行时性能分析（标准库 `net/http/pprof`）：根路径列出各项；`profile?seconds=60` 采集 60 秒 CPU（默认 30 秒），另有 `heap`、`allocs`、`goroutine?debug=2`、`trace?seconds=5` 等，用法同标准库；采集期间多占少量 CPU。例：`curl -H "Authorization: Bearer <admin_api_key>" -o cpu.pprof "http://127.0.0.1:18082/admin/debug/pprof/profile?seconds=60"`，再 `go tool pprof -top cpu.pprof` |
| `POST /admin/logs/clear` | 清空运行日志缓冲 |
| `POST /admin/metrics/reset` | 清零请求计数与延迟统计（`/admin/metrics` 的累计值），账号与 Key 的用量不受影响 |
| `POST /admin/config/key-policy` | 设置或清除一个推理 Key 的限制，或重置其用量（`{"id","action":"set" \| "clear" \| "reset_usage","policy":{...}}`，Key 以控制台 id 指定；**仅管理员会话**） |
| `GET /admin/playground/models` | 控制台 Playground 的模型列表，不消耗推理 Key（**仅管理员会话**） |
| `POST /admin/playground/chat` | 控制台 Playground 发起一轮对话（请求体同 `/v1/chat/completions`，可用 `stream` 和 `reasoning_effort`），不消耗推理 Key；响应头 `X-Request-Id` 可在请求详情里查到这一轮由哪个账号处理（**仅管理员会话**） |
| `GET /admin/requests/media?id=&digest=` | 取回某条请求携带的图片或文件，按正文行里的摘要定位，受 `request_log_content` 约束（**仅管理员会话**） |
| `GET /admin/update/check` | 查询当前版本与最新 Release，以及能否一键更新（**仅管理员会话**） |
| `POST /admin/update/apply` | 安装控制台展示过的 Release（`{"tag"}`，必须仍是最新），随后重启（**仅管理员会话**） |
| `GET /admin/requests/detail?id=` | 查看单个请求的日志元数据：该请求的全部事件行、所用的推理 Key（名称、脱敏后的 Key 和编号；已吊销的只有编号）与所在会话最近 200 轮概览，不含对话正文（只能查本次启动以来最近 4096 个请求，日志过期后查不到） |
| `GET /admin/requests/content?id=` | 查看单个请求记录的对话正文（管理员会话或管理 Key，需开启 `request_log_content`） |
| `GET /admin/requests/search?q=` | 在已记录的对话正文里搜索（管理员会话或管理 Key，需开启 `request_log_content`）：`q`（必填，最长 200 字，不区分大小写的子串）、`scope`（空 / `input` / `reply`）、`since`（Unix 秒，只搜这之后写入的正文）、`limit`（默认 50，最大 200）。返回 `hits`（每处命中：`req`、`sid`、`t`、`role`、`reply`、`message`（在请求里的位置，与 `/requests/detail` 的消息事件一一对应）、`block`、`block_type`、`before` / `match` / `after`、`count`、`detail`）、`scanned_files`、`total_files`、`truncated`（空，或 `hits` / `files` / `bytes` / `timeout`，说明为什么没搜完）、`mode`、`content_days`、`elapsed_ms`。最多同时 2 个搜索，超出返回 `429 search_busy`。每个命中都会登记到请求索引，重启之前的请求也能用 `/requests/detail` 打开 |

---

## 注意事项与许可证

- **凭证安全**：`config.yaml`、数据目录（`data/`，含账号令牌与自动生成的 API Key）、`quick2api.env` 均包含敏感密钥或账号令牌，请务必保持 `0600`（目录 `0700`）权限，切勿提交到公开代码仓库。
- **`/v1` 的访问控制**：
  - **鉴权失败限流**：推理 Key 缺失、错误或已吊销的请求按客户端 IP 计数，同一地址 5 分钟内失败 20 次后，该地址收到 `429` 并带 `Retry-After`，持续 5 分钟；锁定期间该地址的请求在校验 Key 之前就被拒绝，带正确的 Key 也一样。成功的请求不受影响。客户端地址的取法见「反向代理与客户端 IP」：反代没有加入 `trusted_proxies` 时，所有客户端会被当成同一个地址，一个出错的客户端就可能锁住所有人。
  - **占位符 Key**：`api_keys` / `admin_api_keys` 里看起来像占位符的值（含 `replace`、`change-me` / `changeme`、`your-key` / `your_key` / `your-api-key`、`<…>`，或全是 `x` / `*`）会让启动直接报错，控制台保存配置时同样拒绝；短于 16 个字符的 Key 只在启动日志里给出弱 Key 警告。默认的 `api_keys: []` 会在首次启动生成随机 Key。
  - **`/healthz` 的输出量**：匿名的远程调用者只得到 `{"status","service"}`；版本、可用账号数、活跃会话与上游状态只给本机回环直连的调用者、控制台会话和管理 Key，见「HTTP 接口速查」。
- **上游系统提示词说明**：Amazon Quick 服务端会在每次会话中由云端自动注入其内置系统指令与环境定义，因此上游返回的 `prompt_tokens` 基准会高于用户实际发送的消息长度，这是 Amazon Quick 服务端的固有行为，通常会被上游提示词缓存命中（可在控制台或响应 `cached_tokens` 中观察到较高缓存命中率）。
- **网关自己加的提示词都在一个文件里**：`internal/prompts/prompts.go`。每轮都附加的有“客户端展示说明”（约 270 token）和“身份说明”（约 320 token），带工具时再加“工具路由说明”；`tool_choice`、`response_format`、分段发送、占位符和附件说明等只在对应情况下出现。想看或想改措辞，只改这个文件；一个测试会在别处再出现同样的文字时失败。
- **免责声明**：见页首的合规声明。本项目仅供个人学习、协议研究与自用接口适配，请遵守相关服务条款与当地法律法规。

### 许可证与致谢

基于 [MIT License](LICENSE) 开源。

- 本项目基于 [anon0v0/quick2api](https://github.com/anon0v0/quick2api)（MIT）二次开发，保留其原始版权声明。
- 云端会话传输（每会话独立连接 + 虚拟设备工具注册与路由、历史导入、会话复用）的设计与部分实现移植自 [hnewcity/QuickWay](https://github.com/hnewcity/QuickWay)（MIT），其许可证全文见 [NOTICE](NOTICE)。
- Responses 命名空间 / 自由格式工具的扁平化命名与 Claude Code 请求兼容处理参考 QuickWay 的 `src/openai.rs` 与 `src/compat.rs`（MIT）。

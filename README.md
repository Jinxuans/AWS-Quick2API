# quick2api

面向 **Amazon Quick**（AIDP 双向 WebSocket + AWS `sso-oidc` 自动续期）的轻量级、单文件 **OpenAI 兼容 API 网关**。

使用纯 Go 编写，内置零外部依赖的极简 Web 管理控制台（`go:embed` 编译进单个静态二进制），支持按剩余配额智能分配的多账号池、单账号独立出口代理、差异化配额冷却、零停机热重载以及远程 OAuth 回调 URL 登录。

---

## 目录

- [核心特性](#核心特性)
- [支持的模型与推理控制](#支持的模型与推理控制)
- [编译与快速开始](#编译与快速开始)
- [配置说明](#配置说明)
- [账号接入与多账号池管理](#账号接入与多账号池管理)
- [内置 Web 管理控制台](#内置-web-管理控制台)
- [客户端调用示例](#客户端调用示例)
- [生产环境部署指南](#生产环境部署指南)
- [HTTP 接口速查](#http-接口速查)
- [注意事项与许可证](#注意事项与许可证)

---

## 核心特性

- **三种客户端协议**
  - OpenAI Chat Completions（`/v1/chat/completions`）与 OpenAI Responses（`/v1/responses`，Codex 使用）。
  - Anthropic Messages（`/v1/messages` 与 `count_tokens`，Claude Code 使用）。
  - 三者共用同一套原生工具通道与会话复用；流式事件分别按各自协议输出。
- **完整 OpenAI Chat Completions 兼容**
  - 支持非流式与 SSE 流式输出（`stream: true`、`stream_options.include_usage`、`reasoning_content` 思维链增量输出）。
  - 支持视觉多模态输入（`image_url`，兼容 Base64 Data URL 与远程图片）、`stop` 停止词、`response_format`（JSON Mode / JSON Schema）。
  - 工具结果里的图片同样支持（Anthropic `tool_result` 的 `image` 块、Responses `function_call_output` 的 `input_image`、Chat Completions `tool` 消息的 `image_url`）：网关把图片作为附件上传到云端会话，在工具结果里替换为文件路径，由云端 agent 读取，因此不受单帧 64 KB 上限影响。
  - Quick 的附件上传只接受 PNG 和 JPEG；WebP、GIF（取第一帧）、BMP、TIFF 图片由网关转成 PNG 再上传，SVG 等无法解码的格式会报不支持（工具结果里改为一条说明文字）。超过 2500 万像素的图片不转换。
  - **原生工具通道**：工具调用以 Quick 的结构化 `tool_call` 帧回传，不再从模型文本里解析标签；工具名按客户端声明原样回填。每轮预加载工具所在的技能，新建或导入的会话里模型第一次调用工具就能成功，不会先报 `Unknown tool` 再去加载技能（验证记录见 [`docs/preload-skills-experiment.md`](docs/preload-skills-experiment.md)）。Quick 偶尔不把技能装进新建或导入的会话（复用的会话不受影响），这类会话里模型拿不到工具；网关发现后丢弃该会话并换会话重试，失败率、已知缺口和各种补救办法的实测见 [`docs/preload-miss-investigation.md`](docs/preload-miss-investigation.md)。
  - **会话复用**：同一段对话历史命中后复用云端会话，只发送新增一轮；换账号或会话失效后自动通过官方历史导入接口续接。
  - **分支接续代替重新导入**：请求的历史在会话里某条用户文字消息处和会话对不上时（旁路请求如 omp 的回顾、Claude Code 的离开回顾占用过会话，客户端重试或编辑了消息，或用户中途打断了回复），网关对那条消息发 `edit_message`，即桌面端的“编辑 / 重新生成”。Quick 从那里分出分支，之前的历史和提示词缓存都保留，网关在分支上继续，不再新建会话、导入整段历史。客户端中途断开时，网关停止生成但保留会话，等 Quick 结束那一轮（几秒）后，下一条请求从被打断的消息处分支。关闭会话时删除根会话，分支随之一起删除；分支后的会话不进入休眠。分支失败时自动重试，改为导入历史。只能从用户文字消息处分支：最后一条是工具结果的请求仍走导入。请求日志里 `path` 记为 `branch`。
  - **回顾请求走 Quick 原生回顾**：omp 的 `<recap>` 旁路请求和 Claude Code 的离开回顾（`The user stepped away and is coming back. Recap in under 40 words…`）只按客户端发出的固定格式识别，改发 Quick 的 `recap_session`，也就是桌面端用户离开后回来看到的那段回顾。它跟随对话语言，几秒内返回，不在会话上留下问答，所以用户的下一条消息直接复用会话。没有会话持有这段历史时，先导入历史再回顾；Quick 没给出回顾时，按普通一轮在同一会话上回答。请求日志里 `path` 记为 `recap`。
  - **omp 的输入预测（composer prediction）就地应答**：omp 每次回复后会带着整段对话再发一轮“预测用户下一句”的旁路请求。这轮若发给 Quick，会在对话的云端会话上多出一问一答，用户真正的下一轮就对不上会话、只能重新导入整段历史（长对话要一到几分钟，还要重新写入提示词缓存、消耗配额）；omp 约 15 秒后放弃这轮时还会关掉会话。网关识别这种请求，直接回 `NO_PREDICTION`（该提示词允许的“没有把握”回答），不发给 Quick，所以 omp 不再显示输入预测。这条应答带一个很小的非零用量（输入 1、输出 3）：前置网关（new-api 等）收到零用量或没有用量时，会用自己的分词器把整段对话算一遍计费。这类请求不计入控制台的模型与总计统计。请求日志里记为 `side_channel`。
  - **连接名额管理与会话休眠**：按账号统计全部 Quick 连接（拨号中、处理中、空闲），不超过 Quick 每账号 5 条的上限；名额紧张、空闲超时或 Quick 主动断开时，空闲会话关闭连接但保留云端会话（休眠），下一轮用同一设备 ID 接回，只发送新增一轮。全部账号满时请求排队等待，不直接报错。
  - 宽松参数：`temperature` / `top_p` / `top_k` 会被忽略而不是报错，`tool_choice` 与 `response_format` 转为提示指令，`stop` 在本地截断。
  - 自动统计输入、缓存命中（`prompt_tokens_details.cached_tokens`）与输出 Token。
  - **响应里的 `model` 是实际服务的模型**：三种协议都按各自规范，用 Quick 每轮 `turn_usage` 报告的 `served_model_id` 填写响应的 `model`，而不是原样回显请求里的 `quick-smart`。Quick 报的是 Bedrock 模型 ID（如 `us.anthropic.claude-opus-5-5`），返回前去掉跨区域推理前缀（`us.` / `eu.` / `apac.` / `global.` 等）、`anthropic.` 与版本后缀 `-v1:0`，写成 Anthropic 官方 API 的名字（`claude-opus-5-5`），客户端据此识别上下文窗口与价格；非 Anthropic 模型原样返回。非流式响应用本轮的报告；流式响应要在本轮用量到达前就写出 `model`，所以用同一账号、同一档位上一轮报告的模型（Quick 可能在不同账号上用不同模型服务同一档位，例如某账号的 smart 改由 Sonnet 服务，因此不跨账号共用），某账号某档位第一次流式请求仍回显请求的模型名；Responses 流最后的 `response.completed` / `response.incomplete` / `response.failed` 改用本轮报告的模型。请求日志 `turn_end.served_model` 与控制台请求列表、请求详情按 Quick 的原始 ID 记录实际模型；`/v1/models` 与按模型统计仍按请求的模型名。
- **高可靠多账号池与调度**
  - **按剩余配额分配新对话**：后台每隔 `quota_refresh_sec`（默认 10 分钟）查询一次各账号的 `profile/usage`，账号每完成 20 轮也会立即重查；每轮最多查 2 个账号，错开请求。新对话在可用账号中按权重随机选取，权重 = 会话配额剩余比例 × 月度配额剩余比例 × 空闲连接占比，最近连接失败的账号权重按 10 分钟半衰期下调；尚未查到配额的账号按中等权重参与。是加权随机而不是总选最高分，所以同时到达的新对话会分散到几个好账号上，各账号用量逐渐拉平。已有对话仍优先回到原账号以复用云端会话；冷却中、已禁用或达到 `quota_stop_percent` 的账号不参与。
  - 自动后台提前刷新 AWS `sso-oidc` `access_token` 并原子持久化（`0600` 权限）。
  - **每个账号一个文件**：账号存放在 `accounts_dir`（默认 `data/accounts/`）下，每个账号一个 JSON 文件，文件名为 `邮箱__账号ID.json`（没有邮箱时为 `账号ID.json`，邮箱转小写，文件名不允许的字符替换为 `_` 并附加哈希）。任何修改（刷新 Token、切换代理、启用 / 禁用、记录内置技能状态、学到邮箱后改名）只原子重写该账号自己的文件（`0600`），服务端与 `quick2api login` / `import-desktop` / Web 导入同时写入不同账号时互不影响；单个文件损坏或格式不对时跳过并记录日志，不影响其他账号，热重载时保留该文件原来的账号。
  - **差异化冷却策略**：区分瞬时限流 `rate_limited`（1m–15m 指数退避）与配额受限 `usage_blocked`（自动查询 `profile/usage` 接口，精准识别会话配额、月度配额耗尽或试用订阅过期并设置对应冷却时长）。可用 `quota_stop_percent` 在用量达到指定百分比时提前冷却账号。冷却、额度读数和失败计数保存在账号文件的 `runtime` 里，重启后接着用（见「账号文件」）。
  - **429 + `Retry-After`**：没有账号可用（全部冷却、配额耗尽或限流），或请求因上游限流 / 配额受限而失败时返回 `429`，`Retry-After` 为最早一个账号冷却结束的秒数（向上取整，最少 1、最多 3600）；流式响应头已发出（已有输出或心跳）时改为在错误事件消息末尾附加 `(retry after Ns)`。连接数超限排队超时的 `429` 不带该头。
  - **单账号独立出口代理**：支持全局代理及单账号级 `proxy_url` 覆盖（`http` / `https` / `socks5` / `socks5h` / `direct` 强制直连），各账号的 OIDC 刷新、WebSocket 聊天、配额查询与出口探测均严格走各自代理通道。
  - **零停机热重载**：支持 `kill -HUP <pid>` 或 `POST /admin/reload`，重新读取账号目录，平滑应用新增/禁用/删除及代理变更，同时保留运行中更鲜活的 Token 与配额状态。
  - **一键关闭内置技能**：账号卡片的「内置技能」一栏可检查该账号在 Quick 中开启了几个内置技能，并「全部关闭」或「还原」。网关的会话用不到这些技能，而每个开启的技能都会把目录条目加进每一轮的提示词：实测全部关闭后每轮输入少约 1.26 万 token（约 7 万 → 5.7 万），新会话需要写入的缓存少约 35%，客户端工具、图片、历史导入均不受影响。Quick 对每个技能有两处开关（技能本身与 `skill:<id>` 集成项，两者偶尔不同步），网关两处都关，并跳过网关自身注册的 `quick2api` 技能。关掉的项记录在账号文件的 `cloud_skills_restore`，「还原」只重新打开这些项，原本就关着的不动。开关保存在 Quick 账号里，同一账号在 Quick 网页 / 桌面端也会看到技能被关闭，只建议用于网关专用账号；网页「连接器」页的开关是另一套权限策略，网关不改动。
    默认开启 `cloud_skills_auto_disable`，不用逐个点击：网关在后台依次处理每个账号，启动时、新增账号（Web OAuth 登录、JSON 导入、热重载或 SIGHUP 带来的账号，以及重新启用的账号）时各一次，之后每天复查一次，Quick 新增的默认开启技能也会被关掉；已经全关的账号只读取状态、不做任何切换。在控制台点过「还原」的账号记为手动（账号文件的 `cloud_skills_manual`，卡片上显示「手动」），自动关闭不再处理它，再点一次「全部关闭」即恢复自动处理。失败只记日志，等下次复查重试。池里有自己日常在 Quick 网页 / 桌面端使用的账号时，设为 `false` 关闭，改为在卡片上逐个操作。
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
| `quick-fast` | `fast` | `high` | 1,000,000 | 64,000 |
| `quick-balanced` | `balanced` | `high` | 1,000,000 | 64,000 |
| `quick-smart` | `smart` | `max` | 1,000,000 | 64,000 |

三个档位都支持图像、工具调用和思考。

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

## 编译与快速开始

### 环境要求

- Go `1.22` 及以上（编译需要 Go 工具链；编译产物为纯静态单文件，运行时无需任何依赖）。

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
# quick2api v1.2.3 (commit 0123456789ab, go1.22.12 linux/amd64)
```

Release 里的程序会带上标签和提交；自己编译的显示 `dev` 和当前提交（工作区有未提交改动时带 `+dirty`）。要给自己编译的程序写上版本，用链接参数注入：

```bash
go build -trimpath -ldflags="-s -w -X quick2api/internal/buildinfo.Version=v1.2.3 -X quick2api/internal/buildinfo.Commit=$(git rev-parse HEAD)" -o quick2api ./cmd/quick2api
```

同样的版本也会出现在启动日志的第一行和 `quick2api doctor` 的 `runtime.version` 里。

### 下载预编译版本

仓库的 [Releases](https://github.com/Jinxuans/AWS-Quick2API/releases) 页面提供预编译的单文件程序，不需要安装 Go：

| 系统 | 架构 | 文件 |
| :--- | :--- | :--- |
| Linux | amd64 / arm64 | `quick2api_<版本>_linux_<架构>.tar.gz` |
| macOS | amd64（Intel）/ arm64（Apple 芯片） | `quick2api_<版本>_darwin_<架构>.tar.gz` |
| Windows | amd64 / arm64 | `quick2api_<版本>_windows_<架构>.zip` |

压缩包里有程序本身、`config.example.yaml`、`accounts.example.json`、`README.md`、`LICENSE` 和 `NOTICE`。`SHA256SUMS` 是所有压缩包的校验和，下载后可以用 `sha256sum -c SHA256SUMS` 核对。

**发布新版本**：给要发布的提交打一个 `v` 开头的标签并推送，GitHub Actions 会先跑测试，通过后编译上面六个平台，生成校验和，并把它们挂到同名的 Release 上（说明文字由 GitHub 按提交自动生成）：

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
- **一键更新**默认关闭，因为它会运行下载来的程序。在设置里把 `self_update` 设为 `true`（或设环境变量 `QUICK2API_SELF_UPDATE=true`）并保存，保存即生效。
- **只用管理员登录**：两个接口都只接受控制台的登录会话，API Key 一律返回 `403`。

点「一键更新」后依次发生：

1. 从该仓库自己的 Release 下载当前平台的压缩包和 `SHA256SUMS`，核对哈希；
2. 只取压缩包里 `quick2api_<版本>_<系统>_<架构>/quick2api`（Windows 是 `.exe`）这一个路径的文件，写成程序旁边的 `quick2api.new`；
3. 运行 `quick2api.new -version`，必须报出要安装的那个版本才继续（防止注入路径写错的程序混进来）；
4. 把当前程序改名为 `quick2api.prev`，再把新程序改名为 `quick2api`，两步都是改名，出错会自动恢复旧程序；
5. 新的 `/v1/*` 请求先返回 `503 server_restarting`（带 `Retry-After`），已经在处理的请求最多等 60 秒，然后保存会话状态、关闭监听并重启。

重启不会改变进程号：Linux 和 macOS 用原地替换进程映像的方式启动新程序，所以宝塔、systemd、supervisor、Docker 都看不到进程变化，容器不会重启；Windows 会另起新进程再退出旧进程。空闲的云端会话按状态文件接回（见 `session_state_file`），只有重启那一刻还没结束的请求会断开。控制台的登录会话在内存里，重启后需要重新登录；页面会等新版本报出版本号后自动刷新。

旧版本保留为 `quick2api.prev`（Windows 是 `quick2api.prev.exe`），新版本有问题时停掉服务，把它改名回 `quick2api` 即可。每次更新只保留上一个版本。

**宝塔「Go 项目 / Go 网站」**：

- 运行用户对程序所在目录必须可写（要在同一目录里新建、改名文件），目录属于 `root` 而服务以 `www` 运行时，一键更新会提示“没法替换程序文件”，这时用 `chown` 把目录交给运行用户，或者继续手动替换。
- 项目的启动命令要指向程序文件本身（如 `/www/wwwroot/quick2api/quick2api`），不要指向每次更新都变化的路径。
- 更新后面板里的进程号不变，不需要在面板里点重启。

**限制**：

- 新程序能通过 `-version` 自检，但自检过了、真正启动时才出错（比如配置不兼容）时，不会自动回滚：Linux 上它会继续崩溃，需要手动把 `quick2api.prev` 改名回来。启动本身失败（文件无法执行）会自动换回旧版本。
- 仓库固定为 `Jinxuans/AWS-Quick2API`。用自己的 fork 或镜像时，只能通过环境变量 `QUICK2API_UPDATE_REPO`（`owner/name`）和 `QUICK2API_UPDATE_API_URL` 设置，不能在控制台里改：谁能发布 Release，谁就能在所有部署上运行代码，所以这个来源不放进可以在网页上编辑的配置。
- Release 里的 `SHA256SUMS` 与程序来自同一个地方，只能防下载损坏，防不了仓库或账号被盗。需要更强保证时保持 `self_update: false`，手动下载并核对。

### 快速启动

```bash
# 1. 复制示例配置文件
cp config.example.yaml config.yaml

# 数据目录 data/（与 config.yaml 同级）首次启动时自动创建（0700），账号、自动生成的 API Key、Key 限制、
# 会话状态和请求日志都写在这里。可以先启动服务再通过 Web 控制台 OAuth 登录或导入添加账号，
# 也可以照 accounts.example.json 写好单账号文件放进去：
# mkdir -p data/accounts && cp accounts.example.json data/accounts/my-account.json

# 2. 收紧敏感文件权限（Linux/macOS 强烈建议）
chmod 600 config.yaml

# 3. 设置管理控制台密码（用户名固定为 root）并启动
export QUICK2API_ADMIN_PASSWORD="请替换为高强度管理密码"
./quick2api -config config.yaml
```

> **提示**：如果未在环境变量或 `config.yaml` 中设置管理密码，程序启动时会自动生成 20 位随机强密码，并**仅输出到标准错误 `stderr`**（不会进入 Web 日志缓冲区），可在终端或 `journalctl` 中查看。
>
> 同理，未配置 `api_keys`（环境变量与 `config.yaml` 均为空）时，首次启动会生成 `sk-q2a-` 开头的随机 API Key 写入 `data/api_key.txt`（权限 `0600`），Key 本身**仅输出到 `stderr`**；之后每次启动复用该文件，也可直接 `cat data/api_key.txt` 查看。`/v1/*` 永远不会在无 Key 的情况下对外开放。

启动后：
- OpenAI API 地址：`http://127.0.0.1:18082/v1`
- Web 管理控制台：`http://127.0.0.1:18082/admin/`（用户名 `root`）
- 健康检查：`http://127.0.0.1:18082/healthz`

---

## 配置说明

### `config.yaml` 配置项

配置文件为 YAML，可用 `#` 写注释；带逐项说明的完整示例见 [`config.example.yaml`](config.example.yaml)。未写的字段取默认值，未知字段（如拼错的键名）会让启动直接报错。账号文件由程序读写，仍为 JSON。

不带 `-config` 启动时读取工作目录下的 `config.yaml`；该文件不存在则只用默认值与环境变量（启动日志会提示）。显式指定的 `-config` 路径不存在会直接报错。

**数据目录**：网关写的所有文件都在 `data_dir` 里，备份或迁移只需复制这一个目录。`data_dir` 写相对路径时按 `config.yaml` 所在目录解析（没有配置文件时按工作目录），与从哪个目录启动无关；`accounts_dir`、`api_key_file`、`api_key_policy_file`、`session_state_file`、`usage_state_file`、`request_log_dir` 写相对路径时放在 `data_dir` 下，写绝对路径则原样使用。启动日志会打印实际的数据目录。

| 字段 | 类型 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- |
| `listen_addrs` | `string[]` | `["127.0.0.1:18082"]` | 监听地址列表，可同时监听多个网卡/端口（如本机回环 + Docker 网桥）。 |
| `data_dir` | `string` | `"data"` | 数据目录，见上文「数据目录」。不存在时启动自动创建。 |
| `api_keys` | `string[]` | `[]` | 访问 `/v1/*` 的推理 Key 列表（`Authorization: Bearer` 或 `x-api-key`），**不能**调用 `/admin/*`。留空时使用 `api_key_file` 中的 Key（不存在则自动生成）。 |
| `api_key_file` | `string` | `"api_key.txt"` | `api_keys` 为空时读取/生成推理 Key 的文件（在 `data_dir` 下），只能写一个 Key。文件存在但为空或含多个 Key 会拒绝启动，不会被覆盖重建。 |
| `api_key_policy_file` | `string` | `"api_key_policies.json"` | 推理 Key 的限制与用量（在 `data_dir` 下）：可用模型（支持 `*` 通配）、过期时间、每 UTC 日请求数、总 Token 数，在控制台「设置 → 推理 API Key」里编辑。只存 Key 的哈希；文件存在但损坏会拒绝启动。没设限制的 Key 不受限。超限返回 429（过期返回 401，模型不允许返回 403）。 |
| `cors_allowed_origins` | `string[]` | `[]` | 允许跨域调用 `/v1/*` 的浏览器来源（如 `https://app.example.com`）；留空则对任何来源返回 `Access-Control-Allow-Origin: *`。 |
| `admin_api_keys` | `string[]` | `[]` | 脚本调用 `/admin/*` 的管理 Key（`Authorization: Bearer` 或 `x-api-key`），与 `api_keys` 互相独立，不能访问 `/v1/*`。留空则 `/admin/*` 只接受控制台登录会话。 |
| `admin_password` | `string` | `""` | Web 控制台 `root` 管理员密码；更推荐通过环境变量 `QUICK2API_ADMIN_PASSWORD` 注入。 |
| `accounts_dir` | `string` | `"accounts"` | 账号目录（在 `data_dir` 下），每个账号一个 JSON 文件，见下文「账号文件」。不存在时启动自动创建。 |
| `proxy_url` | `string` | `""` | 全局默认出口代理，支持 `http://`、`https://`、`socks5://`、`socks5h://`（必须显式指定端口）；留空直连。 |
| `default_surface` | `string` | `"QUICK_WORK_DESKTOP_WINDOWS"` | 上报给上游的客户端标识。 |
| `user_locale` | `string` | `"en-US"` | 上报给上游的用户语言（BCP 47 标签，如 `zh-CN`）。没有用户亲自输入的消息可参照时（例如最近一条只有工具结果或系统通知），模型按它选择回复语言。 |
| `user_timezone` | `string` | `"UTC"` | 上报给上游的用户时区（IANA 名称，如 `Asia/Shanghai`）。模型据此判断用户当地的日期和时间，例如“今天”“明天”；拼错的时区名会让启动报错。 |
| `delete_session` | `bool` | `true` | 会话关闭（空闲到期、出错、换账号）时是否删除上游临时会话。 |
| `request_timeout_sec` | `int` | `600` | 单次完整请求最大超时秒数，也是一轮 Quick 回复最长可运行的时间；超时返回 504 `request_timeout`。 |
| `stream_idle_timeout_sec` | `int` | `120` | 回复没有任何进展时的空闲超时秒数（设为 `< 0` 关闭）。Quick 的保活帧和其他会话的状态帧不算进展；Quick 自带工具运行期间不计时，由 `request_timeout_sec` 兜底。 |
| `sse_keepalive_sec` | `int` | `15` | 流式等待上游思考期间发送 SSE 心跳注释的间隔秒数（设为 `< 0` 关闭）。 |
| `max_body_mb` | `int` | `64` | 单次 HTTP 请求体最大体积（MB，含 Base64 图片）。 |
| `refresh_lead_sec` | `int` | `600` | Token 过期前多少秒自动触发后台刷新。 |
| `max_concurrent_turns` | `int` | `8` | 全局最大并发上游对话数。 |
| `session_ttl_sec` | `int` | `300` | 空闲云端会话保持连接多久；期间每 25 秒发送心跳保活，到期后关闭连接，可续接的会话转为休眠。客户端中途断开时会立即停止生成并清理。 |
| `max_sessions_per_account` | `int` | `4` | 每个账号池中保留的空闲会话上限；超出时退役价值最低的会话（一次性会话优先），有待回传工具结果的会话不会被退役。 |
| `max_connections_per_account` | `int` | `5` | 每个账号最多同时持有的 Quick 连接数（含拨号中、处理中与空闲）。Quick 限制为 5 且与该账号其他客户端共享；收到连接超限时按网关实际持有数临时下调 2 分钟。 |
| `dormant_ttl_sec` | `int` | `1800` | 休眠会话可被接回的时长。接回前校验云端会话（不存在或消息数不足则改为导入历史）；到期后在该账号的活连接上删除云端会话。设为 `< 0` 关闭休眠。 |
| `warm_spare_sec` | `int` | `300` | 提前拨好备用 Quick 连接，下一次新对话直接使用，省掉拨号（user-info、WebSocket 握手、`connected`、设备注册）；网关离 Quick 越远省得越多（实测新对话首字约快 2.2 秒）。备用连接的账号在拨号时就按新对话的选号规则（剩余额度、健康度、空闲连接）抽定，服务端把下一次新对话直接发往该账号，所以新对话在账号间的分布不变。数量按最近一分钟新对话的到达速率与实测拨号耗时自动决定（覆盖拨一条替补期间预计到达数的两倍，至少 1 条，最近 `warm_spare_sec` 内没有新对话则不保留），每个账号最多一条。未使用的备用连接超过这个秒数后关闭；Quick 自己会在约 8 分钟后断开没有会话的空闲连接（实测约 500 秒），所以设置超过 `420` 没有意义，断开的备用连接会被直接丢弃并重拨。备用连接占用账号的那一个空闲名额（`slotHeadroom`），连接满时先释放它再退役空闲会话，所以不会挤占请求；新对话到达和会话结束时补足。设为 `< 0` 关闭。 |
| `warm_spare_max` | `int` | `0` | 同时持有的备用连接数上限，可热更新；`0` 表示只按到达速率自动决定，`< 0` 无效。调低会立即关闭多出的备用连接（最旧的先关）。 |
| `reply_cache_sec` | `int` | `0` | 重复的简短请求（问候、一行算术探测）直接用内存里的回复应答，不占用 Quick 会话；该值是回复的保留秒数（从上一次由 Quick 确认起算），`0` 或 `< 0` 关闭，建议 `3600`，可热更新。只缓存单条纯文本消息、无工具、无图片、无逐轮指令的请求，且回复须正常结束、不含工具调用；含时间、天气、随机、价格等随时变化内容的请求不缓存。命中前要求至少有一个可用账号（未冷却、未停用、未达 `quota_stop_percent`），否则照常走上游并返回真实错误，不会掩盖故障。键包含模型、思考强度、system、请求文本、`max_tokens`、`stop` 和 `claude_identity`、语言、时区、surface。命中的请求不经过 Quick，不计入备用连接的到达数；之后接着聊的一轮由客户端带完整历史发来，导入新会话。回复按小段流式输出，用量按本地应答的小值上报。 |
| `reply_cache_probe_sec` | `int` | `600` | 缓存的回复距上次确认超过该秒数后，下一个相同请求重新发给 Quick 确认：成功则刷新，失败则丢弃缓存，上游故障最多这么久后会被发现。`0` 用默认值，`< 0` 从不重新确认；设得比下游健康探测的间隔长，则探测仍会定期穿透到 Quick。 |
| `reply_cache_variants` | `int` | `3` | 同一请求保留的不同回复数，命中时轮换，避免同一句话永远相同。`<= 0` 用默认值。 |
| `reply_cache_max_chars` | `int` | `200` | 缓存的请求文本上限（字符），更长的请求不缓存。`<= 0` 用默认值。 |
| `reply_cache_entries` | `int` | `512` | 缓存的请求条数上限，最久未用的先淘汰；纯内存，重启后清空。`<= 0` 用默认值。 |
| `session_state_file` | `string` | `""` | 记录可续接云端会话的状态文件（在 `data_dir` 下，每次会话变化时更新，不含凭据，权限 `0600`）。重启后据此接回空闲会话、只发送新增一轮，接不回的会话（休眠到期、账号已禁用、重启时正在处理请求）则删除。进程被强制结束也能接回，只丢最近约 1 秒的变化。留空时按第一个监听地址命名，如 `data/session_state_127.0.0.1_18082.json`。 |
| `usage_state_file` | `string` | `""` | 控制台用量统计（总量、按模型与账号的统计、近 48 小时曲线、最近 50 条请求）的状态文件（在 `data_dir` 下，约每分钟和退出时更新，不含凭据，权限 `0600`）。重启后据此接着计，「重置统计」会清空它；已删除账号的统计在启动时丢弃。文件读不了（损坏或版本不符）时统计从零开始，并在下次保存时被替换。留空时按第一个监听地址命名，如 `data/usage_state_127.0.0.1_18082.json`。账号的冷却、额度读数和失败计数不在这里，见「账号文件」。 |
| `queue_wait_sec` | `int` | `60` | 所有账号连接都在用时，请求排队等待空闲连接的最长时间（流式请求期间发送心跳）；设为 `< 0` 直接返回 429。 |
| `quota_stop_percent` | `int` | `0` | 会话或月度用量达到该百分比（`0`–`100`）时提前冷却账号，冷却类型与时长同配额耗尽；`0` 关闭（仅在 100% 耗尽时冷却）。依赖后台配额刷新得到的最新用量。 |
| `quota_refresh_sec` | `int` | `600` | 后台重新查询每个账号配额的间隔秒数（最小 `60`），用于按剩余配额分配新对话和 `quota_stop_percent`；账号每完成 20 轮也会提前重查。设为 `< 0` 关闭，此时只在配额耗尽报错时才查询。 |
| `preload_demote_sec` | `int` | `3600` | 首轮没装上客户端工具（`skill_preload_missing`）的会话，对所在账号的不利影响按这个半衰期（秒，最小 `60`）衰减，可热更新。账号分到新对话的权重乘以「首轮没落空的比例」的平方（计入 4 次已确认的先验，所以偶尔一次落空影响很小），最低保留 5%：失败率高的账号会少分到新对话，但仍会被抽到，好转后自动恢复，不需要人工干预。例如 1 次落空约降到 64%，连续 10 次落空约降到 8%。控制台「账号池」每张账号卡的「技能装载」一行显示最近的首轮次数和落空百分比（`/admin/status` 的 `preload` 字段）。设为 `< 0` 关闭。只在网关为新对话选账号时起作用：按前文已匹配到粘性账号的对话不会被挪走，没有前文的新对话（包括它失败后的重试）会重新按权重抽账号。统计只在内存里，重启后清零。 |
| `outpost_cleanup_sec` | `int` | `1800` | 后台定期删除每个账号里已确认无用的设备记录的间隔秒数（最小 `300`），可热更新。只删同时满足以下条件的记录：状态 `OFFLINE` 且超过 1 小时没出现过；名字以 `Quick2API ` 开头，或名字等于自己的 ID 且没有任何能力。名为 `device` 的 Quick 官方客户端、在线的、其他名字的记录一律保留；本网关仍持有的会话（使用中、池里、休眠待接回、备用连接）的设备也不删。每删一条间隔 1 秒，遇限流退避，每个账号每轮最多运行 10 分钟，积压多的账号分几轮清完。设为 `< 0` 关闭。背景见 `docs/preload-miss-investigation.md` 第 16–18 节：设备记录越多，新会话装不上客户端工具的比例越高，但机制没有证实。 |
| `outpost_cleanup_dry_run` | `bool` | `false` | 只在日志里记录每个账号会删除多少条设备记录（`[outposts] ... would remove ...`），不实际删除，可热更新。控制台账号详情里的「立即清理」不受它影响，会真的删除。第一次启用清理时建议先开着它看一轮日志。 |
| `outpost_cleanup_parallel` | `int` | `4` | 同时清理几个账号的设备记录（`1`–`16`），可热更新。删除接口按账号限流，不同账号互不影响，所以账号多时并行能成倍缩短一轮的时间；单个账号仍是每条约 2 秒（调用约 1.2 秒加 1 秒间隔），不会变快。后台定期清理和控制台「清理设备记录」批量操作共用这个值，两者同时运行时各自占用一份。是否真的不互相拖慢取决于 Quick 的限流，若日志里出现 `stopped early: throttled`，把它调小。 |
| `cloud_skills_auto_disable` | `bool` | `true` | 在后台自动关闭所有账号的 Quick 内置技能：启动时、新增或重新启用账号时、之后每天一次；在控制台手动还原过的账号除外。见「一键关闭内置技能」。开关保存在 Quick 账号里，同一账号的网页 / 桌面端也会受影响；池里有自己日常使用的账号时设为 `false`。 |
| `claude_identity` | `bool` | `true` | 每轮提示词里附加一段身份说明：被问到“你是谁 / 哪个模型 / 哪家公司”时回答自己是 Anthropic 的 Claude，并且不提及、不暗示承载对话的平台、其厂商、内置技能，以及账号持有人的姓名、邮箱和账号 ID；客户端 system 里自己设定的角色优先。只影响发给 Quick 的提示词，不改写模型输出，也不改变会话键；仍可能偶尔漏出（`quick-fast` 档遵从度较低），网关自身的错误文案不在此列。`false` 时原样转发客户端的提示词。 |
| `self_update` | `bool` | `false` | 允许在控制台里一键更新：从 GitHub Releases 下载最新稳定版，核对 `SHA256SUMS`，替换程序文件后原地重启，见下文「在控制台更新」。检查新版本不需要这个开关；一键更新会运行下载来的程序，所以默认关闭。 |
| `request_log` | `bool` | `true` | 是否按会话记录请求日志（默认只记元数据，不记对话正文），见下文「请求日志」。 |
| `request_log_dir` | `string` | `"logs"` | 请求日志目录（在 `data_dir` 下）。 |
| `log_retention_days` | `int` | `14` | 会话日志最后一次写入后保留的天数；设为 `< 0` 永久保留。 |
| `request_log_content` | `string` | `"off"` | 是否额外记录对话正文：`off` 不记；`errors` 只记失败请求；`all` 记全部请求。需开启 `request_log`，见下文「对话正文记录」。 |
| `request_log_content_days` | `int` | `3` | 正文文件最后一次写入后保留的天数，到期只删正文、元数据照常保留；设为 `< 0` 与 `log_retention_days` 相同。正文不会比所在会话日志活得更久。 |
| `debug` | `bool` | `false` | 是否输出更详细的调试日志。 |

### 请求日志

每段对话一个 JSONL 文件，类似 Codex / pi 的会话记录。网关看不到客户端的会话边界，因此按历史推断：一轮结束时把「本轮之后的历史」哈希写入索引，下一个请求的历史前缀命中它就写进同一个文件。客户端回退或编辑历史会在同一文件里分叉（`turn_start.parent` 对应上一轮的 `turn_end.key`）；压缩历史（如 `/compact`）后则另起新文件。索引持久化，重启后仍能续接。

```
data/logs/
├── sessions/
│   ├── index.jsonl                               # 历史键 → 会话文件
│   └── 2026/11/23/2026-11-23T02-31-00_s_….jsonl  # 一段对话
└── rejected-2026-11-23.jsonl                     # 未进入对话就被拒绝的请求（Key 错误、请求体错误、未知模型）
```

每行带 `t`（毫秒时间戳）、`type` 与 `req`（请求 ID，同 `X-Request-Id` 响应头），事件依次为 `session` → `turn_start` → `message` → `attempt` / `attempt_end`（每次尝试一对，含账号、会话复用路径 `path` 与未复用原因 `reason`）→ `message`（回复）→ `turn_end`（状态、结束原因 `stop`、会话去向 `close`、延迟、首字时间与上游原始用量）。

**默认只记元数据**：字符数、字节数、工具名与 ID、路由、错误与用量；对话文本、工具参数与工具输出不会落盘。上游错误信息会脱敏并截断。文件权限为 `0600`。回复中途断开（客户端离开或上游出错）时，回复的 `message` 行带 `"partial": true`，记录断开前已输出的部分。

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
- **保留**：独立于元数据，按 `request_log_content_days` 到期删除；关闭正文记录后，之前留下的正文仍会按期清理。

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
- **保留**：与正文一致，按 `request_log_content_days` 到期，没有正文保留期时跟随 `log_retention_days`。一个会话反复重发的附件不会过期。
- **查看**：接口 `GET /admin/requests/media?digest=<sha256>` 同样**只接受已登录的管理员会话**，API Key 返回 `403`。PNG、JPEG、GIF、WebP 在控制台里直接显示；其他文件（PDF、HTML、SVG 等）一律作为下载返回（`application/octet-stream` + `attachment`），并带 `nosniff` 和 `sandbox` 头，调用方发来的页面或矢量图不会以控制台的身份运行。

> 开启后启动日志会打印提醒。团队内部使用时建议告知成员对话会被记录、保留多久以及谁能查看。

### 环境变量覆盖

环境变量优先级高于 `config.yaml` 中对应字段：

| 环境变量 | 对应配置 | 说明 |
| :--- | :--- | :--- |
| `QUICK2API_LISTEN` | `listen_addrs` | 逗号分隔的监听地址，如 `127.0.0.1:18082,172.17.0.1:18082` |
| `QUICK2API_API_KEYS` | `api_keys` | 逗号分隔的推理 API Key 列表 |
| `QUICK2API_ADMIN_API_KEYS` | `admin_api_keys` | 逗号分隔的管理 API Key 列表 |
| `QUICK2API_ADMIN_PASSWORD` | `admin_password` | Web 控制台 `root` 登录密码（推荐使用 `EnvironmentFile` 注入） |
| `QUICK2API_DATA_DIR` | `data_dir` | 数据目录路径（相对路径按工作目录） |
| `QUICK2API_ACCOUNTS_DIR` | `accounts_dir` | 账号目录路径（相对路径在数据目录下） |
| `QUICK2API_PROXY_URL` | `proxy_url` | 全局默认出口代理 |
| `QUICK2API_DEBUG` | `debug` | 设为 `true` 或 `1` 开启调试日志 |
| `QUICK2API_CLOUD_SKILLS_AUTO_DISABLE` | `cloud_skills_auto_disable` | `true` / `1` 开启，`false` / `0` 关闭 |
| `QUICK2API_CLAUDE_IDENTITY` | `claude_identity` | `true` / `1` 开启，`false` / `0` 关闭 |
| `QUICK2API_SELF_UPDATE` | `self_update` | `true` / `1` 开启，`false` / `0` 关闭；设了环境变量，控制台里就不能改这一项 |
| `QUICK2API_REQUEST_LOG` | `request_log` | 设为 `false`/`0` 关闭、`true`/`1` 开启请求日志 |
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

浏览器与网关在同一台机器上时全程自动完成。浏览器在另一台机器上（远程 VPS）时，它会两次停在打不开的本机地址：登录后的 `http://localhost:<port>/callback?...`，以及点「允许」后的 `http://127.0.0.1:<port>/?code=...`。展开弹窗中的「浏览器不在网关这台机器上？」，依次把地址栏里的完整链接粘贴提交即可；第一次提交后控制台会给出授权链接。一次登录 10 分钟内有效，网关无需开放额外端口。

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
curl -X POST http://127.0.0.1:18082/admin/reload \
  -H "Authorization: Bearer sk-replace-with-your-admin-key"
```

### 故障诊断（`quick2api doctor`）

排查登录或上游问题时，可生成一份可直接贴到 issue 的 JSON 诊断报告：

```bash
./quick2api doctor -config config.yaml          # 只读本地配置与账号目录
./quick2api doctor -config config.yaml -online  # 另对每个启用账号发一次只读的 profile/usage 请求
```

报告包含版本与平台、配置摘要（Key 只给数量）、每个账号的端点形状、区域、代理类型、各凭证是否存在及剩余有效期，`-online` 时附上请求状态、延迟与配额百分比。报告不含任何 Token、client_secret、API Key、密码、邮箱或显示名；租户与 issuer 的专属部分会截短，上游错误信息会脱敏并截断。`doctor` 不刷新 Token，也不写任何文件；Token 已过期的账号会标注跳过。

---

## 内置 Web 管理控制台

访问 `http://<host>:18082/admin/`（或反向代理后的 `https://quick.example.com/admin/`），使用用户名 `root` 与配置的管理密码登录：

- **概览**：账号池状态条（每个状态一段，宽度即真实数量，点击直接跳到该状态的账号列表）、池提醒（可用账号偏低、月度配额批量耗尽、需要重新登录、刷新令牌即将到期、上游异常）、池内月度配额与下次重置时间、累计请求/Token/缓存命中/平均延迟、24 小时流量图（请求/Token 双视图）、模型分布及最近请求（仅记录元数据，点击一行查看处理过程）。
- **账号池**：为几百个账号设计，不再是一账号一张卡片。
  - 状态条 + 图例按状态筛选；搜索（邮箱、名称、ID、代理、错误）、区域筛选、按状态/配额用量/冷却剩余/Token 剩余/技能装载落空率排序；服务端分页（25/50/100/200 条），列表只带摘要，轮询开销与账号总数无关。
  - 勾选本页或「选择全部 N 个匹配账号」后做批量操作：启用、禁用、清除冷却、设置代理、刷新配额、清理设备记录、删除；每个操作先写明作用范围（例如「全部 292 个匹配账号（当前筛选：月度配额用尽）」）再执行，删除必须带筛选条件。
  - 点击一行打开详情抽屉：月度/会话配额与重置时间、冷却与最近错误、令牌有效期、出口代理与一键探测、技能装载落空率、内置技能（检查/全部关闭/还原）、设备记录（读取、立即清理，清理在后台进行，数字随进度更新）、统计以来的用量。
  - 在线 **OAuth 回调登录 / JSON 导入**、**热重载账号**，以及按当前筛选 **导出 CSV / JSON**（不含任何令牌，CSV 单元格做了公式注入防护）。
- **请求记录**：最新 50 条请求（重启后保留，重置统计后清空），可按模型、状态筛选，也可搜请求 ID、账号、会话；点击一行打开请求详情抽屉（处理过程、记录下来的对话正文、所在会话的全部请求），点击会话标签只看该会话。
  - **搜索对话内容**：在已记录的对话正文里搜索（不区分大小写、按字面匹配，不搜系统提示词），可限定只搜输入或只搜回复，以及最近 1 小时 / 24 小时 / 3 天 / 7 天。结果给出命中处前后的文字，点击后打开对应请求并定位到那条消息，正文里的匹配处会标出。需要 `request_log_content` 为 `errors`（只能搜到失败请求）或 `all`，只能搜到仍在保留期内的正文（`request_log_content_days`，默认 3 天）。一次搜索最多返回 200 处（默认 50）、最多扫 2000 个会话文件和 512 MB、8 秒超时；碰到任何一个上限，结果会明确说明搜到了哪里。
- **用量统计**：按模型汇总、按账号分摊及最新 50 条请求明细（支持按模型与状态筛选、支持重置统计；统计保存在 `usage_state_file`，重启后接着计）。请求详情在右侧抽屉打开，链接形如 `#/?req=<请求 ID>`，可以分享给同一台控制台的其他管理员。页面顶部可以切到三个视图：**总览**——累计、按模型、按账号（和以前一样）；**账号 × 模型**——展开一个账号看它用过的每个模型的请求数、输入/输出 Token、缓存读和命中率、成本、首字延迟、平均输出耗时和输出总时长（账号抽屉里也有同样的一块），可按输出总时长、成本、Token 等排序；**配额对照**——Quick 的配额按模型工作的时间计量时，已用量的增长应该和输出耗时成正比，这里把每个账号两次配额读数之间的增长和期间的耗时放在一起，看哪一项（输出耗时、总耗时、Token）在账号之间最一致，并标出配额涨了但没有请求经过本网关的用量。按模型的记录从这个功能上线后的第一个请求开始，更早的请求只有账号合计，展开账号能看到「升级前的累计」一行，Token 和请求数都在，只是没有模型、成本和耗时拆分；配额对照要每个账号至少 3 个窗口才参与比较，数据积累得越久越有参考价值。
- **运行日志**：内存环形缓冲（最近 1000 条），支持按级别（`INFO`/`WARN`/`ERROR`）、模块标签与关键字实时过滤、暂停跟踪与一键复制；所有日志在入缓冲前自动对 `Bearer`、`aoa_`/`aor_` Token 及代理账密进行脱敏。
- **设置**：在线编辑 `config.yaml`。保存时先按启动时的规则校验，不通过则不写盘；通过后只改写修改过的那几行（注释、空行和顺序保留），然后生效。每项标出生效方式：
  - **保存即生效**：大多数配置项，包括超时、会话与连接上限、休眠时长、配额、全局代理（使用全局代理的账号断开旧连接后改走新代理）、`debug`、`max_concurrent_turns`、日志保留天数、`request_log_content`（开启时二次确认并写一条 WARN 日志）。
  - **新会话生效**：`user_locale`、`user_timezone`、`default_surface`，已在池中的云端会话不受影响。
  - **重启后生效**：`listen_addrs`、`data_dir`、`accounts_dir`、`api_key_file`、`api_key_policy_file`、`request_log`、`request_log_dir`、`session_state_file`、`usage_state_file`；保存后标记「待重启」，进程继续用原值。
  - 被 `QUICK2API_*` 环境变量覆盖的项锁定并注明变量名；改文件不会生效。
  - 推理 Key 与管理 Key 只显示打码形式，可「生成新 Key」（完整 Key 只显示一次）和「吊销」（立即失效，最后一个推理 Key 不能吊销）；修改管理员密码需输入当前密码，改后其他控制台会话退出。Key 与密码只能通过登录会话修改，管理 API Key 不行。
  - 读取时带回文件哈希；期间文件被手工改过则拒绝保存（`409`），界面重新载入后再改。手工改过文件后可点「从文件重新加载」应用（Windows 没有 SIGHUP）。

**安全机制**：
- 登录成功后下发 `HttpOnly; SameSite=Strict; Path=/admin/` 会话 Cookie（HTTPS 下自动启用 `Secure`），支持默认 24 小时或勾选 14 天保持登录。
- 同一 IP 连续 8 次登录失败触发 5 分钟 `429` 锁定；基于 Cookie 的写操作强制校验 `X-Requested-With: quick2api-ui` 请求头防范 CSRF；`/admin/*` 严禁通配 CORS 且固定返回 `Cache-Control: no-store`。
- 自动化脚本需使用 `admin_api_keys` 中的管理 Key（`Authorization: Bearer <admin_api_key>`）调用 `/admin/*`；`api_keys` 中的推理 Key 一律返回 `401`。未配置 `admin_api_keys` 时只能通过控制台登录管理。

---

## 客户端调用示例

### `curl` 流式调用（含思考过程）

```bash
curl -N http://127.0.0.1:18082/v1/chat/completions \
  -H "Authorization: Bearer sk-replace-with-your-key" \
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
from openai import OpenAI

client = OpenAI(
    base_url="https://quick.example.com/v1",
    api_key="sk-replace-with-your-key",
)

resp = client.chat.completions.create(
    model="quick-balanced",
    reasoning_effort="medium",
    messages=[{"role": "user", "content": "Hello!"}],
)
print(resp.choices[0].message.content)
```

### 作为上游接入聚合网关（如 CLIProxyAPI / One API / New API）

- **渠道类型**：OpenAI Compatible
- **Base URL**：`http://127.0.0.1:18082/v1`（若聚合网关运行在 Docker 容器内，可在 `listen_addrs` 中增加 Docker 网桥地址如 `172.17.0.1:18082` 或直接填公网 HTTPS 地址）
- **API Key**：与 `config.yaml` 中 `api_keys` 保持一致
- **模型列表**：可直接拉取 `/v1/models`，或按需映射 `quick-haiku-5.5`、`quick-sonnet-5.5`、`quick-opus-5.5-thinking`、`quick-opus-5.5-max`

> 响应里的 `model` 是上游实际模型（如 `us.anthropic.claude-opus-5-5`），不是请求的 `quick-opus-5.5`。若聚合网关按响应的 `model` 计费或做模型映射，需要为这些名字配置对应规则，或改用请求的模型名计费。

---

## 生产环境部署指南

推荐架构：**`quick2api` 仅监听本机回环 `127.0.0.1:18082` + `systemd` 守护进程 + `Nginx` TLS 反向代理**。

### 1. 准备目录与文件权限

```bash
sudo mkdir -p /opt/quick2api
sudo cp quick2api-linux-amd64 /opt/quick2api/quick2api
sudo chmod 0755 /opt/quick2api/quick2api

# 放置 config.yaml 并建立账号目录（之后通过控制台登录或导入添加账号）
sudo cp config.example.yaml /opt/quick2api/config.yaml
sudo install -d -m 0700 /opt/quick2api/accounts

# 使用独立环境文件存放管理密码，避免明文写入 systemd unit 或 config.yaml
cat <<'EOF' | sudo tee /opt/quick2api/quick2api.env >/dev/null
QUICK2API_ADMIN_PASSWORD=请替换为高强度随机密码
EOF

# 严格收紧凭证文件权限
sudo chown -R root:root /opt/quick2api/{config.yaml,accounts,quick2api.env}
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

    # 允许上传较大的多模态图片请求（与 config.yaml max_body_mb 对应）
    client_max_body_size 64m;

    # 通用代理头（确保后端识别 HTTPS 以自动下发 Secure Cookie）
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
        proxy_read_timeout 600s;
        proxy_send_timeout 600s;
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
> 1. `/v1/` 路由必须配置 `proxy_buffering off;` 和足够长的 `proxy_read_timeout`（如 `600s`），否则深度思考（`thinking` / `max`）长耗时流式响应容易被代理提前掐断或整块缓冲。
> 2. 务必透传 `X-Forwarded-Proto $scheme`，`quick2api` 在检测到本机反代透传 HTTPS 时会自动为管理员会话 Cookie 启用 `Secure` 标记。

---

## HTTP 接口速查

### 公开 / 兼容接口

| 方法与路径 | 鉴权 | 说明 |
| :--- | :--- | :--- |
| `GET /healthz` | 无 | 返回服务状态、可用账号数、活跃连接数与复用中的云端会话数 |
| `GET /v1/models` | `Bearer <api_key>` | 返回可用模型列表 |
| `GET /v1/models/{id}` | `Bearer <api_key>` | 查询单个模型信息 |
| `POST /v1/chat/completions` | `Bearer <api_key>` | OpenAI Chat Completions（流式/非流式） |
| `POST /v1/messages` | `Bearer <api_key>` 或 `x-api-key` | Anthropic Messages（流式/非流式，Claude Code 可用） |
| `POST /v1/messages/count_tokens` | 同上 | 保守的 token 估算（响应头 `x-quick2api-token-count: estimated`） |
| `POST /v1/responses` | `Bearer <api_key>` | OpenAI Responses（流式/非流式，Codex 可用） |

三个对话接口共用同一条会话通道：工具调用是 Quick 的结构化 `tool_call`，历史前缀命中后复用同一个云端会话。

未命中时历史导入新的云端会话。Quick 的历史只能表示「助手先文本后工具调用、下一条用户消息先给出全部工具结果再写文本」的形状：有 `tool_use` 却缺对应 `tool_result`、同一轮助手消息在 `tool_use` 之后还有文本、用户文本插在工具结果之前、工具结果含文本和图片以外的块、同一轮重复的 `tool_use` ID，都会直接返回 400（`invalid_request`）而不是改写历史，也不会换账号重试。思考块（含签名 / `redacted_thinking`）照常丢弃；历史中的图片无法回放，纯图片的用户消息以占位文本导入。

### 客户端接入

**Claude Code**（`~/.claude/settings.json` 或环境变量）：

```json
{
  "env": {
    "ANTHROPIC_BASE_URL": "http://127.0.0.1:18082",
    "ANTHROPIC_AUTH_TOKEN": "sk-your-key",
    "ANTHROPIC_DEFAULT_SONNET_MODEL": "quick-sonnet-5.5",
    "ANTHROPIC_DEFAULT_OPUS_MODEL": "quick-opus-5.5",
    "ANTHROPIC_DEFAULT_HAIKU_MODEL": "quick-haiku-5.5"
  }
}
```

Claude Code 的默认模型名（`claude-*-sonnet-*` 等）也会按家族映射到 `balanced` / `smart` / `fast`，不配置模型别名也能用。

Claude Code 新版本的兼容处理：对话中的 `role: "system"` 消息会以 `<system-reminder>` 文本并入相邻的 user 轮（位于 `tool_result` 之后），不改动系统提示词以保持会话复用；带 `clear_at: "next_user_message"` 且之后已有 user 轮的会被丢弃，剩余运行预算（`<total_tokens>…`）提示被忽略，`tool_addition` 声明的工具会追加注册。`cache_control`、`context_management`、`mcp_servers`、`container` 等第一方字段被忽略；纯文本 `document` 转为正文，PDF 等无法读取的文档保留占位提示；`thinking` / `redacted_thinking` 与服务端工具块（`server_tool_use`、`web_search_tool_result` 等）不回放。

**Codex**（`~/.codex/config.toml`）：

```toml
model_provider = "quick2api"
model = "quick-opus-5.5"

[model_providers.quick2api]
name = "Quick2API"
base_url = "http://127.0.0.1:18082/v1"
wire_api = "responses"
env_key = "QUICK2API_API_KEY"
```

启动 Codex 前设置 `QUICK2API_API_KEY` 为 `api_keys` 中的值（未配置时为 `api_key.txt` 中自动生成的 Key）。`previous_response_id` / `conversation` / `prompt` 这类依赖服务端状态的字段会返回 400，Codex 默认发送完整输入，不受影响。

Codex 的工具会按 Quick 能接受的形式展开后注册：`namespace` 工具（如 MCP 服务器）中的每个子工具扁平化为 `<namespace>__<name>`（命名空间以 `_` 结尾时直接拼接；含非法字符或超过 64 字符的名字会替换字符并追加哈希后缀），模型发起的调用会还原为原始的 `name` + `namespace` 与 `function_call` / `custom_tool_call` 类型；`custom`（自由格式）工具改为单个 `input` 字符串参数，其 `format` 中的语法（如 lark grammar）会写入工具描述供模型遵循。`web_search`、`file_search` 等托管工具由 OpenAI 服务端执行，会被直接忽略；扁平化后名字冲突、嵌套命名空间返回 400。

### Web 控制台与管理接口

以下 `/admin/*` 接口支持 **管理员会话 Cookie（非 GET 需附带 `X-Requested-With: quick2api-ui`）** 或 **`Authorization: Bearer <admin_api_key>`**（`x-api-key` 亦可，Key 来自 `admin_api_keys`）。`api_keys` 中的推理 Key 不能调用这些接口：旧版本允许，升级后脚本需改用 `admin_api_keys`。

| 方法与路径 | 说明 |
| :--- | :--- |
| `GET /`、`GET /admin`、`GET /admin/` | Web 管理控制台入口 |
| `POST /admin/auth/login` | 管理员登录（`{"username":"root","password":"...","remember":false}`） |
| `POST /admin/auth/logout` | 退出登录并吊销当前会话 |
| `GET /admin/auth/me` | 查询当前登录状态 |
| `GET /admin/status` | 获取账号池实时状态与配额快照（附加 `?usage=1` 立即向远端拉取最新配额） |
| `GET /admin/info` | 控制台用的常量：版本、提交、`request_log`、`request_log_content`、`request_log_content_days`、是否管理员会话；不含账号列表，几乎没有开销 |
| `GET /admin/accounts` | 账号列表，服务端筛选/排序/分页：`q`（邮箱、名称、ID、代理、区域、错误的子串）、`state`（逗号分隔：`available` `rate_limited` `session_quota` `monthly_quota` `subscription_expired` `auth` `disabled`）、`region`、`sort`（`email` `state` `monthly_percent` `session_percent` `cooldown` `access_expires` `preload_miss`）、`order`、`page`、`page_size`（默认 50，最大 500）。每项带派生的 `state`，不含租户、内置技能、设备记录（用 `/detail` 取）；同时返回全池 `summary` |
| `GET /admin/accounts/detail?id=` | 单个账号的完整状态，含租户、内置技能、设备记录 |
| `GET /admin/accounts/summary` | 全池摘要：各状态数量、配额合计、区域分布、下次配额重置时间、刷新令牌即将到期数、提醒列表（`pool_empty` `pool_low` `quota_exhausted` `auth_attention` `subscription_expired` `refresh_expiring` `preload_misses` `upstream_degraded`），以及活跃连接/会话与上游健康；轮询用它代替 `/admin/status` |
| `POST /admin/accounts/bulk` | 批量操作（`{"action":"enable" \| "disable" \| "delete" \| "reset-cooldown" \| "set-proxy" \| "refresh-usage" \| "clean-outposts","ids":[…]}` 或 `"filter":{"q","state","region"}`，二选一；`set-proxy` 另带 `proxy_url`）。一次最多 1000 个 id；`delete` 按筛选时筛选不能为空；`refresh-usage` 一次最多 100 个。`clean-outposts` 在后台清理这些账号的设备记录，规则与后台定期清理相同，同时清理几个账号由 `outpost_cleanup_parallel` 决定；马上返回 `202`，`succeeded` 是已排队的账号数，`skipped` 是跳过的（`busy` 正在读取或清理、`unusable` 不存在、已禁用或需重新登录），进度看账号状态里的 `outposts_busy` 和 `/admin/accounts/summary` 的 `outposts_busy`（正在读取或清理的账号数）。部分失败也返回 200，失败项在 `failed`（最多 50 条，总数见 `failed_total`） |
| `GET /admin/accounts/export` | 按与列表相同的筛选导出账号清单：`format=csv`（默认，带 UTF-8 BOM）或 `json`；不含令牌与密钥 |
| `GET /admin/metrics` / `POST /admin/metrics/reset` | 查询或重置 24h 趋势、模型与账号用量统计（重启后保留，见 `usage_state_file`） |
| `GET /admin/usage/accounts` | 每个账号用了哪些模型，以及各自的请求、输入/输出/缓存 Token、缓存命中率、成本、流式和带工具请求数、耗时；参数 `q`（邮箱、名称或 ID 的一部分）、`account_id`（精确一个）、`sort`（`output_ms` 默认、`requests`、`tokens`、`cost`、`errors`、`avg_output_ms`、`avg_latency_ms`）、`limit`（默认 50，最多 500）。耗时分首字延迟（请求到第一个字）和输出耗时（第一个字到回复结束），没有产出的请求只计入总耗时。每个账号最多保留 64 个模型名，超出的并入 `(other)`。按模型记录上线前的请求只有账号合计，作为 `legacy: true` 的一行（`(pre-breakdown)`）列在模型里，没有成本和耗时拆分，所以账号合计与 `GET /admin/metrics` 的 `by_account` 一致 |
| `GET /admin/usage/reconcile` | 把账号每次拉到的配额读数和期间的请求对照：已用量涨了多少、这段时间里请求的输出耗时、总耗时和 Token 是多少。参数 `q`、`account_id`、`limit` 只缩小账号列表，汇总与按模型的行始终覆盖全部账号；`sort`：`units` 默认、`ratio`、`windows`、`outside` |
| `GET /admin/logs` / `POST /admin/logs/clear` | 查询（支持 `since`/`level`/`tag`/`q`/`limit`）或清空脱敏运行日志 |
| `POST /admin/reload` | 零停机热重载账号目录；返回中的 `skipped` 列出无法读取的文件及原因 |
| `GET /admin/config` | 读取 `config.yaml` 各项的当前值、生效方式、环境变量锁定与文件哈希；API Key 只返回打码形式，不返回管理员密码 |
| `PUT /admin/config` | 修改配置项（`{"hash","values":{"key":value}}`）：校验、只改写对应行、生效；返回 `applied`（已生效）与 `restart`（重启后生效）；文件在读取后被改过返回 `409` |
| `POST /admin/config/reload` | 按磁盘上的 `config.yaml` 重新应用配置（手工编辑后使用），返回同上 |
| `POST /admin/config/keys` | 生成或吊销推理 / 管理 Key（`{"hash","kind":"api_keys" \| "admin_api_keys","action":"create" \| "revoke","id"}`）；新 Key 只在本次响应中返回（**仅管理员会话**） |
| `POST /admin/config/password` | 修改管理员密码（`{"hash","current","new"}`，新密码至少 12 个字符），其他控制台会话退出（**仅管理员会话**） |
| `POST /admin/oauth/login` | 发起一次登录（`{"id","proxy_url"}`，均可选），返回 `login_id` 与 `quick.aws.com` 登录链接 `url`；默认作用域 `quicksight:read_write` |
| `GET /admin/oauth/login?login_id=` | 查询登录进度：`phase` 为 `login` / `authorize` / `saving` / `done` / `failed`，`authorize` 阶段附 `authorize_url`，`done` 时附入库的账号、`added` 与初始配额结果 |
| `POST /admin/oauth/paste` | 浏览器不在网关机器上时提交它停住的本机地址（`{"login_id","url"}`），返回同上 |
| `POST /admin/oauth/cancel` | 取消一次登录（`{"login_id"}`） |
| `POST /admin/accounts/import` | 导入账号（`{"payload": ..., "files":[{"name","payload"}], "proxy_url": "..."}`）：`payload` 为粘贴的 JSON，`files` 为选择的文件，每项可以是单账号对象、数组或 `{"accounts":[...]}`；出错时指出具体文件 |
| `POST /admin/accounts/proxy` | 修改单账号出口代理（`{"id","proxy_url"}`）并立即断开旧连接 |
| `POST /admin/accounts/probe-proxy` | 经指定账号出口探测公网 IP 与延迟（`{"id"}`） |
| `POST /admin/accounts/toggle` | 启用或禁用指定账号（`{"id","disabled"}`） |
| `POST /admin/accounts/delete` | 永久删除指定账号（`{"id"}`）并原子持久化 |
| `POST /admin/accounts/reset-cooldown` | 清除单个账号（`{"id"}`）或全部账号（`{}`）的冷却状态 |
| `POST /admin/accounts/cloud-skills` | 检查、全部关闭或还原账号的 Quick 内置技能（`{"id","action":"check" \| "disable" \| "restore"}`）；关闭约需 1 分钟，同一账号同时只运行一个操作 |
| `POST /admin/accounts/outposts` | 只读：读取账号在 Quick 里的全部设备记录并按类型计数（`{"id"}`），结果放进账号状态的 `outposts` 字段，控制台「账号池」的「设备记录」一行用它；不删除任何记录，同一账号同时只运行一个读取或清理，记录多时约需 1 分钟 |
| `POST /admin/accounts/outposts/clean` | 立即清理单个账号（`{"id"}`）里已确认无用的设备记录，规则与后台定期清理相同（离线超过 1 小时的网关设备和空记录；官方客户端、在线的、其他名字的、本网关仍持有的一律保留）。清理在后台进行（每条约 1 秒，最长 2 小时），马上返回 `202`，账号状态里 `outposts_busy` 为 `true`，`outposts` 的数字随进度更新，结束后 `outposts_busy` 消失。即使 `outpost_cleanup_dry_run` 开着也会真的删除，因为这是管理员明确点的。该账号的设备记录正被读取或清理时返回 `409`；网关退出时清理中止 |
| `GET /admin/requests/detail?id=` | 查看单个请求的日志元数据：该请求的全部事件行与所在会话最近 200 轮概览，不含对话正文（需开启 `request_log`；只能查本次启动以来最近 4096 个请求，日志过期后查不到） |
| `GET /admin/requests/content?id=` | 查看单个请求记录的对话正文（管理员会话或管理 Key，需开启 `request_log_content`） |
| `GET /admin/requests/search?q=` | 在已记录的对话正文里搜索（管理员会话或管理 Key，需开启 `request_log_content`）：`q`（必填，最长 200 字，不区分大小写的子串）、`scope`（空 / `input` / `reply`）、`since`（Unix 秒，只搜这之后写入的正文）、`limit`（默认 50，最大 200）。返回 `hits`（每处命中：`req`、`sid`、`t`、`role`、`reply`、`message`（在请求里的位置，与 `/requests/detail` 的消息事件一一对应）、`block`、`block_type`、`before` / `match` / `after`、`count`、`detail`）、`scanned_files`、`total_files`、`truncated`（空，或 `hits` / `files` / `bytes` / `timeout`，说明为什么没搜完）、`mode`、`content_days`、`elapsed_ms`。最多同时 2 个搜索，超出返回 `429 search_busy`。每个命中都会登记到请求索引，重启之前的请求也能用 `/requests/detail` 打开 |

---

## 注意事项与许可证

- **凭证安全**：`config.yaml`、数据目录（`data/`，含账号令牌与自动生成的 API Key）、`quick2api.env` 均包含敏感密钥或账号令牌，请务必保持 `0600`（目录 `0700`）权限，切勿提交到公开代码仓库。
- **上游系统提示词说明**：Amazon Quick 服务端会在每次会话中由云端自动注入其内置系统指令与环境定义，因此上游返回的 `prompt_tokens` 基准会高于用户实际发送的消息长度，这是 Amazon Quick 服务端的固有行为，通常会被上游提示词缓存命中（可在控制台或响应 `cached_tokens` 中观察到较高缓存命中率）。
- **网关自己加的提示词都在一个文件里**：`internal/prompts/prompts.go`。每轮都附加的有“客户端展示说明”（约 270 token）和“身份说明”（约 320 token，`claude_identity` 开启时），带工具时再加“工具路由说明”；`tool_choice`、`response_format`、分段发送、占位符和附件说明等只在对应情况下出现。想看或想改措辞，只改这个文件；一个测试会在别处再出现同样的文字时失败。
- **免责声明**：本项目仅供个人学习、协议研究与自用接口适配，请遵守相关服务条款与当地法律法规。

### 许可证与致谢

基于 [MIT License](LICENSE) 开源。

- 本项目基于 [anon0v0/quick2api](https://github.com/anon0v0/quick2api)（MIT）二次开发，保留其原始版权声明。
- 云端会话传输（每会话独立连接 + 虚拟设备工具注册与路由、历史导入、会话复用）的设计与部分实现移植自 [hnewcity/QuickWay](https://github.com/hnewcity/QuickWay)（MIT），其许可证全文见 [NOTICE](NOTICE)。
- Responses 命名空间 / 自由格式工具的扁平化命名与 Claude Code 请求兼容处理参考 QuickWay 的 `src/openai.rs` 与 `src/compat.rs`（MIT）。

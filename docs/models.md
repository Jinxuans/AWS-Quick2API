# 核心特性与模型

核心特性的完整说明，以及可用的模型 ID、推理强度控制与模型名映射。　[← 返回 README](../README.md) · [文档索引](README.md)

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
  - **原生工具通道**：工具调用以 Quick 的结构化 `tool_call` 帧回传，不再从模型文本里解析标签；工具名按客户端声明原样回填。每轮预加载工具所在的技能，新建或导入的会话里模型第一次调用工具就能成功，不会先报 `Unknown tool` 再去加载技能（验证记录见 [`preload-skills-experiment.md`](internal/preload-skills-experiment.md)）。Quick 偶尔不把技能装进新建或导入的会话（复用的会话不受影响），这类会话里模型拿不到工具；网关发现后丢弃该会话并换会话重试，失败率、已知缺口和各种补救办法的实测见 [`docs/preload-miss-investigation.md`](internal/preload-miss-investigation.md)。会话偶尔只用几句话回答“看不到客户端工具”（软拒绝，复用的会话也会）：带客户端工具的请求在还能重试时，网关先扣住回复开头（第一句或前 160 个字符），开头不像拒绝就照常输出、之后不再扣留；像拒绝则扣到回复结束（最多 600 个字符）。确认是拒绝、没有工具调用、客户端也还没收到任何内容（含思考过程）时，网关丢弃该会话，换一个账号（只有一个账号时换新会话）导入历史重试一次，重试的回复原样返回；请求日志记一条 `soft_refusal` 诊断，带命中的规则。匹配规则移植自 aws-quick2api。
  - **并行工具调用一次回齐**：模型一步里并行调用多个工具时，Quick 在模型写每个调用时先发 `tool_start` / `tool_arguments`，约 2 秒后再把这些调用逐条下发（实测相邻两条相隔 9–420 毫秒）。网关数出这一步宣布了几个调用，等全部到齐再结束这次响应，客户端可以并发执行（Claude Code 会并发跑只读工具）；以前每次响应只带第一个调用，其余的要等客户端交回上一个结果才一个个发出。宣布了却迟迟没下发的调用，最后一个到达 3 秒后不再等，按原来的方式随下一次请求发出。客户端声明不要并行调用时（OpenAI 的 `parallel_tool_calls: false`、Anthropic 的 `tool_choice.disable_parallel_tool_use: true`），照旧每次响应只带一个调用，其余的随之后的请求逐个发出。
  - **会话复用**：同一段对话历史命中后复用云端会话，只发送新增一轮；换账号或会话失效后自动通过官方历史导入接口续接。
  - **分支接续代替重新导入**：请求的历史在会话里某条用户文字消息处和会话对不上时（客户端的旁路请求（如回顾、输入预测）占用过会话，客户端重试或编辑了消息，或用户中途打断了回复），网关对那条消息发 `edit_message`，即桌面端的“编辑 / 重新生成”。Quick 从那里分出分支，之前的历史和提示词缓存都保留，网关在分支上继续，不再新建会话、导入整段历史。客户端中途断开时，网关停止生成但保留会话，等 Quick 结束那一轮（几秒）后，下一条请求从被打断的消息处分支。关闭会话时删除根会话，分支随之一起删除；分支后的会话不进入休眠。分支失败时自动重试，改为导入历史。只能从用户文字消息处分支：最后一条是工具结果的请求仍走导入。请求日志里 `path` 记为 `branch`。
  - **回顾请求走 Quick 原生回顾**：客户端发出的回顾旁路请求——omp 的 `<recap>` 和 Claude Code 的离开回顾（`The user stepped away and is coming back. Recap in under 40 words…`）只按客户端发出的固定格式识别，改发 Quick 的 `recap_session`，也就是桌面端用户离开后回来看到的那段回顾。它跟随对话语言，几秒内返回，不在会话上留下问答，所以用户的下一条消息直接复用会话。没有会话持有这段历史时，先导入历史再回顾；Quick 没给出回顾时，按普通一轮在同一会话上回答。请求日志里 `path` 记为 `recap`。
  - **输入预测旁路请求就地应答**：部分客户端（如 omp）每次回复后会带着整段对话再发一轮“预测用户下一句”的旁路请求（composer prediction）。这轮若发给 Quick，会在对话的云端会话上多出一问一答，用户真正的下一轮就对不上会话、只能重新导入整段历史（长对话要一到几分钟，还要重新写入提示词缓存、消耗配额）；omp 约 15 秒后放弃这轮时还会关掉会话。网关识别这种请求，直接回 `NO_PREDICTION`（该提示词允许的“没有把握”回答），不发给 Quick，所以 omp 不再显示输入预测。这条应答带一个很小的非零用量（输入 1、输出 3）：前置网关（new-api 等）收到零用量或没有用量时，会用自己的分词器把整段对话算一遍计费。这类请求不计入控制台的模型与总计统计。请求日志里记为 `side_channel`。
  - **连接名额管理与会话休眠**：按账号统计全部 Quick 连接（拨号中、处理中、空闲），不超过 Quick 每账号 5 条的上限；名额紧张、空闲超时或 Quick 主动断开时，空闲会话关闭连接但保留云端会话（休眠），下一轮用同一设备 ID 接回，只发送新增一轮。全部账号满时请求排队等待，不直接报错；排队的请求按到达顺序拿空出来的连接，后到的请求不会插队。拨号先占连接名额再调 REST 接口，账号满时不浪费 user-info 请求；user-info 的结果按账号和令牌缓存，令牌刷新或鉴权失败后重新获取。
  - 宽松参数：`temperature` / `top_p` / `top_k` 会被忽略而不是报错，`tool_choice` 与 `response_format` 转为提示指令，`stop` 在本地截断。Quick 不理会 `max_tokens` / `max_completion_tokens` / `max_output_tokens`，网关按估算在上限处截断，见[「固定行为」](configuration.md#固定行为)。
  - 自动统计输入、缓存命中（`prompt_tokens_details.cached_tokens`）与输出 Token。
  - **响应里的 `model` 是实际服务的模型**：三种协议都按各自规范，用 Quick 每轮 `turn_usage` 报告的 `served_model_id` 填写响应的 `model`，而不是原样回显请求里的 `quick-smart`。Quick 报的是 Bedrock 模型 ID（如 `us.anthropic.claude-opus-5-5`），返回前去掉跨区域推理前缀（`us.` / `eu.` / `apac.` / `global.` 等）、`anthropic.` 与版本后缀 `-v1:0`，写成 Anthropic 官方 API 的名字（`claude-opus-5-5`），客户端据此识别上下文窗口与价格；非 Anthropic 模型原样返回。非流式响应用本轮的报告；流式响应要在本轮用量到达前就写出 `model`，所以用同一账号、同一档位上一轮报告的模型（Quick 可能在不同账号上用不同模型服务同一档位，例如某账号的 smart 改由 Sonnet 服务，因此不跨账号共用），某账号某档位第一次流式请求仍回显请求的模型名；Responses 流最后的 `response.completed` / `response.incomplete` / `response.failed` 改用本轮报告的模型。请求日志 `turn_end.served_model` 与控制台请求列表、请求详情按 Quick 的原始 ID 记录实际模型；`/v1/models` 与按模型统计仍按请求的模型名。
  - **模型路由漂移默认告警**：网关按档位统计近 24 小时实际 `served_model`，当某档位最近 20 轮多数模型与 24 小时多数不一致时，无需任何配置就会在控制台账号池提醒里显示“模型路由漂移”，同时写入运行日志；配置了 `alert_webhook_url` 时仍会额外推送 `served_model_changed`。
- **高可靠多账号池与调度**
  - **按剩余配额分配新对话**：后台每 10 分钟查询一次各账号的 `profile/usage`，账号每完成 20 轮也会立即重查；查询量按这个间隔均匀摊开，每分钟最多 30 个账号。月度已耗尽的账号在重置时间前最多每 6 小时重查一次，重置时间一过立即重查；会话窗口重置后也立即重查，不等下一个周期。新对话在可用账号中按权重随机选取，权重 = 会话配额剩余比例 × 月度配额剩余比例 × 空闲连接占比，最近连接失败的账号权重按 10 分钟半衰期下调；尚未查到配额的账号按中等权重参与。是加权随机而不是总选最高分，所以同时到达的新对话会分散到几个好账号上，各账号用量逐渐拉平。已有对话仍优先回到原账号以复用云端会话；冷却中或已禁用的账号不参与。
  - 自动后台提前刷新 AWS `sso-oidc` `access_token` 并原子持久化（`0600` 权限）。
  - **每个账号一个文件**：账号存放在数据目录的 `accounts/` 下，每个账号一个 JSON 文件，文件名为 `邮箱__账号ID.json`（没有邮箱时为 `账号ID.json`，邮箱转小写，文件名不允许的字符替换为 `_` 并附加哈希）。任何修改（刷新 Token、切换代理、启用 / 禁用、记录内置技能状态、学到邮箱后改名）只原子重写该账号自己的文件（`0600`），服务端与 `quick2api login` / `import-desktop` / Web 导入同时写入不同账号时互不影响；单个文件损坏或格式不对时跳过并记录日志，不影响其他账号，热重载时保留该文件原来的账号。
  - **差异化冷却策略**：区分瞬时限流 `rate_limited`（1m–15m 指数退避）与配额受限 `usage_blocked`（自动查询 `profile/usage` 接口，精准识别会话配额、月度配额耗尽或试用订阅过期并设置对应冷却时长）。冷却、额度读数和失败计数保存在账号文件的 `runtime` 里，重启后接着用（见[「账号文件」](configuration.md#账号文件)）。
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

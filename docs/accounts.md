# 账号接入与池管理

账号接入的三种方式（Web 登录、命令行、Windows 桌面端导入）、热重载，以及 doctor / smoke / calibrate 三个命令。　[← 返回 README](../README.md) · [文档索引](README.md)

## 账号接入与多账号池管理

提供三种方式添加账号，可按部署环境自由组合：

### 方式一：Web 控制台登录（推荐）

每个 Amazon Quick 账号绑定专属的后端单元域名（`tenant_url`，**没有通用地址**）。控制台使用与官方桌面端相同的流程，这些信息都从登录回调中读取，不需要手动填写。**「账号类型」** 可选 **个人账号 (Social)** 或 **企业 SSO**：

- **个人账号 (Social)**：`quick.aws.com` 登录 → 读取 Identity Center 实例并注册 OIDC 客户端 → AWS 授权页点「允许」；默认作用域为官方 `quicksight:read_write`。
- **企业 SSO**：使用所选区域（默认 `us-east-1`）的企业登录入口 `https://<region>.quicksight.aws.amazon.com/sn/start/app-integrations/quickwork-enterprise-login` 完成企业账号登录；发现回调会给出 `tenantUrl`、`authEndpoint`、`tokenEndpoint`、`account`、`namespace`、`region`，本地监听器校验后再 302 到企业 AIDP 的 PKCE 授权页，完成企业 SSO 后以 `resource=<tenantUrl>` 在 `tokenEndpoint` 换取 Token。企业 SSO 的回调固定使用本机 **18080** 端口（官方企业 OAuth 客户端登记的 `redirect_uri` 是 `http://localhost:18080`，其他端口会被 AIDP 拒绝），所以同一台机器同一时间只应运行一个企业 SSO 登录。

1. 登录 Web 控制台（`/admin/`），进入 **账号池** 页面，点击右上角 **「添加账号」**，选择「OAuth 登录」。
2. 选择账号类型（个人账号 / 企业 SSO；企业 SSO 另填区域，默认 `us-east-1`），可选填写账号 ID 和单账号出口代理（OIDC / 企业 Token 请求与换取均经该代理出站），点击 **`登录新账号`**。
3. 按页面提示完成登录：个人账号打开 `quick.aws.com` 并在 AWS 授权页点 **「允许」**；企业 SSO 打开企业登录链接并完成企业身份验证。后端换取 Token 后原子写入该账号的文件、触发热重载并立即拉取初始配额，控制台自动显示结果。

浏览器与网关在同一台机器上时全程自动完成：两步的回调都由本机监听器直接接住，控制台轮询到结果即可，不需要粘贴任何地址。

浏览器在另一台机器上（远程 VPS）时，回调地址指向网关的本机回环端口，浏览器打不开，登录需要**两次粘贴**。弹窗里会列出两步，当前一步高亮，并给出带本次登录端口的地址样式：

1. **第 1 步**：打开登录链接并完成登录，浏览器会停在 `http://localhost:<port>/callback?nonce=...`（个人账号是 `quick.aws.com` 登录；企业 SSO 是企业登录入口）。页面打不开是正常的，把**地址栏里的完整地址**粘贴到「第 1 步」输入框并提交。控制台随即给出 `authorize_url`，并在新标签页打开授权页（也可点弹窗里的按钮）。
2. **第 2 步**：个人账号在 AWS 授权页点 **「允许」**，企业 SSO 完成企业身份验证；浏览器会停在 `http://127.0.0.1:<port>/?code=...&state=...`（企业 SSO 为 `http://localhost:<port>/?code=...&state=...`）。同样复制地址栏里的完整地址，粘贴到「第 2 步」输入框并提交。后端换取 Token、写入账号、触发热重载并拉取初始配额，控制台显示结果。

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

企业 SSO 命令行登录：

```bash
./quick2api login -config config.yaml -provider enterprise -region us-east-1
```

参数：`-config`（从中读取数据目录、账号目录与全局代理；不传时用默认值与环境变量，即工作目录下的 `data/accounts`）、`-accounts-dir`（直接指定账号目录，相对路径按工作目录）、`-id`（新账号 ID，默认个人账号 `social-<随机>`、企业 SSO `enterprise-<随机>`；已有账号再次登录保留原 ID）、`-provider`（`social` 默认，或 `enterprise`）、`-region`（企业 SSO 区域，默认 `us-east-1`）、`-proxy`、`-no-browser`。

> **官方端点校验**：Web 控制台与命令行登录读到的端点，以及「导入 JSON」的账号，只接受官方端点，否则直接拒绝并指出具体主机（如 `tenant_url host "evil.com" is not an Amazon Quick endpoint`）：`tenant_url` 须为不带端口、路径、查询参数与用户信息的 `https://` 地址，主机属于 `*.plato.ai.aws.dev`、`*.quicksuite.aws.dev`、`*.quick.aws.dev`、`*.quick.aws.com` 或 `quick.aws.com`；`issuer_url` 主机须为 `identitycenter.amazonaws.com`、`*.awsapps.com` 或 `oidc.<region>.amazonaws.com`；`region` 须为 AWS 区域名（如 `us-east-1`）。企业 SSO 账号（`provider: "gateway"`）的 `tenant_url` 必须是 `*.enterprise.quick.aws.com` / `*.enterprise.quick.aws.dev`，并且必须带官方的 `auth_endpoint`（`/oauth2/authorize`）与 `token_endpoint`（`/oauth2/token`），不要求 `issuer_url`。启动或热重载时直接读取的账号文件不做此校验。

### 方式三：Windows 桌面端一键导入（`quick2api import-desktop`）

若你的 Windows 电脑已登录官方 Amazon Quick 桌面客户端（个人账号或企业 SSO 账号均可），可直接从 Windows 凭据管理器读取并重组分片凭证（默认匹配 `quickwork-*`，含 `quickwork-gateway-enterprise-*` 原生凭据，自动跳过 `session@` 快照），安全写入账号目录（不向终端输出任何明文 Token 或邮箱信息）：

```powershell
# 导入到本地账号目录（可选同时绑定单账号代理）
.\quick2api.exe import-desktop -config config.yaml -proxy socks5h://127.0.0.1:1080
```

官方桌面端的个人账号与企业 SSO 凭据使用不同的字段结构；`import-desktop` 会解析企业凭据里的 `region_urls`，生成 `provider: "gateway"` 的账号（含 `auth_endpoint`、`token_endpoint`、`namespace`、`account_name`、`user_arn` 等字段）。企业账号的 Token 刷新走自己的 `token_endpoint`（`grant_type=refresh_token`，表单参数含 `resource=<tenant_url>`），云端业务请求走 `/accounts/<account>/invocations/rpc`，对话 WebSocket 走 `/v1/discovery` 返回的 cell 主机与 `SpaceNeedleConversationService/operation/ChatBidirectionalStream`。企业账号目前不发送附件（上传接口仅个人账号支持）；配额、技能、历史导入、会话复用和设备清理沿用同一套逻辑。

> **企业账号配额与套餐**：部分组织/企业账号的 `profile/usage` 不返回 `monthly` 与 `subscription`，而把计划内月度额度放在 `overage_monthly`（例如 Enterprise 含 18 个 agent hour = 1080 分钟，`percent` 为 `null`，`resets_at` 为下次重置时间）。quick2api 会把这种响应的 `overage_monthly` 作为月度配额展示（缺省百分比按 `used/limit` 向下取整补算），并标记为**软上限**：超出显示额度后仍可继续使用（按量计费；若管理员配置了 Limit Profile，以服务端实际返回的 `usage_blocked` 为准），不会在额度点提前冷却账号。若服务端同时返回 `monthly` 与 `overage_monthly`，控制台会分别显示「月度配额」和「月度超额」，基础月度用尽但超额窗口还有余量时账号仍可用。套餐类型优先取 `profile/usage.subscription.subscription_type`，缺失时取企业账号 `/identityservice/users/currentUser` 的 `Edition`（如 `ENTERPRISE`）并持久化到账号的 `edition` 字段，在控制台显示为「套餐」；拉取配额或身份时会自动补齐。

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

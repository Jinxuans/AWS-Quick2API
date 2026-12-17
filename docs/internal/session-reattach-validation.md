# 云端会话休眠 / 接回（B 方案）验证记录

> 文中的 `session_ttl_sec`、`max_connections_per_account`、`dormant_ttl_sec`、`queue_wait_sec`、`session_state_file`、`max_sessions_per_account` 从 v1.6.0 起已停用，对应的行为固定为 10 分钟、5 条、30 分钟、60 秒、数据目录里按监听地址命名的文件、4 个，见 README「固定行为」。本文保留当时的写法。

- 日期：2026-11-23（CST）
- 目的：确认"空闲会话断开 socket、下一轮用新连接接回原 thread"是否可行，作为解决 `Too many active connections. Maximum allowed: 5` 的方案依据。
- 结论：**可行**。断开 60 分钟仍能接回，带工具的会话接回后能正常发起新的工具调用。唯一不能休眠的是"还有工具结果没回传"的会话。

---

## 1. 起因：生产日志里的连接数超限

用 omp 接入时，运行日志里反复出现以下错误。按请求 ID 对照 `logs/sessions/` 后归类如下：

| 日志 | 实际含义 | 影响 |
| :--- | :--- | :--- |
| `reason=turn_failed`，请求状态 `client_gone`（499） | 客户端在回复完成前主动断开 | 无 |
| `Too many active connections. Maximum allowed: 5`（`LimitExceededException`） | 单账号同时存在的 WebSocket 连接超过 5 条 | 多数换账号后成功；两个账号都满时返回 502 |
| 握手阶段 `close 1011` → `federate_status_send_failed` | 与连接数打满的时间点重合，推断是上游在接近上限时直接断开新连接 | 同上 |
| `IDLE_TIMEOUT … task draining` → `close 1000` | 上游实例排空，关闭池里的空闲连接 | 无，下一轮导入重建 |
| `ping_failed` | 空闲连接已被上游关闭，心跳写入失败 | 无 |

超限的根因（代码侧）：

1. `max_sessions_per_account` 只限制**池里的空闲会话**（`sessions.go` 的 `publishSession`），正在处理请求的会话不计入。实际连接数最多是"4 条空闲 + N 条在用"，而上游的 5 是按全部连接计数。
2. 一次性请求（omp 的 `msgs=1, tools=1, effort=low` 辅助请求）也会入池，空占连接最长 10 分钟。当天只有一轮的会话 43 个，其中 20 个这样入池。
3. 同一段历史的并发请求（日志原因 `in_use`）只能另开连接并全量导入。
4. 账号的 5 个名额由所有客户端共用（桌面端、其他网关实例等）。验证当天新账号上有 2 个名额被外部占用。

## 2. 生产流量基线（当天会话日志）

续接间隔，即同一对话下一轮与上一轮的间隔，共 720 次：

| 指标 | 数值 |
| :--- | :--- |
| 间隔中位数 / p90 / p99 | 0.1 s / 60 s / 740 s |
| 间隔 > 45 s / > 120 s / > 300 s | 11.9% / 8.3% / 1.8% |
| 没复用、走了导入的续接，按原因 | `forked` 42、`in_use` 12、`closed` 7、`unknown_parent` 5、`expired` 1 |

各路径耗时（第一次尝试，单次成功的请求）：

| 路径 | 次数 | 建会话中位数 | 首字中位数 | 缓存读 / 写中位数 |
| :--- | :---: | :---: | :---: | :---: |
| reuse（复用活连接） | 571 | 4 ms | 5.4 s | 166k / 2k |
| new（新会话） | 47 | 4.8 s | 11.3 s | 75k / 1.6k |
| import（新连接 + 导入历史） | 61 | 10.0 s（p90 约 21 s） | 20.3 s | 108k / 9.7k |

按"本轮第一条 user 消息类型"拆分的缓存表现：

| 路径 / 本轮输入 | 次数 | 缓存读中位数 | 缓存写中位数 |
| :--- | :---: | :---: | :---: |
| reuse / tool_result | 530 | 179k | 1.6k |
| reuse / 新的 user 文本（带工具） | 41 | **33,273** | **68.8k** |
| import / 新的 user 文本（带工具） | 52 | 112k | 9.7k |
| import / tool_result | 11 | 0 | 124k |

> 带工具的会话每来一条新的 user 文本，33k 之后的提示词都会重写一遍，热连接也一样。这是上游行为，与接回无关（见 §5）。

## 3. 验证过程

所有测试都是**临时的探测测试**（`//go:build probe`），直接调用 `internal/quick` 包内的 `dialConversation`、`attachSession`、`runTurn`、`register` 等函数，不经过 HTTP 层，跑完即删除。

- 第一轮（约 16:20–16:40）：`reattach_probe_test.go`，账号 `social-40a4dbdf0a9e`，验证基本可行性。
- 第二轮（约 17:20–18:22）：`planb_probe_test.go`，账号 `social-a39bd9ba379a`（月度额度 0%），覆盖全部场景。第二轮的早期版本被误提交进了 `0be9a69`（见 §8），可用 `git show 0be9a69:internal/quick/planb_probe_test.go` 查看；之后追加的工具、outpostId、缓存隔离、思考验证几个用例没有提交。

方法要点：

- **接回**：新拨一条连接 → `GET store/sessions/<thread>` 校验 → `session_connect{session_id: 原 thread, focus_only, incognito}` → 重新 `putOutpost` → 只发送新的一轮。
- **判定上下文是否保住**：建会话时让模型记住一个随机暗号，接回后提问，看回答里是否包含暗号。
- **休眠**：关闭 socket，但**不发** `session_delete`。
- **凭据**：拷贝 `accounts.json` 到 `%TEMP%` 供 `auth.NewStore` 使用；每次拨号前只读地重新读取网关的 `accounts.json`，以使用网关刷新后的 token。
- **名额**：探测程序同一时刻最多占 1 条连接（名额释放测试除外），失败就每 5–10 s 重试拨号。

## 4. 结果

### 4.1 第一轮：基本可行性（短历史，fast）

| 场景 | 断开多久接回 | 新建连接 | 首字 | 记得暗号 |
| :--- | :---: | :---: | :---: | :---: |
| 关 socket，不发 `session_delete` | 1 min 34 s | 2.6 s | 2.4 s | ✅ |
| 同上 | 2 min 5 s | 1.9 s | 3.1 s | ✅ |
| 同上 | 6 min 7 s | 4.3 s | 2.2 s | ✅ |
| 带心跳空闲 6.5 min 后关掉 | 14 s | 3.2 s | 4.7 s | ✅ |
| 对照：发了 `session_delete` | 1 min 20 s | 5.2 s | 2.9 s | ❌ UNKNOWN |
| 对照：随机生成、从没创建过的 thread | — | 5.7 s | 4.8 s | ❌ UNKNOWN |

第一轮的发现：

- **挂到不存在的 thread 上不会报错**：上游会静默新建一个空会话，attach 后收到的帧（`selected_spaces_list` 等）和挂到真实会话时完全一样。必须先校验再接回。
- **REST `DELETE store/sessions/<id>` 删不掉会话**：不报错，但之后 GET 仍返回 200。只有 WebSocket 上的 `session_delete` 帧有效。
- 带心跳的空闲连接 6.5 min 内没有被上游关闭。

### 4.2 第二轮：全面验证

| # | 场景 | 结果 | 关键数据 |
| :---: | :--- | :---: | :--- |
| 1 | GET 校验语义 | ✅ | 从没创建过：attach 前 GET 返回 404；新建未对话：200 且 `message_count=0`；一轮后：`message_count=1`、`event_count=4`；GET 耗时 0.5–2 s |
| 2 | 长历史：120 条消息、110 KB，外加 13.6 KB system，balanced | ✅ | 见下表 |
| 3 | fast 建会话，接回时改为 smart/high | ✅ | 答案正确；换模型后第一轮写缓存 36.6k，属预期 |
| 3b | smart/high 推理题，接回 vs 热连接 | ✅ | 思考事件：接回 34 次、热连接 27 次；首字都约 4.7 s；缓存读 68.1k、写约 1.5k |
| 4 | 接回后发 80 KB 消息（分 2 帧） | ✅ | 准备 2.9 s，首字 5.2 s，记得暗号 |
| 5 | 工具轮完整结束 → 断开 → 接回 → **新的工具调用** | ✅ | 20 s 和 3 min 两档：路由到新连接、权限审批成功、模型用上新结果、记得断开前的结果 |
| 6 | **断开时还有工具结果没回传** | ❌ | 三种变体全部失败，见 §4.4 |
| 7 | 两条连接同时挂一个 thread | ⚠️ | 允许；回复广播到两条连接；上游不踢旧连接 |
| 8 | 名额释放 | ⚠️ | 见 §4.5 |
| 9 | 断开 30 min | ✅ | 准备 3.7 s，首字 3.4 s，缓存读 68.2k、写 1.4k |
| 10 | 断开 60 min | ✅ | 准备 9.5 s（拨号 8.4 s，推断名额被占），首字 3.7 s，缓存读 68.2k、写 1.4k |
| 11 | 清理 | ✅ | 在活连接上逐个发 `session_delete`，GET 均为 404 |

### 4.3 长历史四种路径对比

| 阶段 | 准备耗时 | 首字 | 缓存读 / 写 | 记得暗号 |
| :--- | :---: | :---: | :---: | :---: |
| 导入后第 1 轮 | 6.3 s（拨号 2.6 + 导入 3.7） | 3.7 s | 32.9k / 90.6k | ✅ |
| 热复用第 2 轮（间隔约 6 s） | 0 | 4.4 s | 32.9k / 90.7k | ✅ |
| 断开 23 s 后接回 | 2.7 s（拨号 1.7 + GET 1.0） | 1.8 s | 123.6k / 0.1k | ✅ 第 3 条和第 50 条里的暗号都对 |
| 接回后热复用 | 0 | 1.5 s | 123.7k / 0.1k | ✅ |

- `message_count` 只统计 user 消息：120 条历史导入后为 60，再两轮后为 62。
- 热复用第 2 轮重写了 90k 缓存，是这个实验场景的个例；生产数据（§2）里热复用基本都命中，原因不明。

### 4.4 有待回传工具结果时断开（失败）

| 变体 | 发出 `tool_result` 之后 | 结果 |
| :--- | :--- | :---: |
| 注销旧设备，15 s 后接回 | 约 178 s 无响应，然后收到一个不属于本连接工具的权限请求 | ❌ |
| 保留旧设备，15 s 后接回 | 约 70 s 后 `PermissionWriteFailure: Failed to save permission decision` | ❌ |
| 注销旧设备，90 s 后接回 | 约 103 s 后 `PermissionWriteFailure` | ❌ |

- 接回后上游只发 `status`、`federate_auth_status`、`selected_spaces_list`，不恢复挂起的工具调用状态。
- 对照：同一条连接上完整走一轮工具调用是正常的（`WXP-9438` 原样回传），说明不是探测代码的问题。
- 推断：工具权限审批和结果回传绑定在发起调用的 agent 任务上，任务随旧连接结束。

### 4.5 名额释放

先占满账号剩余名额（实测只剩 3 个，另 2 个被外部占用），再关闭一条、立即重新拨号：

| 关闭方式 | 是否发 close 帧 | 第 1 次 | 第 2 次 |
| :--- | :---: | :---: | :---: |
| 直接 `ws.Close()`（现状） | 否 | 2.6 s / 拨号 1 次 | 8.6 s / 拨号 3 次 |
| 先发 WebSocket close 帧 | 是 | 1.9 s / 拨号 1 次 | 2.6 s / 拨号 1 次 |
| 先注销设备再关 | 否 | 1.6 s / 拨号 1 次 | 9.4 s / 拨号 3 次 |

`slot_free_after_ms` 包含一次拨号本身（约 1.7–2.6 s）。样本只有每种 2 次，结论是"发 close 帧更稳定"的倾向，不是定论。

### 4.6 带工具会话接回后第一轮的缓存

| 尝试 | 接回后首轮缓存读 / 写 |
| :--- | :---: |
| 新 outpostId（现有代码的行为） | 0 / 73k |
| 沿用原 outpostId | 33.3k / 39.7k |
| 再沿用原 workingSessionId | 33.3k / 39.7k |
| 沿用原 outpostId，且接回时不重新 `putOutpost` | 33.2k / 39.9k（工具调用仍能路由） |
| 对照：热连接不断开，同样隔 20 s 发新的 user 消息 | 33.2k / 39.7k |
| 对照：热连接，强制重新 `putOutpost` 相同工具 | 33.2k / 39.8k |

- outpostId 写进了 custom_prompt（`tools.go` 的 `routingInstructions`），换掉会让 33k 之后的前缀全部失效。**接回必须沿用原 outpostId**。
- 剩下的约 40k 写入与接回无关，热连接同样存在（与 §2 的生产数据一致）。
- 重新 `putOutpost` 相同的工具不影响缓存。

## 5. 对之前判断的更正

| 之前的判断 | 实测 |
| :--- | :--- |
| 上游约 5 分钟关闭空闲连接 | 带心跳空闲 6.5 min 未被关闭；`ping_failed` 更可能来自上游实例排空 |
| 导入首字约 20 s | 只适用于带工具、smart 的会话；不带工具的 110 KB 历史导入 6.3 s、首字 3.7 s |
| 关闭后名额要等约 10 s 才释放 | 发 close 帧时基本立即释放；慢的情况来自不发 close 帧，以及名额被其他请求抢走 |
| 热复用间隔太短导致缓存未生效 | 作废；生产里间隔不到 2 s 的复用轮缓存写中位数仅 2.1k |
| 接回后带工具会话首轮必然重写 73k 缓存 | 沿用 outpostId 后与热连接一致 |

## 6. 实现约束（B / B′ 方案）

1. **有待回传工具结果的会话不能休眠**；这类会话意外断线时只能走导入（历史里带着 `tool_result`，现有导入逻辑可处理）。
2. **接回沿用原 outpostId**：连接 URL、`session_connect`、`putOutpost` 三处都用旧值。
3. **接回前 GET 校验**：404，或 `message_count` 少于历史中 user 消息条数，回退到导入。GET 可与拨号并行。
4. **同一 thread 同一时刻只保留一条活连接**，接回前确认旧连接已关闭；否则回复会广播到旧连接，堆满其 `batches`（容量 32）后阻塞（推断）。
5. **关闭连接时发 WebSocket close 帧**；`session_delete` 改为在活连接上发送，不在已断开的 socket 上发（会丢失，留下孤儿会话）。
6. **名额先在网关内部预留，再关旧连接、拨新连接**；可用上限按 `LimitExceeded` 动态下调，因为外部客户端会占用名额。
7. 建议采用 B′：平时保持热连接；账号空闲名额不足 2 或空闲约 5 分钟后才休眠，一次性会话优先。

## 7. 验证过程中遇到的问题

| 问题 | 处理 |
| :--- | :--- |
| `social-8e2febaff9d5` 月度额度 100%，建会话返回 `usage_blocked` | 改用 `40a4`，第二轮改用新账号 `a39b` |
| 探测拨号频繁撞上 `Too many active connections` | 网关和 omp 在同账号上占用名额；改为串行、单连接，失败后重试 |
| 关闭后立即重拨仍然超限 | 在 §4.5 单独测量 |
| REST `DELETE` 删除会话无效 | 改为在新连接上发 `session_delete` 帧 |
| `8e2f` 拨号时 user-info 返回 401（token 未到期） | 未能删除该账号上的残留会话，见 §8 |
| 编辑探测代码时误删 `"os"` import；探测文件未通过 `gofmt` | import 已修复；`gofmt` 未处理，探测文件已整体删除 |

## 8. 遗留事项

- **探测代码被提交**：`0be9a69 Initial commit` 包含当时的 `internal/quick/planb_probe_test.go`（842 行，带 `//go:build probe`，不会参与正常构建），且已推送到 `origin`。文件中没有凭据。工作区已删除该文件，删除尚未提交。
- **残留会话**：`social-8e2febaff9d5` 上的 `f839d86f-d693-4282-943d-2e9c54c3343a`（内容仅一句"请记住暗号"）。该账号拨号时 user-info 返回 401，未能删除；网关选中这个账号也会失败，建议先禁用。
- **残留虚拟设备**：`social-a39bd9ba379a` 上有 1 个"保留设备"变体留下的离线设备，未记录 outpostId，没有删除。不影响使用。
- 除上述两项外，两轮实验创建的会话都已删除（GET 404），临时凭据副本已删除。
- 实验额度消耗：`40a4` 约 12 次 fast 短对话；`a39b` 约 40 轮，大部分为 fast 短对话。

## 9. 未覆盖的情况

- 断开超过 60 min 后能否接回，上游会话的保留上限未知。
- 接回后的长历史 + 带工具 + smart/high 组合（分别测过，未组合测试）。
- 上游实例排空（`task draining`）后接回：机制上与"关 socket"相同，未专门构造。
- 名额释放每种方式只有 2 个样本。

## 10. 实现（B′）

按 §6 的约束实现，代码在 `internal/quick/slots.go`、`internal/quick/dormant.go`，并改动了 `conversation.go`、`sessions.go`、`server/pipeline.go`、`server/chat.go`。

### 10.1 连接名额

- 每个账号统计网关持有的全部 Quick 连接，包括拨号中、处理中、空闲三类，上限为 `max_connections_per_account`（默认 5）。名额在拨号前预留，在 `readLoop` 退出、socket 真正结束时释放。
- 账号满时：先退役该账号价值最低的空闲会话（一次性会话优先，其次最久未用；有待回传工具结果的会话永远不退役），等它释放名额，最多等 `slotWait` = 3 s；没有可退役的会话就直接返回 `connection_limit`。
- Quick 返回 `LimitExceededException`（归类为 `connection_limit`，始终可重试）时，把该账号上限临时降到网关实际持有数，持续 2 min，然后再拨一次。
- 每次会话入池后，若账号空闲名额少于 1 个，就提前退役一个空闲会话，让新请求不必等待。
- 选号时跳过没有空闲名额、也没有可退役会话的账号；都满时退回原有的轮询。
- 所有账号都满时请求排队，最多等 `queue_wait_sec`（默认 60 s），期间发 SSE 心跳；有名额释放（或每 5 s）就重试。超时返回 429 `rate_limit_exceeded`。

### 10.2 关闭连接

- 关闭时先发 WebSocket close 帧，等 Quick 回应（最多 1 s）后再断开 TCP。
- `session_delete` 只在活着的 socket 上发；socket 已断就放进按账号排队的删除队列，之后在该账号的任一池内 socket 上发送；排队超过 2 min 仍无 socket 时，后台单独开一个 socket 发送。
- 连接建立阶段失败时不删除会话（新 thread 上什么都没有；接回失败时要保留休眠会话）。

### 10.3 休眠与接回

- 以下情况空闲会话会转为休眠：空闲超过 `session_ttl_sec`（默认 300 s）、名额压力退役、池满（`max_sessions_per_account`）、Quick 主动断开空闲 socket（`socket_lost` / `ping_failed`）。
- 转为休眠时只关 socket、注销虚拟设备，记下 thread、outpostId、workingSessionId、user 消息数（导入的 `message_user` 加上发出的每个 `user_message` 帧）。一次性会话和有待回传工具结果的会话不转休眠，直接关闭并删除。
- 下一轮命中同一历史 key 时走接回：
  - 用原 outpostId 拨号，同时并行查询 `GET store/sessions/<thread>`；
  - 返回 404、`message_count` 为 0 或少于记录的 user 消息数时，关闭新 socket（顺带删除该 thread），改走导入，此时路由原因为 `reattach_failed`；
  - 校验通过则发 `session_connect{session_id}`，然后只发送新的一轮。路由为 `path=reattach, reason=dormant, detail=<休眠原因>`。
- 拨号失败（例如名额满）时，休眠记录放回原处，下次还能接回。
- 休眠超过 `dormant_ttl_sec`（默认 1800 s）后排队删除；每个账号最多保留 32 个休眠会话。
- 粘性路由的 TTL 延长到 `session_ttl + dormant_ttl`，确保续接的请求被路由回持有休眠会话的账号。
- 进程关闭与重启（2026-11-27 起）：会话状态写入 `session_state_file`（默认按第一个监听地址命名）。池里空闲、可续接的会话记为休眠，休眠会话原样保存；其他会话（处理中、一次性、有待回传工具结果、分支）记为待删除。会话池每有变化，后台最多每秒写一次；一轮开始时立即写一次，所以进程在一轮中途被强制结束，这个会话也只会被删除，不会在 Quick 多出一条网关没记下的 user 消息后被接回。
  - 正常关闭：先在收到信号时写一次；然后不可续接的会话在自己的 socket 上删除，可续接的转为休眠（关 socket、注销设备、保留云端会话），最后再写一次。没有可写的状态文件时，关闭时删除全部云端会话，不再留下孤儿会话。
  - 启动：读回状态文件，休眠记录和对应的粘性路由一并恢复（休眠原因为 `restart`）；超过 `dormant_ttl_sec` 或账号已禁用的记录改为删除，账号已不存在的记录丢弃。接回校验沿用"消息数不少于"。
  - 实机验证（2026-11-27 18:49–18:51，`tmp/e2e/restart.sh`，18092 端口单独实例，quick-haiku-5.5）：两轮对话后状态文件记下 1 个休眠会话（user 消息 2 条）；`taskkill /F` 强制结束，临时设备没有注销；重启后恢复 1 个休眠会话，第 3 轮走 `reattach / dormant / restart`，同一 thread，首字 5.1 s，缓存写 99（前两轮各约 25.7k），暗号答对。强制结束后留在 Quick 的旧设备不影响用同一 outpostId 接回。
- `InvalidateConn`（401、刷新 token、账号移除或代理变更）会丢弃该账号的休眠会话，并在该账号仍可用的 socket 上删除它们。

### 10.4 配置

| 项 | 默认 | 说明 |
| :--- | :--- | :--- |
| `session_ttl_sec` | 300（原 600） | 空闲会话保持 socket 的时长，到期转休眠 |
| `max_connections_per_account` | 5 | 每账号 Quick 连接上限 |
| `dormant_ttl_sec` | 1800 | 休眠会话可接回时长；`< 0` 关闭休眠 |
| `queue_wait_sec` | 60 | 全部账号满时排队时长；`< 0` 不排队 |
| `session_state_file` | `""`（按监听地址命名） | 重启后接回会话用的状态文件 |

### 10.5 验证

单元 / 集成测试（mock 网关模拟了 Quick 的会话存储、`message_count`、`LimitExceededException`、close 帧）：

| 测试 | 覆盖 |
| :--- | :--- |
| `TestDroppedIdleSessionReattaches` | Quick 断开空闲 socket → 休眠 → 用原 outpostId 接回，只发新一轮、不导入、不删除会话 |
| `TestReattachFallsBackToImportWhenSessionIsGone` | 会话已不存在 → `reattach_failed` → 导入；不会挂到空 thread 上 |
| `TestFullAccountKeepsPendingToolSession` | 账号满时不退役有待回传工具结果的会话，新请求立即失败、不超额拨号 |
| `TestQuickConnectionLimitRetiresIdleSession` | Quick 报超限 → 下调上限 → 空闲会话转休眠 → 新请求成功；该会话之后能接回 |
| `TestHeadroomRetiresOneShotSessionFirst` | 名额压力下先退役一次性会话（删除，不休眠），关闭时发了 close 帧 |
| `TestDeleteForDeadSocketGoesOutOnAnotherSocket` | 处理中途断开的 socket 的删除改在另一个 socket 上发送 |
| `TestShutdownDeletesDormantSessions` | 没有状态文件时，关闭进程删除休眠会话和池内会话，即使已没有池内 socket |
| `TestRestartResumesSavedSessions` | 正常关闭后重启：池内会话保存为休眠，新进程用原 outpostId 接回，只发新一轮、不导入、不删除 |
| `TestKilledProcessResumesIdleAndDeletesBusySessions` | 强制结束（不走关闭流程）：空闲会话按最近一次写入接回；正在处理的会话被删除，下一轮导入 |
| `TestRestoreDropsExpiredAndDisabledSessions` | 过期和账号已禁用的记录改为删除，账号已不存在的记录丢弃 |
| `TestRequestQueuesForFreeConnection`（server） | 唯一账号的连接全忙时请求排队等待，最终两个请求都成功 |

实机冒烟（2026-11-23 19:18–19:24）：单独启动一个网关实例，只配 `social-a39bd9ba379a`，`session_ttl_sec: 15`；

| 会话 | 第 1 轮 | 第 2 轮 | 空闲约 30 s 后 | 之后 |
| :--- | :--- | :--- | :--- | :--- |
| 纯文本，记暗号 | new，首字 8.0 s | reuse，2.5 s | **reattach / dormant / idle_expired**，首字 4.0 s，缓存读 69.6k、写 0.1k，暗号答对 | — |
| 带 `get_weather` 工具 | new，调用工具 | reuse，回传结果 | **reattach**，在新 socket 上发起新的工具调用，首字 10.2 s，缓存读 33.2k、写 39.8k（与热连接收到新 user 消息时一致） | reuse 回传结果，首字 1.0 s；回答同时带上新旧两个结果代码 |

冒烟结束后，用 `queueDelete` 加 `flushDeletes` 的同一路径（独立开 socket 发 `session_delete`）删除了这两个会话，GET 均返回 404。冒烟实例和它的凭据副本已删除。

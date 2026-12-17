# 设备工具技能预加载（`preload_skills`）验证记录

> 文中的 `max_connections_per_account`、`dormant_ttl_sec` 从 v1.6.0 起已停用（固定为 5 条连接、30 分钟），见 README「固定行为」。本文保留当时的写法。

- 日期：2026-11-24（CST）
- 目的：确认两个可选的 `user_message` 字段能否减少带工具会话里的失败与绕路：`pre_approved_tools`（预批准工具）和 `preload_skills`（预加载技能）。
- 结论：
  - **`pre_approved_tools` 不需要**：Quick 已经自动批准网关注册的工具（`approval_source=automode_grant`），加了也看不出任何差别。
  - **`preload_skills` 有效**：新建或导入的会话里，不加时第一次工具调用几乎必然失败，且三分之一的工具调用最终没送到客户端；加了以后全部一次成功。已按此实现（第 6 节）。

---

## 1. 起因

网关在每个会话的虚拟设备上注册客户端的工具（`putOutpost`，connector `mcp__quick2api`）。Quick 把这些工具归到一个名为 `quick2api` 的技能下面，技能没加载时模型看不到工具的正确名字：

1. 模型按提示词里的名字直接调用，Quick 返回 `Unknown tool: quick2api__…`（工具结果 `status=error`）。
2. 模型调用 `load_skill(skill_name='quick2api')`，之后才能用正确的名字重试。
3. 有时模型在第 1 步失败后直接放弃，回一段文字（“调用失败”），客户端收到 `finish=stop`，没有工具调用。

复用会话里技能已经加载过，不会出问题；新建会话、导入历史后的会话（换账号、休眠接回失败、连接名额不够等）每次都要重走一遍。客户端只能看到第 3 步的结果，前两步的失败和多出来的 `load_skill` 都发生在 Quick 内部，网关的请求日志里没有记录。本文的实验过程中，经网关运行的这段对话本身就在会话重新导入后遇到了两次这个报错。

另一个候选 `pre_approved_tools` 来自 `Aa728848/dsh-chatgpt-subscription`（`src/host/aws-quick/protocol.ts`），目的是省掉 `permission_request` 往返。但生产日志里从开始记录权限诊断起，约 98 次工具调用只出现过 2 次 `permission_request`。

## 2. 方法

- **隔离实例**：从当前 HEAD 建临时 worktree，加两处只用于实验的改动，见第 7 节。单独起一个网关，监听 18199/18198 端口，与正在服务的 18082 实例互不影响。
- **账号**：复制一个账号到实验目录，**去掉 `refresh_token` 和 `client_secret`**，实验实例不可能轮换生产实例正在用的 token。access token 剩余时间限制了单次实验的时长（驱动脚本设了 20–24 分钟的截止时间）。
- **让每次工具调用都落在最难的路径上**：`max_connections_per_account: 1`、`dormant_ttl_sec: -1`。这样每段对话的第 1 次工具调用在新会话上，第 2、3 次在导入的会话上（日志里 `path=new` / `path=import reason=closed detail=headroom`）。
- **对话内容**：系统提示要求每轮只调用一次 `echo_probe(token)`（原样返回 token）。每段对话依次请求 `alpha`、`bravo`、`charlie` 三次，每次工具结果回传后再进入下一轮。模型均为 `quick-sonnet-5.5`。
- **观测**：实验实例把 Quick 发来的 `tool_start`、`tool_result`、`tool_call`、`permission_request` 帧原样写入运行日志。
  - 第一次就成功：一次请求里第一个 `echo_probe` 工具结果就是 `status=complete`。
  - 绕路：`status=error` 的 `echo_probe` 结果，以及 `load_skill`。
  - 送达：客户端收到 `tool_calls`。

## 3. 第一轮：三组各 3 次工具调用

| 组 | 字段 | `permission_request` | 每次调用在 Quick 内部的过程 | 送达客户端 | 输出 token |
| :--- | :--- | :---: | :--- | :---: | :---: |
| A | 不加 | 0 | `Unknown tool` → `load_skill` → 重试成功 | 3/3 | 400 |
| B | `pre_approved_tools`（本会话所有工具别名） | 0 | 与 A 相同 | 2/3（第 1 次模型失败后放弃） | 404 |
| C | `preload_skills: ["quick2api"]` | 0 | 第一次就成功 | 3/3 | 323 |

所有成功的工具结果都带 `approval_source=automode_grant`，失败的带 `human_pps_grant` 和 `Unknown tool`。`pre_approved_tools` 不改变这两者，到这里就排除了。样本太小，第二轮只比较 A 和 C。

## 4. 第二轮：A、C 交替，每组 7 段对话

两个实例同时运行，用同一个账号、同样的配置，唯一区别是 C 加 `preload_skills`。对话按 A C / C A / A C … 交替执行，时间段和账号状态对两组影响相同。

| 指标 | A 不加 | C 加 `preload_skills` |
| :--- | :---: | :---: |
| 工具调用请求 | 21 | 18（另有 1 段对话第一个请求就因网络错误失败，见第 8 节） |
| **送达客户端** | **14/21（67%）** | **18/18（100%）** |
| 第一次就成功 | 1/21 | 18/18 |
| Quick 内部失败的 `echo_probe` | 18 | 0 |
| `load_skill` | 14 | 0 |
| `permission_request` | 0 | 0 |
| 每轮延迟，中位数 / 平均 | 14.7 / 14.5 秒 | 13.0 / 13.1 秒 |
| 输出 token 合计 | 2429 | 1564（−36%） |

A 组没送达的 7 次分布在 3 段对话里：第 1 段的第 1 次，第 2、5 段的全部 3 次。模型一旦放弃，同一段对话后面会接着放弃，还会写出“纠正我之前的回复：我其实没调用工具”之类的文字。C 组没有出现一次绕路。

显著性（Fisher 精确检验，双侧）：

| 比较 | 单位 | p |
| :--- | :--- | :---: |
| 送达率 14/21 对 18/18 | 请求 | 0.0096 |
| 第一次就成功 1/21 对 18/18 | 请求 | 3×10⁻¹⁰ |
| 出现绕路的对话 7/7 对 0/6 | 对话 | 0.0006 |
| 丢失工具调用的对话 3/7 对 0/6 | 对话 | 0.19 |

同一段对话里的请求不独立，按对话算更保守。按对话算，“预加载消除绕路”是确定的；“预加载防止丢失工具调用”方向一致（A 3/7，C 0/6），但单看对话数还不够显著，主要证据是请求级的 0.0096 和放弃机制本身（只有绕路才会导致放弃）。

## 5. 解释

- Quick 的工具门控在技能上，不在权限上：注册的工具早已自动批准，`permission_request` 极少出现，所以 `pre_approved_tools` 无事可做。
- `preload_skills` 让技能在这一轮开始前就加载好，模型第一次就用对工具名，失败和 `load_skill` 都不再发生，模型也就没有机会放弃。
- 延迟改善不大（约 1.4 秒/轮），因为绕路的两步在 Quick 内部完成，比一轮模型调用快得多；输出 token 减少主要来自 A 组失败后写的解释文字。

## 6. 实现

- `internal/quick/tools.go`：`preloadedSkills` 由 connector 名去掉 `mcp__` 前缀得到（`quick2api`）。改 connector 名时技能名随之改变，不会两处不一致。
- `internal/quick/conversation.go` 的 `userMessage`：会话注册了工具时，每条 `user_message` 带上 `preload_skills: ["quick2api"]`；没有工具的会话不带，因为那时设备上没有这个技能。
- `internal/quick/conversation_test.go`：带工具的轮次断言带了这个字段，不带工具的轮次断言没带。
- 分帧时估算消息大小用的模板（`staging.go` 的 `buildUserMessageFrame`）不含这个字段。它只多约 30 字节，在离 Quick 上限约 2 KB 的余量之内。
- 没有加配置开关：最坏情况是 Quick 以后忽略这个字段，行为退回到现在，不会更差。如果 Quick 将来拒绝这个字段，去掉上面那三行即可。

## 7. 复现

实验用的两处临时改动（未提交）：

```go
// conversation.go readLoop：在 batch = append(batch, inbound{...}) 之前
switch envelope.Type {
case "tool_start", "tool_result", "tool_call", "permission_request":
	log.Printf("[exp] inbound %s raw=%s", envelope.Type, truncate(string(frame.RawJSON), 400))
}

// conversation.go userMessage：在 c.write(...) 之前
if os.Getenv("Q2A_EXP_PRELOAD") == "1" && c.registry != nil && !c.registry.empty() {
	payload["preload_skills"] = []string{strings.TrimPrefix(connectorName, "mcp__")}
}
```

第一轮的 B 组另用 `Q2A_EXP_PREAPPROVE=1` 把 `c.registry.aliases` 的全部别名写进 `pre_approved_tools`。

驱动脚本用 `/v1/chat/completions`（非流式）跑第 2 节的对话，每次请求输出一行 JSON：组别、对话号、序号、延迟、是否收到 `tool_calls`、`finish_reason`、输出 token。统计时把这些记录与实验实例日志里的 `[exp]` 帧对照。实现合入后，C 组的行为就是默认行为，要复现 A 组需要临时去掉第 6 节的三行。

## 8. 实验中遇到的问题

- **账号额度**：第二轮第一次运行选的账号月度额度已用完（`monthly_percent=100`），第一个请求就返回 429，账号进入冷却，之后全部 429。用 `quick2api doctor -online` 查过额度后，换成月度用量 47% 的账号重跑，本文数据全部来自重跑。
- **网络错误**：C 组第 6 段对话的第一个请求在建立会话时请求 `user-info`，连接异常断开，返回 502，与 `preload_skills` 无关。驱动脚本遇错即结束该段对话，所以 C 组少 3 次请求。
- **配置写错**：第一次启动时实验配置里的管理密码写成了 `key=value`，YAML 解析失败；改成 `key: value` 后正常。

## 9. 未覆盖的情况

- **复用会话**：实验刻意让每次调用都落在新建或导入的会话上。生产环境里大约一半的尝试复用已加载技能的会话，那部分本来就不会失败，所以整体收益小于 67% → 100%。生产日志看不到 Quick 内部的绕路，无法直接统计生产中的发生率。
- **只测了一个模型**（`quick-sonnet-5.5`）和一种工具（无参数歧义的 `echo_probe`），没测 `quick-opus-5.5` 和复杂工具集。
- **字段没有官方文档**：这个字段名来自对 Quick 协议的观察，Quick 随时可能修改或忽略它。
- **样本量**：每组 7 段对话，足以确定“消除绕路”，不足以精确估计放弃率。
- **后续调查**：上线后发现仍有一部分新建和导入的会话没有装上技能（Quick 不发 `aqe_preload_complete`），失败率、时序、同会话补装和同时开两个会话等实测见 [`preload-miss-investigation.md`](preload-miss-investigation.md)。第一条说的“生产日志看不到 Quick 内部的绕路”，在那里用 `skill_preload_missing` 日志补上了一部分。

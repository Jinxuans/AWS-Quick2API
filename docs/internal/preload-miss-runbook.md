# 技能预加载失败排查手册

> v1.6.0 起，第 5 节回放实例用到的调参项（`max_connections_per_account`、`session_ttl_sec`、`dormant_ttl_sec`、`warm_spare_sec`、`quota_stop_percent`、`cloud_skills_auto_disable` 等）已停用，写了也不生效，其中 `cloud_skills_auto_disable: false` 会让启动失败。需要这些条件复现时，用 v1.5.x 的程序。固定的行为见 README「固定行为」。

配套文档：[`preload-miss-investigation.md`](preload-miss-investigation.md)（原因、证据和实验记录）。本文只写“遇到问题怎么查、怎么验证”，所有结论的依据和样本量在那份文档里，引用写成“调查 §N”。

时间一律 +08:00。账号在文档里只写简称，不写邮箱和完整 ID。

## 0. 已知原因和当前状态

| 原因 | 现象 | 状态 | 依据 |
| :--- | :--- | :--- | :--- |
| 检查被全局停用 | 200，但回复是“工具不可用”的文字；日志里 `client tools not confirmed ... enforced=false` | 已修（`b5ce65a`），没部署到线上验证 | 调查 §11、§12 |
| 客户端回传的历史多了 `"..."` 文本块，会话键对不上 | 第一轮成功，第二轮起每轮 `import / unknown_parent`，又重新装技能 | 已修（`ea87de2`），没部署到线上验证 | 调查 §12 |
| 账号里堆积的设备记录 | 首轮装不上的比例很高（线上账号 95%–100%），新账号 0%；清理后明显好转 | **强相关，机制没找到**；网关现在关闭会话时也会注销无工具会话自动建的记录（2026-12-18 单账号验证，未部署线上验证） | 调查 §16–§18、§20 |
| Quick 一侧随机不装技能 | 失败成片、换账号和模型看不出规律；失败的会话没有 `aqe_preload_complete` | 网关修不了，只能重试或换账号 | 调查 §3 |

“已修”只指代码改了、测试过。线上部署后的效果还没人看过。

## 1. 现象 → 先查什么

| 现象 | 先查 |
| :--- | :--- |
| 502，消息 `... gave up after 3 retries`（`skill_preload_missing`） | §2 统计失败率；失败率很高就转 §4 看账号的设备记录 |
| 200，内容是“工具不可用”或模型说调用不了工具 | 日志里有没有 `enforced=false`（旧版本）；有就是停用逻辑，升级到 `b5ce65a` 之后。没有就按 §3 看会话有没有被复用 |
| 第一轮成功，之后每轮都慢、都 `import` | §3 会话键对不上 |
| 一串 `connection_limit`、`all connections ... are in use` | 不是装载问题：账号的连接名额被别的客户端占了（默认上限 5）。别拿这类请求算失败率 |
| 429 `no upstream capacity is available right now`（日志里记录账号冷却） | 账号额度冷却，用 `profile/usage` 看额度（§5） |
| 新账号一切正常、老账号几乎全失败 | §4 |

## 2. 统计首轮装载失败率

`attempts.py`：对本地日志（`data/logs/sessions/**/*.jsonl`，或从 `/admin/logs/export` 下载的 zip 解压后的 `requests/` 目录）统计带工具的新建或导入会话的首轮结果，按账号和按小时。连接名额、网络等其他失败不算装载结果。

```python
# attempts.py —— python attempts.py [日志目录，默认 data/logs/sessions]
import collections, datetime, glob, json, sys

root = sys.argv[1] if len(sys.argv) > 1 else "data/logs/sessions"
tz = datetime.timezone(datetime.timedelta(hours=8))
by_acct = collections.defaultdict(lambda: [0, 0])    # 账号 -> [尝试数, 没装上]
by_hour = collections.defaultdict(lambda: [0, 0])    # 小时 -> [尝试数, 没装上]
for f in glob.glob(root + "/**/*.jsonl", recursive=True):
    if ".content." in f or f.endswith("index.jsonl"):
        continue
    tools, start = {}, {}
    for line in open(f, encoding="utf-8", errors="ignore"):
        try:
            e = json.loads(line)
        except ValueError:
            continue
        t, r = e.get("type"), e.get("req")
        if t == "turn_start":
            tools[r] = e.get("tools", 0)
        elif t == "attempt" and tools.get(r) and e.get("path") in ("new", "import"):
            start[(r, e["n"])] = (e["t"], e.get("account", "?"))
        elif t == "attempt_end" and (r, e.get("n")) in start:
            code = (e.get("error") or {}).get("code")
            if not e.get("ok") and code != "skill_preload_missing":
                continue
            ts, acct = start[(r, e["n"])]
            miss = 0 if e.get("ok") else 1
            hour = datetime.datetime.fromtimestamp(ts / 1000, tz).strftime("%m-%d %H:00")
            for table, key in ((by_acct, acct[-30:]), (by_hour, hour)):
                table[key][0] += 1
                table[key][1] += miss
for title, table in (("按账号", by_acct), ("按小时", by_hour)):
    print(title)
    for k in sorted(table):
        n, m = table[k]
        print(f"  {k:32} {m:4}/{n:4} 没装上 = {100 * m / n:3.0f}%")
```

注意：

- 旧版本（`b5ce65a` 之前）停用后放行的会话，在这里会被算成“装上”。看 `runtime.log` 里的 `enforced=false` 确认。
- 一个请求最多 4 次尝试（首次加 3 次重试），所以“尝试”的失败率比“请求”的失败率高。
- 统计的是首轮，复用、recap、接回的会话不会失败（调查 §2）。

## 3. 会话键对不上（第二轮起每轮 import）

网关用“历史内容的哈希”找池里的会话。第 N 轮结束时记下的键（`turn_end.key`）要等于第 N+1 轮请求的 `turn_start.parent`。对不上就走 `import / unknown_parent`。

1. 在请求日志里找出一对：上一轮 `turn_end.key` 和下一轮 `turn_start.parent`，两个值前后 8 位对一下。
2. 用管理接口取这两轮请求的原文：`GET /admin/requests/content?id=<req>`（需要管理 key，且 `request_log_content` 不是 `off`）。
3. 把原文的助手消息按下面的方式重算哈希，看是上一轮记的那种（只有 `tool_use`），还是客户端回传的那种（多了文本块）。哪种重算出 `parent`，就是客户端回传的形状。

```python
import hashlib, json

def gojson(o):          # 和 Go 的 json.Marshal 一致：键排序、紧凑、转义 < > & U+2028/9
    s = json.dumps(o, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
    return (s.replace("<", "\\u003c").replace(">", "\\u003e").replace("&", "\\u0026")
             .replace("\u2028", "\\u2028").replace("\u2029", "\\u2029"))

def key(system, messages):      # 请求日志里的 key / parent 用 identity="" model=""
    return hashlib.sha256(gojson({"identity": "", "model": "", "system": system, "messages": messages}).encode()).hexdigest()

# messages 的格式（和 chat.canonical 一致）：
#   {"role": "user",      "blocks": [{"type": "text", "text": "..."}]}
#   {"role": "assistant", "blocks": [{"type": "tool_use", "id": "...", "name": "read", "input": {...}}]}
#   {"role": "user",      "blocks": [{"type": "tool_result", "tool_use_id": "...", "is_error": False,
#                                      "content": [{"type": "text", "text": "..."}]}]}
```

这个函数要和 `internal/chat/chat.go` 的 `canonical`、`Normalize` 保持一致；改了那里要同步。`ea87de2` 之后 `Normalize` 会先丢掉 `"..."`，所以重算时也要先丢。

2026-12-02 的事故里：`system` 取原文的系统提示，消息是 [用户文本, 助手 `tool_use`]。只有 `tool_use` 重算出 `e77315d3…441ccb95`（网关记的），在 `tool_use` 前加一个 `"..."` 文本块重算出 `26e67fdf…431620c2`（客户端回传的 `parent`），两个值都精确对上。

## 4. 账号里的设备记录：盘点和清理

做这一步之前先读调查 §16–§18：相关性很强、两个账号的清理对照也一致，但机制没证实，清理是对线上账号的删除操作。

### 4.1 前提

- 访问令牌要有效。脚本不刷新令牌，让网关刷新（账号要启用）。令牌 1 小时过期。
- 列设备用 `eventType: listOutposts`，不是 `invokeAgent` 的 `api/outposts`（云端返回 500）。
- 删除用 `eventType: unregisterOutpost`，请求体 `{"outpostId": "..."}`，成功返回 `{"status": "ok"}`。
- 接口按账号身份限流（429）。固定每条间隔 1 秒，遇 429 退避 30 秒起翻倍，连续 12 次就停。这个节奏下清理 1845 条和 1964 条都是 0 次限流，实测每条约 2.2 秒。间隔 0.05 秒时 257 次里 28 次被限。
- 线上网关也在用这个账号。清理期间别人的会话会占名额，你的测试可能被 `connection_limit` 挡住。

### 4.2 规则（只删这些）

同时满足：状态 `OFFLINE`；`lastSeenAt` 距今超过 60 分钟；名字以 `Quick2API ` 开头，或名字等于自己的 ID 且没有任何能力。其余一律保留：名为 `device` 的官方设备、`ONLINE` 的、别的名字的、最近 60 分钟内出现过的。

### 4.3 脚本

`outposts.py`：默认只盘点，不删。`--audit 文件` 把可删记录的 ID 和名字写到审计文件；`--apply 审计文件` 只删审计文件里、并且现在仍满足规则的记录。

```python
# outposts.py —— 盘点和清理一个账号的设备记录。默认只盘点，不删除。
#   python outposts.py <账号ID片段>                       盘点
#   python outposts.py <账号ID片段> --audit audit.json    盘点，并把可删记录写到 audit.json
#   python outposts.py <账号ID片段> --apply audit.json    只删 audit.json 里且仍满足规则的记录
# 只读账号文件里的访问令牌，不刷新、不写回。依赖：Python 3.9+，只用标准库。
import argparse, collections, glob, json, sys, time, urllib.error, urllib.request, uuid

HOUR_MS = 3600 * 1000


class Account:
    def __init__(self, accounts_dir, key):
        self.dir, self.key = accounts_dir, key
        self.get()

    def get(self):                   # 每次调用前重读：网关会在后台刷新令牌
        hits = []
        for f in glob.glob(self.dir + "/*.json"):
            a = json.load(open(f, encoding="utf-8"))
            if self.key in a["id"]:
                hits.append(a)
        if len(hits) != 1:
            sys.exit(f"账号片段 {self.key!r} 匹配到 {len(hits)} 个账号，需要恰好 1 个")
        if hits[0]["access_token_expiry"] - time.time() < 60:
            sys.exit("访问令牌已过期或不足 1 分钟：让网关刷新（账号要启用），这里不会刷新")
        return hits[0]


def unq(v):                          # qbs-event 的响应有时是 JSON 字符串套 JSON
    for _ in range(3):
        if isinstance(v, str):
            try:
                v = json.loads(v)
            except ValueError:
                break
    return v


def call(acct, kind, payload):
    body = json.dumps({"eventType": kind, "eventBody": {kind: payload}}).encode()
    last = None
    for i in range(5):               # 个别租户偶发 SSL EOF，退避重试
        a = acct.get()
        req = urllib.request.Request(
            a["tenant_url"].rstrip("/") + "/integration/quick-work/qbs-event", data=body,
            headers={"Content-Type": "application/json", "Authorization": "Bearer " + a["access_token"],
                     "x-amzn-qs-internal-trace-id": str(uuid.uuid4())})
        try:
            r = urllib.request.urlopen(req, timeout=45)
            return r.status, json.loads(r.read())
        except urllib.error.HTTPError as e:
            try:
                return e.code, json.loads(e.read())
            except ValueError:
                return e.code, {}
        except (urllib.error.URLError, ConnectionError, TimeoutError) as e:
            last = e
            time.sleep(1.5 * (i + 1))
    raise last


def list_all(acct):
    items, token, seen = [], None, set()
    for _ in range(300):
        payload = {"maxResults": 100}
        if token:
            payload["nextToken"] = token
        s, o = call(acct, "listOutposts", payload)
        if s == 429:
            time.sleep(30)
            continue
        if s != 200:
            sys.exit(f"listOutposts 失败：HTTP {s} {(o.get('errorMessage') or '')[:100]}")
        r = unq(o["eventResponse"]["listOutpostsResponse"])
        new = [x for x in r.get("items", []) if x["id"] not in seen]
        if not new:
            break
        seen.update(x["id"] for x in new)
        items += new
        token = r.get("nextToken")
        if not token:
            break
    return items


def kind(o):
    name, caps = o.get("name", ""), o.get("capabilities") or []
    if name.startswith("Quick2API "):
        return "gateway"
    if name == o["id"]:
        return "uuid-空" if not caps else "uuid-有能力"
    return "官方设备" if name == "device" else "其他"


def deletable(o, now_ms):
    return (o.get("status") == "OFFLINE" and now_ms - o.get("lastSeenAt", now_ms) > HOUR_MS
            and kind(o) in ("gateway", "uuid-空"))


def main():
    p = argparse.ArgumentParser()
    p.add_argument("key", help="账号 ID 的一段，必须只匹配一个账号")
    p.add_argument("--accounts", default="data/accounts", help="账号目录（默认 data/accounts）")
    p.add_argument("--audit", help="把可删记录的 ID 和名字写到这个文件")
    p.add_argument("--apply", metavar="AUDIT", help="按审计文件删除；不加这个选项就不会删任何东西")
    p.add_argument("--gap", type=float, default=1.0, help="每条删除之间的间隔秒数（默认 1，别调小）")
    args = p.parse_args()
    acct = Account(args.accounts, args.key)

    items = list_all(acct)
    now = int(time.time() * 1000)
    todo = [o for o in items if deletable(o, now)]
    print(f"共 {len(items)} 条记录；可删 {len(todo)} 条；保留 {len(items) - len(todo)} 条")
    for (k, st), n in sorted(collections.Counter((kind(o), o.get("status")) for o in items).items()):
        print(f"  {k:10} {st:8} {n}")
    if args.audit:
        json.dump([{"id": o["id"], "name": o["name"], "kind": kind(o), "lastSeenAt": o.get("lastSeenAt")} for o in todo],
                  open(args.audit, "w", encoding="utf-8"), ensure_ascii=False)
        print("审计文件已写：", args.audit)
    if not args.apply:
        return

    audit = {x["id"] for x in json.load(open(args.apply, encoding="utf-8"))}
    todo = [o for o in todo if o["id"] in audit]
    keep_ids = {o["id"] for o in items} - {o["id"] for o in todo}
    print(f"按审计文件将删除 {len(todo)} 条（约 {len(todo) * (args.gap + 1.2) / 60:.0f} 分钟）。5 秒后开始，Ctrl-C 取消。")
    time.sleep(5)
    backoff, in_row, done, failed, i = 30, 0, 0, 0, 0
    while i < len(todo):
        s, r = call(acct, "unregisterOutpost", {"outpostId": todo[i]["id"]})
        if s == 429 or "throttl" in (r.get("errorMessage") or "").lower():
            in_row += 1
            if in_row >= 12:
                print("连续 12 次被限流，停止。已删", done, "条")
                return
            print(f"被限流，{backoff} 秒后重试（第 {in_row} 次）")
            time.sleep(backoff)
            backoff = min(backoff * 2, 300)
            continue
        in_row, backoff = 0, 30
        resp = unq((r.get("eventResponse") or {}).get("unregisterOutpostResponse"))
        if s != 200 or not (isinstance(resp, dict) and resp.get("status") == "ok"):
            failed += 1
        done += 1
        i += 1
        if done % 50 == 0:
            print(f"  已删 {done}/{len(todo)}，失败 {failed}")
        time.sleep(args.gap)
    after = {o["id"] for o in list_all(acct)}
    print(f"完成：删除 {done} 条，失败 {failed} 条")
    print("核对：审计名单里仍在的", len([o for o in todo if o["id"] in after]), "条；决定保留的、现在不见了的",
          len([i for i in keep_ids if i not in after]), "条（应为 0；在线的记录可能被它自己的会话注销）")


main()
```

### 4.4 清理之后

- 清理不是一劳永逸：`d860` 在清理并复测后约 1.5 小时内又长出约 20 条（线上网关和测试共同造成）。
- 想知道有没有效，用 §5 的对照做法，别只看清理前后一次。

## 5. 验证：A/B 实验的做法和红线

目标：回答“改了某个东西，首轮装载成功率有没有变”。调查 §14、§17 是两次完整的例子。

### 5.1 红线（这些都踩过）

1. **每个账号一次只能有一个实例用。** 同账号的两个实例会抢连接名额（默认上限 5），官方桌面端、网页版、线上网关也占名额，抢到的就是 `connection_limit`，数据作废。
2. **先读额度再设额度保护。** `GET profile/usage`（`invokeAgent`，`_method=GET`）返回 `monthly.percent` 和 `session.percent`。`quota_stop_percent` 设得比账号当前月度用量还低，所有请求会在 0.02 秒内 429。免费试用月度总额 600，会话额度满了账号会冷却几小时。
3. **月度超过约 80% 或会话超过 85% 的账号不要测。** 实验会把额度跑光，而线上也在用同一个账号。
4. **副本不带刷新令牌。** 把账号文件复制到实验实例的 `data/accounts/`，去掉 `refresh_token`、`client_secret` 和 `disabled`：副本不可能轮换主库里的令牌。让主网关把令牌刷新到至少 25 分钟再起实例。主库里账号文件的 `disabled` 不要改。
5. **用正常方式停实例**（Windows：`CREATE_NEW_PROCESS_GROUP` 起，`CTRL_BREAK_EVENT` 停；Linux：`SIGINT`），强行结束进程不会注销设备。测完删账号副本。
6. **每个阶段自己停。** 驱动脚本连续 3 次 429 就退出。
7. **别用“请求成功”判断装载。** 用实例日志里每次尝试的 `attempt_end`：`ok` 是装上，`error.code == "skill_preload_missing"` 是没装上，其余（`connection_limit`、`stream_closed`、`upstream_error`）不算。

### 5.2 实例配置

```yaml
listen_addrs:
  - 127.0.0.1:19111          # 每个实例一个端口
data_dir: data
api_keys:
  - exp9-key
refresh_lead_sec: 300
quota_refresh_sec: 60
quota_stop_percent: 92        # 要高于账号当前月度用量；先读 profile/usage
request_log_content: "off"
cloud_skills_auto_disable: false
max_connections_per_account: 2
max_sessions_per_account: 1
session_ttl_sec: 3
dormant_ttl_sec: -1
warm_spare_sec: -1
queue_wait_sec: 60
```

### 5.3 请求

每个请求是一个新对话、一个工具，用时间戳避开回复缓存，`/v1/messages` 流式：

```json
{"model": "quick-balanced", "max_tokens": 300, "stream": true,
 "system": "You must call the read_file tool to read any file the user names. Never answer without calling it.",
 "tools": [{"name": "read_file", "description": "Read a file",
            "input_schema": {"type": "object", "properties": {"path": {"type": "string"}}, "required": ["path"]}}],
 "messages": [{"role": "user", "content": "[<时间戳>] Please read the file a.go"}]}
```

每个账号一个线程，各发 10 个。要模拟 omp 的失败请求形状（12 个工具、约 31 KB 系统提示、导入历史、助手消息带 `"..."`），见调查 §15 的 E12。

### 5.4 对照流程

1. 选两个同类型、近期失败率相近的账号，读额度，确认都低于红线。
2. 基线：两个账号各 10 个请求。要求两边基线都明显失败（比如至少 30%）；基线本身几乎全成功就停，没有可比的信号。
3. 只对处理组做干预（清理、改网关变体……），对照组什么都不动。
4. 复测：同样的请求，同样的数量，尽量在同一个时段。
5. 统计每次尝试的 `hit` / `skill_preload_missing`，用 Fisher 精确检验比较前后；同期的对照组是“时段有没有变”的参照。两边一起变好，说明是时段，不是干预。
6. 想确认因果，再对原来的对照组做同样的干预，看它是不是也变好（调查 §17 的做法）。
7. 每组 10 个请求只能发现很大的差别（比如从 10% 到 90%），小差别要更多样本和更多额度。

## 6. 附：抓官方桌面端

做法和官方链路的细节见调查 §13。要点：

- 桌面端没在运行时，用 `--remote-debugging-port=9333 --remote-debugging-address=127.0.0.1` 启动，抓完关掉。
- 连渲染进程的 CDP，开 `Network` 域，监听 WebSocket 帧。出站帧是 `rawInputEvent`，内层是 base64 的 JSON；入站是 AWS event-stream，负载里还有一层 base64。
- 本机设备端（8780）要认证，别取令牌，被动监听渲染进程对它的请求和响应就够了。
- 所有写盘的字符串先过脱敏，写完扫一遍。
- 网页版是另一套协议（CBOR，`WEB_EXPERIENCE`，`outpostId=web0`），只能当参考。

## 7. 其他实验里踩过的坑

- 从 `git archive` 导出的目录构建的程序，启动时打印的提交号是外层仓库的 HEAD，不是导出的版本。看源码确认。
- Windows 上后台长任务用 `Start-Process -RedirectStandardOutput`；bash 里 `nohup ... &` 经常丢输出。
- 长等待别在前台命令里睡，用后台监视；监视任务超时只表示它自己超时了，不表示被监视的进程结束了，要再看进程。
- 分析写成磁盘上的脚本，不要依赖会话里的变量（内核会崩）。
- 个别租户 `listOutposts` 偶发 `SSL: UNEXPECTED_EOF`，重试即可。
- 实验副本的实验钩子（读 `exp_mode` 文件切换变体）在 `tmp/exp9/exp/internal/quick/exp_mode.go`，`tmp/` 被 `.gitignore` 忽略，清理后会消失；变体的做法见调查 §14。

package config

// defaultComments describe keys for the console's settings page when
// config.yaml has no comment above them (a key not in the file shows its
// default). A comment in the file wins. They follow config.example.yaml.
var defaultComments = map[string]string{
	"max_effort_request_timeout_sec": "思考强度为 max（含 xhigh）的请求的最大超时（秒），取它与 request_timeout_sec 的较大值；< 0 时同样用 request_timeout_sec。" +
		"max 的推理可能跑过 10 分钟。反代的 proxy_read_timeout 和 new-api 的渠道超时要不小于它。保存即生效。",
	"isolation_sweep_sec": "定期删除每个账号的 Agent Files（跨对话保留的文件，同账号的客户互相读得到）、并在出现 Quick 从对话里提取的记忆时重置记忆的" +
		"间隔秒数（默认 1800，最小 300）；模型用过 Quick 自带工具的那一轮结束几秒后也会检查该账号。< 0 关闭。清空的文件夹会留下。",
	"client_version":   "向 Quick 报告的桌面客户端版本（登录链接和对话帧），形如 1.2.4759。Quick 按版本开放协议功能，改后新发的帧即生效。",
	"alert_trial_days": "账号的免费试用在这么多天内到期时告警，0 关闭。到期后账号不再有额度，月度重置也不会恢复。",
	"public_base_url": "对外地址，如 https://quick.example.com：控制台的「客户端接入」用它生成可直接粘贴的 Claude Code / Codex / OpenAI 配置。" +
		"留空则用管理员浏览器访问控制台时的协议和主机（本机反代透传 https 时按 https）；填了就不要带结尾斜杠或查询参数。",
	"client_ip_header": "只在直连对端属于 trusted_proxies 时采信的转发头，默认 X-Forwarded-For：从右往左读，跳过 trusted_proxies 里的跳，" +
		"第一个不受信的跳就是客户端；空跳或无法解析的跳按对端计算，其它转发头（如 X-Real-IP）一律不采信。" +
		"反代只设 X-Real-IP 而不转发 X-Forwarded-For 时填 X-Real-IP。allowed_ips、登录限流和请求日志都按这个地址匹配，保存即生效。",
	"warm_spare_sec": "提前拨好备用连接，供新对话直接使用，省掉拨号耗时；未使用超过该秒数则关闭。" +
		"数量随新对话的到达速率自动增减（至少 1 条），只占用账号的空闲名额，连接满时让位于真实请求。< 0 关闭。",
	"warm_spare_max": "同时持有的备用连接数上限；0 表示只按到达速率自动决定。调低会立即关闭多出的（最旧的先关）。",
	"pending_tool_retire_sec": "等待客户端回传工具结果的会话占着连接，超过该秒数后，账号需要连接时就把它退役（先停止生成再删除），" +
		"之后才到的工具结果会导入历史续接。默认 240（线上 99.6% 的工具结果在此之前回来），< 0 从不为腾连接退役。" +
		"同一个推理 Key 的客户端重发同一请求、改写那条消息或在别处接着聊下去时，会话随即退役，不等这个时限。",
	"enforce_max_tokens": "默认关闭。Quick 不理会请求里的 max_tokens / max_completion_tokens / max_output_tokens，回复可能超出客户端要的长度。" +
		"开启后网关估算回复正文的 token 数（每个中日韩字符算 1 个，其余约 4 字节 1 个；思考过程和工具调用不算），到了上限就像停止序列一样停止生成，" +
		"并按各协议报告到达上限（length / max_tokens / incomplete）。工具调用总是完整送出，不会被截断。",
	"experiment_percent": "实验分组：开着的实验（device_pool、staging_mode import、quick_system_prompt、prompt_affinity_sec）只用在这一比例的账号上（0–100，默认 100 即全部）。" +
		"账号按 sha256(账号 ID) % 100 固定分组，小于该值的是实验组（exp），其余是对照组（ctl）；请求日志每次尝试和账号详情都标出分组。" +
		"做对比时开一个实验、设为 50，在同一时段比较两组。见 README「实验分组」。",
	"staging_mode": "实验，默认 frames。新建或导入的会话里一帧装不下的消息怎么分段送达：frames 每段都作为一条用户消息发出、由模型回 OK；" +
		"import 把前面的段连同历史一起导入（每段后补一条 OK 回复），只发最后一段，省掉多出的模型调用和重复写入的缓存。" +
		"带附件、紧跟工具结果、复用或接回的会话仍按 frames。对比方法见 README「实验：分段导入」。",
	"device_pool": "实验，默认关闭。开启后每个账号的对话轮流使用一组固定的虚拟设备（数量等于每账号连接上限，同一时间只给一个对话用），" +
		"不再每个对话新建一个，让带同样工具的新对话有机会读到之前对话写下的提示词缓存。休眠会话保留自己的设备；设备在对话结束后不注销，" +
		"每次租用都重新登记工具。关闭只影响之后的对话。开启前后对比带工具首轮的缓存读取、首轮技能装载落空率和设备记录数。",
	"prompt_affinity_sec": "不带工具的新对话优先发往该秒数内用同样系统提示词和档位服务过的账号，那里的提示词缓存还在，可省下缓存写入；" +
		"该账号必须有空闲连接且可用（冷却、配额停用照常生效），备用连接也优先拨在这些账号上。0 或 < 0 关闭（默认），建议 300。",
	"reply_cache_sec": "重复的简短请求（问候、一行算术探测）直接用内存里的回复应答，不占用 Quick 会话。" +
		"该值是回复的保留秒数（从上一次由 Quick 确认起算），0 或 < 0 关闭（默认），建议 3600。" +
		"只缓存单条纯文本、无工具、无图片的请求；含时间、天气、随机等内容的不缓存；没有可用账号时不命中。",
	"reply_cache_probe_sec": "缓存的回复距上次确认超过该秒数后，下一个相同请求重新发给 Quick 确认（成功则刷新，失败则丢弃），避免上游故障被缓存掩盖。0 用默认 600；< 0 从不重新确认。",
	"reply_cache_variants":  "同一请求保留的不同回复数，命中时轮换。<= 0 用默认 3。",
	"reply_cache_max_chars": "缓存的请求文本上限（字符），更长的请求不缓存。<= 0 用默认 200。",
	"reply_cache_entries":   "缓存的请求条数上限，最久未用的先淘汰；纯内存，重启后清空。<= 0 用默认 512。",
	"preload_demote_sec":    "首轮没装上客户端工具的会话，对所在账号的不利影响按这个半衰期（秒）衰减；没装上的比例越高，该账号分到的新对话越少（最少保留 5%，仍会被抽到，好转后自动恢复）。最小 60，< 0 关闭。",
	"outpost_cleanup_sec": "定期删除每个账号里已确认无用的设备记录（离线超过 1 小时、名字以 Quick2API 开头或为空的记录，每条间隔 1 秒，遇限流退避）。" +
		"这些记录越多，新会话装不上客户端工具的比例越高（见 docs/preload-miss-investigation.md）。默认 1800（30 分钟），最小 300，< 0 关闭。",
	"outpost_cleanup_dry_run":  "只在日志里记录会删除哪些设备记录的数量，不实际删除。先用它确认，再关闭。控制台里手动点的清理不受它影响。",
	"outpost_cleanup_parallel": "同时清理几个账号的设备记录（1–16）。删除接口按账号限流，不同账号互不影响，所以账号多时并行能成倍缩短一轮的时间；单个账号仍是每条约 2 秒。后台定期清理和控制台批量清理都用这个值。",
	"quick_system_prompt": "实验，默认留空（不发送）。非空时每条 user_message 都带上这个 system_prompt 字段：Quick 用它代替自带系统提示里约 6.8k token 的人设 / surface 片段，" +
		"模型读不到它的内容，网关自己的指示仍在 custom_prompt 里。最长 4096 字节。开启前后对比每轮输入 token、首轮技能装载落空率、工具调用一次成功率和身份说明的遵守情况。",
	"redact_account_identity": "把回复里出现的账号身份换成中性占位：邮箱（及 8 个字符以上的邮箱用户名）换成 user@example.com / user，显示名（两个词以上或 6 个字符以上）换成 the user，" +
		"AWS 账号 ID 换成 000000000000，QuickSight 用户 ARN 换成占位 ARN。作用于正文、思考过程和工具调用参数，流式与非流式都生效。默认开启。",
}

// DefaultComment is the built-in description of a key, or "".
func DefaultComment(key string) string { return defaultComments[key] }

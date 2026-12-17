package config

import "strconv"

// defaultComments describe each key on the console's settings page. They
// describe this version, so the comments a file written for an older one
// carries (which may name retired keys or old behavior) are not shown; the
// file keeps them. They follow config.example.yaml.
var defaultComments = map[string]string{
	"listen_addrs": "监听地址，可同时监听多个网卡/端口（如本机回环 + Docker 网桥）。",
	"tls_cert_file": "内置 HTTPS 的证书链路径，与 tls_key_file 成对设置；两者都设置时所有监听地址改用 HTTPS（最低 TLS 1.2）。" +
		"写相对路径时按配置文件所在目录解析；前面已有 Nginx 等反向代理时留空。换证书后重启生效。",
	"tls_key_file": "内置 HTTPS 的私钥路径，见 tls_cert_file。",
	"trusted_proxies": "可信反向代理的 IP / CIDR 列表：只有直连对端在列表里时，才相信它传来的 client_ip_header、X-Forwarded-Proto 和 X-Forwarded-Host。" +
		"默认只信任本机回环；Docker 里 Nginx 在宿主机上时，只加 compose 网络的网关地址，不要加整个网段。",
	"client_ip_header": "只在直连对端属于 trusted_proxies 时采信的转发头，默认 X-Forwarded-For：从右往左读，跳过 trusted_proxies 里的跳，" +
		"第一个不受信的跳就是客户端；空跳或无法解析的跳按对端计算，其它转发头（如 X-Real-IP）一律不采信。" +
		"反代只设 X-Real-IP 而不转发 X-Forwarded-For 时填 X-Real-IP。allowed_ips、登录限流和请求日志都按这个地址匹配。",
	"data_dir": "数据目录：账号（accounts/）、自动生成的 API Key（api_key.txt）、Key 限制（api_key_policies.json）、会话状态、用量统计和请求日志（logs/）都放在这里，" +
		"备份或迁移只需复制这一个目录。相对路径按配置文件所在目录解析；同一个数据目录同时只能有一个进程使用。",
	"proxy_url":     "全局默认出口代理：http:// https:// socks5:// socks5h://，必须带端口；留空直连。在「账号池」里给单个账号设置的代理优先。",
	"user_locale":   "上报给上游的用户语言（BCP 47，如 zh-CN、en-US）。没有用户亲自输入的消息可参照时，模型按它选择回复语言。",
	"user_timezone": "上报给上游的用户时区（IANA 名称，如 Asia/Shanghai、Asia/Tokyo）。模型据此判断用户当地的日期和时间；请求日志的目录和文件名、导出文件名、告警里的时间也按它显示。",
	"max_concurrent_turns": "同时在 Quick 上运行的对话数上限；满了的请求排队等待，最多 60 秒后返回 429。" +
		"每个账号最多 5 条连接，实际并发还受可用账号数限制。",
	"orphan_grace_sec": "等工具结果的会话，在同一个客户的另一条请求重发或替换了提出这些调用的那条消息（前面的历史相同）之后，还保留多少秒。" +
		"并行的子任务共用同一段历史，彼此的请求看起来就是这样；立刻退役会让它们各自把整段历史重新导入新会话，写一次几十万 token 的缓存。" +
		"超过这个时间还没收到结果的会话，在下一条这样的请求到来时退役。请求已带着这些调用自己的回复和结果（结果发到了别处）时不等，立刻退役。0 表示一律立刻退役。保存即生效。",
	"affinity_wait_sec": "会话已休眠在某个账号上、而该账号的连接全被占满时，请求最多等多少秒让出一条连接，等不到才换到别的账号（换号要把整段历史重新导入，写一次缓存）。" +
		"只有历史估算不少于 affinity_wait_min_tokens 时才等，更短的历史导入比等待便宜，仍然立刻换号。0 表示从不等待。保存即生效。",
	"affinity_wait_min_tokens": "估算的历史长度（token，按字节估算）不少于这个数，才值得为休眠会话等连接，见 affinity_wait_sec。保存即生效。",
	"billing_mode": "计费方式，决定返回给客户端的 usage、Key 的用量和总 Token 限额怎么算：" +
		"upstream 用 Quick 上游报的用量，里面含 Quick 自己约 5.8 万 token 的提示词和工具，以及导入、换账号、分段发送产生的缓存写入；" +
		"local 用网关自己数的客户端请求：输入按校准过的计数器数，再按客户端所用 API 的提示缓存规则（Anthropic 看 cache_control 断点，OpenAI 格式自动前缀缓存）" +
		"拆成缓存读、缓存写和输入，输出仍用上游数字。统计页的上游用量和成本两种方式下都不变；本地计数两种方式下都会算，记在请求记录里和上游用量对照。" +
		"单个 Key 可在「Key 限制」里另设。保存即生效。",
	"log_retention_days": "请求日志（元数据，不含正文）最后一次写入后保留的天数，小于 0 永久保留。",
	"request_log_content": "额外记录对话正文：off 不记 / errors 只记失败请求 / all 记全部。正文保留 " + strconv.Itoa(ContentRetentionDays) +
		" 天（log_retention_days 更短时随它），连同图片和文件原样落盘、不脱敏，开启前请评估。",
	"request_history_days": "请求记录（Requests 页的历史，仅元数据、不含正文）保留的天数，按整天的文件删除，今天的文件不会被删；0 按 14 天，小于 0 无效。改动后重启生效。",
	"alert_webhook_url": "运维告警 Webhook（可选）：可用账号过少、额度快用完、试用快到期、账号掉线等事件推送到这里，留空关闭。" +
		"飞书、钉钉、企业微信、Slack 的机器人地址按各自格式发送，其他地址收到通用 JSON。消息里可能包含账号邮箱。",
	"seamless_update": "无缝更新（仅 Linux / macOS，其他系统忽略）：进程分成主进程和工作进程，控制台一键更新时新版本先接管监听端口，旧版本继续把已有的请求跑完，更新期间不拒绝新连接，已经在跑的长流也不被掐断。" +
		"ps 里会看到两个进程；手动替换程序后给主进程发 SIGUSR2 触发更新；listen_addrs 和证书路径的改动仍需完整重启。默认开启，改动后重启生效。",
	"debug": "输出调试日志（帧摘要、重试细节），排查问题时打开。",
}

// DefaultComment is the built-in description of a key, or "".
func DefaultComment(key string) string { return defaultComments[key] }

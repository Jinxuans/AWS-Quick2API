package config

// defaultComments describe keys for the console's settings page when
// config.yaml has no comment above them (a key not in the file shows its
// default). A comment in the file wins. They follow config.example.yaml.
var defaultComments = map[string]string{
	"warm_spare_sec": "提前拨好备用连接，供新对话直接使用，省掉拨号耗时；未使用超过该秒数则关闭。" +
		"数量随新对话的到达速率自动增减（至少 1 条），只占用账号的空闲名额，连接满时让位于真实请求。< 0 关闭。",
	"warm_spare_max": "同时持有的备用连接数上限；0 表示只按到达速率自动决定。调低会立即关闭多出的（最旧的先关）。",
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
}

// DefaultComment is the built-in description of a key, or "".
func DefaultComment(key string) string { return defaultComments[key] }

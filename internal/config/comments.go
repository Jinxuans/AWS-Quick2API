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
}

// DefaultComment is the built-in description of a key, or "".
func DefaultComment(key string) string { return defaultComments[key] }

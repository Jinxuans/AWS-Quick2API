package config

// defaultComments describe keys for the console's settings page when
// config.yaml has no comment above them (a key not in the file shows its
// default). A comment in the file wins. They follow config.example.yaml and
// cover the keys a file written for an older version may lack.
var defaultComments = map[string]string{
	"tls_cert_file": "内置 HTTPS 的证书链路径，与 tls_key_file 成对设置；两者都设置时所有监听地址改用 HTTPS（最低 TLS 1.2）。" +
		"写相对路径时按配置文件所在目录解析；前面已有 Nginx 等反向代理时留空。换证书后重启生效。",
	"tls_key_file": "内置 HTTPS 的私钥路径，见 tls_cert_file。",
	"trusted_proxies": "可信反向代理的 IP / CIDR 列表：只有直连对端在列表里时，才相信它传来的 client_ip_header、X-Forwarded-Proto 和 X-Forwarded-Host。" +
		"默认只信任本机回环；Docker 里 Nginx 在宿主机上时，只加 compose 网络的网关地址，不要加整个网段。",
	"client_ip_header": "只在直连对端属于 trusted_proxies 时采信的转发头，默认 X-Forwarded-For：从右往左读，跳过 trusted_proxies 里的跳，" +
		"第一个不受信的跳就是客户端；空跳或无法解析的跳按对端计算，其它转发头（如 X-Real-IP）一律不采信。" +
		"反代只设 X-Real-IP 而不转发 X-Forwarded-For 时填 X-Real-IP。allowed_ips、登录限流和请求日志都按这个地址匹配，保存即生效。",
	"alert_webhook_url": "运维告警 Webhook（可选）：可用账号过少、额度快用完、试用快到期、账号掉线等事件推送到这里，留空关闭。" +
		"飞书、钉钉、企业微信、Slack 的机器人地址按各自格式发送，其他地址收到通用 JSON。消息里可能包含账号邮箱。",
}

// DefaultComment is the built-in description of a key, or "".
func DefaultComment(key string) string { return defaultComments[key] }

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Retired keys are the settings config.yaml used to carry for tuning the
// gateway. It now does the one thing that suits a pool of accounts dedicated
// to it, so a file that still sets one starts with a warning, except where
// the setting kept the account holder's own data from the gateway or put the
// gateway's files somewhere else: then the start fails and says what to do.

// The shared notes describe keys that went together.
const (
	requestTimeoutNote = "一次请求最长 10 分钟，思考强度 max 的最长 30 分钟。"
	replyCacheNote     = "简短的重复请求总是用回复缓存应答（保留 1 小时，每 10 分钟向 Quick 确认一次）。"
	experimentNote     = "实验已移除。"
)

// retiredNotes says what the gateway does instead of each retired key; the
// console shows it beside a key the file still sets.
var retiredNotes = map[string]string{
	"default_surface":                "固定上报 Windows 桌面端。",
	"client_version":                 "固定上报程序内置的桌面端版本，随程序更新。",
	"delete_session":                 "会话关闭后总是删除上游的临时会话。",
	"refresh_lead_sec":               "Token 在过期前 10 分钟刷新。",
	"max_body_mb":                    "请求体上限 64 MB。",
	"sse_keepalive_sec":              "等待期间每 15 秒发一次 SSE 心跳。",
	"stream_idle_timeout_sec":        "回复 120 秒没有进展即超时。",
	"request_timeout_sec":            requestTimeoutNote,
	"max_effort_request_timeout_sec": requestTimeoutNote,
	"queue_wait_sec":                 "连接全满时最多排队 60 秒。",
	"shutdown_grace_sec":             "退出时最多等进行中的请求 60 秒。",
	"session_ttl_sec":                "空闲会话保持连接 10 分钟。",
	"max_sessions_per_account":       "每个账号最多保留 4 个空闲会话。",
	"max_connections_per_account":    "每个账号最多 5 条连接（Quick 的上限）。",
	"dormant_ttl_sec":                "休眠会话 30 分钟内可以接回。",
	"warm_spare_sec":                 "备用连接总是开启，闲置 5 分钟关闭。",
	"warm_spare_max":                 "备用连接数按新对话的到达速率决定。",
	"pending_tool_retire_sec":        "等工具结果超过 240 秒的会话，在账号缺连接时退役。",
	"quota_stop_percent":             "不再提前冷却，配额用满为止。",
	"quota_refresh_sec":              "每 10 分钟刷新一次各账号的配额。",
	"quota_weighting":                "新对话按会话剩余 × 月度剩余加权选号。",
	"preload_demote_sec":             "首轮没装上客户端工具的降权按 1 小时半衰期恢复。",
	"outpost_cleanup_sec":            "每 30 分钟清理一次无用的设备记录。",
	"outpost_cleanup_dry_run":        "已移除，清理总是实际删除。",
	"outpost_cleanup_parallel":       "同时清理 4 个账号的设备记录。",
	"isolation_sweep_sec":            "每 30 分钟删除各账号的 Agent Files、重置对话留下的记忆：池里只能放网关专用的账号。",
	"cloud_skills_auto_disable":      "总是自动关闭各账号的 Quick 内置技能。",
	"claude_identity":                "已不再附加身份说明；模型按自身默认身份与客户端提示回答。",
	"redact_account_identity":        "总是隐去回复里的账号身份。",
	"enforce_max_tokens":             "总是按请求的 max_tokens 截断回复正文。",
	"reply_cache_sec":                replyCacheNote,
	"reply_cache_probe_sec":          replyCacheNote,
	"reply_cache_variants":           replyCacheNote,
	"reply_cache_max_chars":          replyCacheNote,
	"reply_cache_entries":            replyCacheNote,
	"self_update":                    "程序文件可写时，控制台可以一键更新。",
	"cors_allowed_origins":           "/v1/* 接受任何浏览器来源，靠 API Key 鉴权。",
	"public_base_url":                "「客户端接入」按浏览器访问控制台的地址生成配置。",
	"metrics_token":                  "/metrics 用管理 Key 或控制台登录读取。",
	"request_log":                    "请求日志总是开启。",
	"request_log_dir":                "请求日志在 data_dir/logs。",
	"request_log_content_days":       "正文保留 3 天，log_retention_days 更短时随它。",
	"accounts_dir":                   "账号在 data_dir/accounts。",
	"api_key_file":                   "自动生成的 API Key 在 data_dir/api_key.txt。",
	"api_key_policy_file":            "Key 限制在 data_dir/api_key_policies.json。",
	"session_state_file":             "会话状态在 data_dir 下，按第一个监听地址命名。",
	"usage_state_file":               "用量统计在 data_dir 下，按第一个监听地址命名。",
	"alert_webhook_format":           "按 Webhook 地址识别飞书、钉钉、企业微信和 Slack，其余发通用 JSON。",
	"alert_min_interval_sec":         "同一告警 15 分钟内不重复发送。",
	"alert_pool_min":                 "可用账号少于 3 个时告警。",
	"alert_runway_hours":             "剩余额度估计撑不过 24 小时时告警。",
	"alert_trial_days":               "免费试用 7 天内到期时告警。",
	"device_pool":                    experimentNote,
	"staging_mode":                   experimentNote,
	"quick_system_prompt":            experimentNote,
	"prompt_affinity_sec":            experimentNote,
	"experiment_percent":             experimentNote,
}

// retiredEnv maps the retired environment variables to their keys.
var retiredEnv = map[string]string{
	"QUICK2API_ACCOUNTS_DIR":              "accounts_dir",
	"QUICK2API_PUBLIC_BASE_URL":           "public_base_url",
	"QUICK2API_CLOUD_SKILLS_AUTO_DISABLE": "cloud_skills_auto_disable",
	"QUICK2API_CLAUDE_IDENTITY":           "claude_identity",
	"QUICK2API_REDACT_ACCOUNT_IDENTITY":   "redact_account_identity",
	"QUICK2API_SELF_UPDATE":               "self_update",
	"QUICK2API_REQUEST_LOG":               "request_log",
}

// IsRetiredEnv reports whether name is a retired environment variable rather
// than a key in config.yaml.
func IsRetiredEnv(name string) bool {
	_, ok := retiredEnv[name]
	return ok
}

// RetiredNote is what the gateway does instead of a retired key or
// environment variable; "" for any other name.
func RetiredNote(name string) string {
	if key, ok := retiredEnv[name]; ok {
		name = key
	}
	return retiredNotes[name]
}

// retiredUse is a retired key the file sets, or a retired environment
// variable that is set: name is the key or the variable.
type retiredUse struct {
	name, key string
	value     string
}

// retiredUses takes the keys Config does not have, in file order: retired
// ones are returned, any other is an error.
func retiredUses(other map[string]yaml.Node) ([]retiredUse, error) {
	keys := make([]string, 0, len(other))
	for key := range other {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if li, lj := other[keys[i]].Line, other[keys[j]].Line; li != lj {
			return li < lj
		}
		return keys[i] < keys[j]
	})
	uses := make([]retiredUse, 0, len(keys))
	for _, key := range keys {
		node := other[key]
		if _, ok := retiredNotes[key]; !ok {
			return nil, fmt.Errorf("line %d: unknown key %q", node.Line, key)
		}
		value := ""
		if node.Kind == yaml.ScalarNode && node.Tag != "!!null" {
			value = strings.TrimSpace(node.Value)
		}
		uses = append(uses, retiredUse{name: key, key: key, value: value})
	}
	return uses, nil
}

// retiredEnvUses lists the retired environment variables that are set.
func retiredEnvUses() []retiredUse {
	names := make([]string, 0, len(retiredEnv))
	for env := range retiredEnv {
		names = append(names, env)
	}
	sort.Strings(names)
	var uses []retiredUse
	for _, env := range names {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			uses = append(uses, retiredUse{name: env, key: retiredEnv[env], value: v})
		}
	}
	return uses
}

// check fails a retired setting that the gateway's fixed behavior would turn
// against the account holder's data or the files it named.
func (u retiredUse) check(cfg Config) error {
	switch u.key {
	case "isolation_sweep_sec":
		if n, err := strconv.Atoi(u.value); err == nil && n < 0 {
			return fmt.Errorf("%s is retired: the gateway now always deletes every pool account's Agent Files and resets the memories conversations leave, so the pool may hold only accounts dedicated to it; take out the accounts you use yourself, then remove the setting", u.name)
		}
	case "cloud_skills_auto_disable":
		switch strings.ToLower(u.value) {
		case "false", "0", "no", "off":
			return fmt.Errorf("%s is retired: the gateway now always switches off every pool account's built-in Quick skills, so the pool may hold only accounts dedicated to it; take out the accounts you use yourself, then remove the setting", u.name)
		}
	case "accounts_dir":
		return u.samePath(cfg.DataDir, cfg.AccountsDir)
	case "api_key_file":
		return u.samePath(cfg.DataDir, cfg.APIKeyFile)
	case "api_key_policy_file":
		return u.samePath(cfg.DataDir, cfg.APIKeyPolicyFile)
	case "request_log_dir":
		return u.samePath(cfg.DataDir, cfg.RequestLogDir)
	case "session_state_file":
		return u.samePath(cfg.DataDir, cfg.SessionStatePath())
	case "usage_state_file":
		return u.samePath(cfg.DataDir, cfg.UsageStatePath())
	}
	return nil
}

// samePath accepts a retired path setting that names the path the gateway
// now uses (relative ones were relative to the data directory).
func (u retiredUse) samePath(dataDir, fixed string) error {
	if u.value == "" {
		return nil
	}
	path := u.value
	if !filepath.IsAbs(path) {
		path = filepath.Join(dataDir, path)
	}
	path, fixed = filepath.Clean(path), filepath.Clean(fixed)
	if path == fixed || runtime.GOOS == "windows" && strings.EqualFold(path, fixed) {
		return nil
	}
	return fmt.Errorf("%s is retired and the gateway now uses %s: move %s there, then remove the setting", u.name, fixed, path)
}

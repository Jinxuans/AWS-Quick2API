package config

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"quick2api/internal/clientversion"

	// Embedded zone data so user_timezone validates on hosts without a
	// system zoneinfo database (Windows without Go, minimal containers).
	_ "time/tzdata"

	"go.yaml.in/yaml/v3"

	"quick2api/internal/netproxy"
	"quick2api/internal/tempfiles"
)

// AdminUsername is the fixed administrator login name for the embedded web console.
const AdminUsername = "root"

// localeRe accepts BCP 47 tags: a 2–8 letter language, then 1–8 character
// subtags ("zh-CN", "zh-Hans-CN", "en-US").
var localeRe = regexp.MustCompile(`^[A-Za-z]{2,8}(-[A-Za-z0-9]{1,8})*$`)

// Config holds runtime settings for quick2api, read from a YAML file.
type Config struct {
	ListenAddrs []string `yaml:"listen_addrs"`
	// TLSCertFile and TLSKeyFile serve every listen address over HTTPS when
	// both are set. Setting only one is an error: a half-configured TLS
	// listener would quietly serve plain HTTP.
	TLSCertFile string `yaml:"tls_cert_file"`
	TLSKeyFile  string `yaml:"tls_key_file"`
	// TrustedProxies lists the IPs and CIDRs whose ClientIPHeader,
	// X-Forwarded-Proto and X-Forwarded-Host headers are believed. Loopback
	// only by default.
	TrustedProxies []string `yaml:"trusted_proxies"`
	// ClientIPHeader names the one forwarding header believed for the client
	// address when the peer is in TrustedProxies. Its hops are read from the
	// right, the ones in TrustedProxies skipped, and the first untrusted hop
	// is the client. No other header is consulted for the address.
	ClientIPHeader string `yaml:"client_ip_header"`
	// PublicBaseURL is the address clients should dial, such as
	// https://quick.example.com. The console's client onboarding uses it;
	// empty falls back to the scheme and host the admin's browser used.
	PublicBaseURL string `yaml:"public_base_url"`
	// DataDir holds what the gateway writes: accounts, the generated API key,
	// key policies, session state and request logs. Relative, it is resolved
	// against the config file's directory (the working directory without
	// one); a relative path of those five is resolved against DataDir, so
	// after Parse they are ready to open wherever the process started.
	DataDir string `yaml:"data_dir"`
	// APIKeys authorize /v1/*. When empty, the key in APIKeyFile is used,
	// generated on first start.
	APIKeys []string `yaml:"api_keys"`
	// AdminAPIKeys authorize scripted /admin/* calls; api_keys never do.
	AdminAPIKeys []string `yaml:"admin_api_keys"`
	APIKeyFile   string   `yaml:"api_key_file"`
	// APIKeyPolicyFile keeps per-key limits (models, expiry, daily requests,
	// tokens) and usage, edited in the console.
	APIKeyPolicyFile string `yaml:"api_key_policy_file"`
	// CORSAllowedOrigins are the browser origins /v1/* answers; empty
	// answers every origin.
	CORSAllowedOrigins []string `yaml:"cors_allowed_origins"`
	AdminPassword      string   `yaml:"admin_password"`
	// AccountsDir holds one JSON file per account.
	AccountsDir    string `yaml:"accounts_dir"`
	ProxyURL       string `yaml:"proxy_url"`
	DefaultSurface string `yaml:"default_surface"`
	// UserLocale is the user_locale reported to Quick, a BCP 47 tag such as
	// "zh-CN": the reply language when no user-written message decides it.
	UserLocale string `yaml:"user_locale"`
	// UserTimezone is the user_timezone reported to Quick, an IANA zone such
	// as "Asia/Tokyo": the model's notion of the user's local date and time.
	UserTimezone      string `yaml:"user_timezone"`
	DeleteSession     *bool  `yaml:"delete_session"`
	RequestTimeoutSec int    `yaml:"request_timeout_sec"`
	// MaxEffortRequestTimeoutSec is the request timeout of a request at
	// effort max (xhigh), whose reasoning can outrun request_timeout_sec:
	// the larger of the two applies. < 0 gives such requests
	// request_timeout_sec as well.
	MaxEffortRequestTimeoutSec int `yaml:"max_effort_request_timeout_sec"`
	StreamIdleTimeoutSec       int `yaml:"stream_idle_timeout_sec"`
	SSEKeepAliveSec            int `yaml:"sse_keepalive_sec"`
	MaxBodyMB                  int `yaml:"max_body_mb"`
	RefreshLeadSec             int `yaml:"refresh_lead_sec"`
	MaxConcurrentTurn          int `yaml:"max_concurrent_turns"`
	SessionTTLSec              int `yaml:"session_ttl_sec"`
	MaxSessionsPerAccount      int `yaml:"max_sessions_per_account"`
	// MaxConnectionsPerAccount caps Quick WebSockets per account (Quick
	// allows 5, shared with the account's other clients).
	MaxConnectionsPerAccount int `yaml:"max_connections_per_account"`
	// DormantTTLSec keeps a retired idle session reattachable; < 0 disables
	// dormancy.
	DormantTTLSec int `yaml:"dormant_ttl_sec"`
	// QueueWaitSec is how long a request waits for a free connection when
	// every account is full; < 0 fails at once.
	QueueWaitSec int `yaml:"queue_wait_sec"`
	// ShutdownGraceSec is how long a signal lets in-flight /v1 turns finish
	// before they are canceled; < 0 exits without draining.
	ShutdownGraceSec int `yaml:"shutdown_grace_sec"`
	// QuotaStopPercent cools an account down once its session or monthly
	// usage reaches this percent, before Quick refuses it; 0 disables.
	QuotaStopPercent int `yaml:"quota_stop_percent"`
	// QuotaRefreshSec is how often each account's quota is re-measured in
	// the background for account selection; < 0 disables it.
	QuotaRefreshSec int `yaml:"quota_refresh_sec"`
	// QuotaWeighting selects how new conversations share a pool whose
	// session windows run on the same clock: "even" (default) weighs
	// session-left times monthly-left; "stagger" prefers windows that have
	// started and holds unstarted ones as a reserve.
	QuotaWeighting string `yaml:"quota_weighting"`
	// OutpostCleanupSec is how often every account's dead device records
	// are removed in the background; < 0 disables it.
	OutpostCleanupSec int `yaml:"outpost_cleanup_sec"`
	// OutpostCleanupDryRun logs what the cleanup would remove and removes
	// nothing.
	OutpostCleanupDryRun bool `yaml:"outpost_cleanup_dry_run"`
	// OutpostCleanupParallel is how many accounts the cleanup works on at
	// once (1-16): the device API limits each account separately, so
	// accounts do not wait for each other.
	OutpostCleanupParallel int `yaml:"outpost_cleanup_parallel"`
	// IsolationSweepSec is how often every account's agent files are deleted
	// and its memories reset when one came from a conversation: both outlast
	// a conversation, so a pool account's clients would share them. An
	// account is also checked a few seconds after a turn that ran one of
	// Quick's own tools. < 0 turns both off.
	IsolationSweepSec int `yaml:"isolation_sweep_sec"`
	// ClientVersion is the desktop client version reported to Quick in the
	// sign-in link and the conversation frames.
	ClientVersion string `yaml:"client_version"`
	// PreloadDemoteSec is how long a first turn whose client-tool skill Quick
	// did not load counts against its account: the half-life of the miss
	// statistics that lower the account's share of new conversations. < 0
	// turns the weighting off.
	PreloadDemoteSec int    `yaml:"preload_demote_sec"`
	RequestLog       *bool  `yaml:"request_log"`
	RequestLogDir    string `yaml:"request_log_dir"`
	LogRetentionDays int    `yaml:"log_retention_days"`
	// RequestLogContent records conversation text next to the metadata log:
	// "off", "errors" (only failed requests) or "all".
	RequestLogContent     string `yaml:"request_log_content"`
	RequestLogContentDays int    `yaml:"request_log_content_days"`
	Debug                 bool   `yaml:"debug"`
	// CloudSkillsAutoDisable switches off every account's built-in Quick
	// skills in the background: at start, for accounts added later, and
	// daily. Accounts an admin restored in the console are left alone. On by
	// default; set false to leave accounts' skills as they are.
	CloudSkillsAutoDisable bool `yaml:"cloud_skills_auto_disable"`
	// WarmSpareSec keeps Quick sockets dialed ahead of time for the next new
	// conversations, which then skip the dial (a few seconds from a server far
	// from Quick). How many are held follows the rate of new conversations. An
	// unused spare is closed after this many seconds; it holds its account's
	// headroom connection and gives way to any dial that needs it. < 0 turns it
	// off.
	WarmSpareSec int `yaml:"warm_spare_sec"`
	// WarmSpareMax caps how many spare sockets are held at once. 0 (the
	// default) sizes the pool by the new conversations arriving alone.
	WarmSpareMax int `yaml:"warm_spare_max"`
	// PromptAffinitySec sends a new conversation without client tools to the
	// account that served the same system prompt and mode within this many
	// seconds, whose prompt cache still holds it, while that account has a
	// connection free and can serve; warm spares go there first too. 0 or
	// < 0 turns it off (default); 300 matches the cache's life.
	PromptAffinitySec int `yaml:"prompt_affinity_sec"`
	// EnforceMaxTokens cuts a reply at the output limit its request set
	// (max_tokens, max_completion_tokens or max_output_tokens), which Quick
	// ignores, by an estimate of the reply text's tokens; the reply ends as
	// at the limit ("length", "max_tokens" or incomplete). Off by default.
	EnforceMaxTokens bool `yaml:"enforce_max_tokens"`
	// ExperimentPercent is the share of accounts, 0 to 100, that the
	// experiments (device_pool, staging_mode import, quick_system_prompt,
	// prompt_affinity_sec) apply to: an account whose bucket, sha256 of its
	// id mod 100, is below it. The other accounts are the control, so an
	// experiment can be compared with them over the same hours. 100 (the
	// default) applies them everywhere.
	ExperimentPercent int `yaml:"experiment_percent"`
	// StagingMode is how a fresh session (path new or import) delivers a
	// message too large for one Quick frame: StagingFrames (default) sends
	// every part as a user message the model acknowledges; StagingImport
	// imports the earlier parts with the history and sends only the last.
	// An experiment, see README.
	StagingMode string `yaml:"staging_mode"`
	// PendingToolRetireSec is how long a session waits for tool results
	// before its account may give its connection to another conversation:
	// past it the session is retired (stopped and deleted) when the account
	// needs a connection, and a result that still comes imports the
	// history. 0 is the default 240, which keeps 99.6% of the results that
	// come back; < 0 never retires a waiting session for a connection.
	PendingToolRetireSec int `yaml:"pending_tool_retire_sec"`
	// DevicePool dials an account's conversations with a pool of stable
	// virtual devices, one per connection, each leased to one conversation
	// at a time, instead of a new device each, so a tool conversation can
	// read the prompt cache of an earlier one with the same tools. Off by
	// default: an experiment (README "实验：设备池").
	DevicePool bool `yaml:"device_pool"`
	// ReplyCacheSec answers a repeated short request (a greeting, a one-line
	// probe) from memory without a Quick session: how long a reply is kept
	// after it was last confirmed by Quick. 0 or < 0 turns it off (default).
	ReplyCacheSec int `yaml:"reply_cache_sec"`
	// ReplyCacheProbeSec sends a cached request to Quick again once its
	// reply is this old, so an outage shows up instead of staying hidden
	// behind the cache. 0 uses the default; < 0 never probes.
	ReplyCacheProbeSec int `yaml:"reply_cache_probe_sec"`
	// ReplyCacheVariants is how many different replies one request keeps;
	// hits rotate through them. <= 0 uses the default.
	ReplyCacheVariants int `yaml:"reply_cache_variants"`
	// ReplyCacheMaxChars is the longest request text that is cached. <= 0
	// uses the default.
	ReplyCacheMaxChars int `yaml:"reply_cache_max_chars"`
	// ReplyCacheEntries bounds how many requests are cached, least recently
	// used out first. <= 0 uses the default.
	ReplyCacheEntries int `yaml:"reply_cache_entries"`
	// ClaudeIdentity adds an identity instruction to every turn's prompt: the
	// model answers who it is as Claude, made by Anthropic, and keeps the
	// hosting product and the account holder's name and email out of its
	// replies. A persona in the client's own system prompt is kept. On by
	// default; set false to send the client's prompt unchanged.
	ClaudeIdentity bool `yaml:"claude_identity"`
	// RedactAccountIdentity replaces the serving account's identity (its
	// email and the email's local part, display name, AWS account id and
	// QuickSight user ARN) with neutral placeholders in everything a reply
	// sends the client: text, reasoning and tool-call arguments. On by
	// default.
	RedactAccountIdentity bool `yaml:"redact_account_identity"`
	// QuickSystemPrompt, an experiment, is sent as every user message's
	// system_prompt field. Quick lets it stand in for the persona and
	// surface part of its own system prompt (about 6.8k input tokens a
	// turn), and the model does not read it; the gateway's instructions stay
	// in custom_prompt. Empty, the default, sends no field.
	QuickSystemPrompt string `yaml:"quick_system_prompt"`
	// SelfUpdate lets the console download the newest GitHub release and
	// restart into it. Checking for a new version needs no switch; installing
	// one runs a downloaded program, so it is off until turned on.
	SelfUpdate bool `yaml:"self_update"`
	// AlertWebhookURL receives the owner's operational alerts; "" turns them
	// off.
	AlertWebhookURL string `yaml:"alert_webhook_url"`
	// AlertWebhookFormat is generic, feishu, dingtalk, wecom or slack.
	AlertWebhookFormat string `yaml:"alert_webhook_format"`
	// AlertMinIntervalSec suppresses a repeat of one event; 0 uses 900.
	AlertMinIntervalSec int `yaml:"alert_min_interval_sec"`
	// AlertPoolMin is the usable-account count below which pool_low fires; 0
	// turns that check off.
	AlertPoolMin int `yaml:"alert_pool_min"`
	// AlertRunwayHours makes pool_runway_low fire when the estimated monthly
	// runway is shorter than this many hours; 0 turns it off.
	AlertRunwayHours int `yaml:"alert_runway_hours"`
	// AlertTrialDays makes trial_ending fire when accounts' free trials end
	// within this many days; 0 turns it off.
	AlertTrialDays int `yaml:"alert_trial_days"`
	// MetricsToken authorizes GET /metrics as a bearer token; empty leaves
	// the endpoint to administrator credentials.
	MetricsToken string `yaml:"metrics_token"`
	// SessionStateFile keeps the cloud sessions a restart can resume. Empty
	// derives a name in DataDir from the first listen address, so instances
	// on different ports sharing a data directory never share a file.
	SessionStateFile string `yaml:"session_state_file"`
	// UsageStateFile keeps the console's usage statistics across a restart.
	// Empty derives a name in DataDir the same way.
	UsageStateFile string `yaml:"usage_state_file"`
}

// MaxQuickSystemPrompt bounds quick_system_prompt, which takes its room in
// every user message frame.
const MaxQuickSystemPrompt = 4096

func boolPtr(b bool) *bool { return &b }

// Default returns safe loopback-only defaults.
func Default() Config {
	return Config{
		ListenAddrs:                []string{"127.0.0.1:18082"},
		DataDir:                    "data",
		AccountsDir:                "accounts",
		APIKeyFile:                 "api_key.txt",
		APIKeyPolicyFile:           "api_key_policies.json",
		DefaultSurface:             "QUICK_WORK_DESKTOP_WINDOWS",
		UserLocale:                 "en-US",
		UserTimezone:               "UTC",
		DeleteSession:              boolPtr(true),
		RequestTimeoutSec:          600,
		MaxEffortRequestTimeoutSec: 1800,
		StreamIdleTimeoutSec:       120,
		SSEKeepAliveSec:            15,
		MaxBodyMB:                  64,
		RefreshLeadSec:             600,
		MaxConcurrentTurn:          8,
		SessionTTLSec:              300,
		MaxSessionsPerAccount:      4,
		MaxConnectionsPerAccount:   5,
		QuotaRefreshSec:            600,
		QuotaWeighting:             "even",
		OutpostCleanupSec:          1800,
		OutpostCleanupParallel:     4,
		IsolationSweepSec:          1800,
		ClientVersion:              clientversion.Default,
		PreloadDemoteSec:           3600,
		DormantTTLSec:              1800,
		QueueWaitSec:               60,
		ShutdownGraceSec:           60,
		RequestLog:                 boolPtr(true),
		RequestLogDir:              "logs",
		LogRetentionDays:           14,
		RequestLogContent:          ContentOff,
		RequestLogContentDays:      3,
		CloudSkillsAutoDisable:     true,
		WarmSpareSec:               300,
		PendingToolRetireSec:       240,
		StagingMode:                StagingFrames,
		ExperimentPercent:          100,
		ReplyCacheProbeSec:         600,
		ReplyCacheVariants:         3,
		ReplyCacheMaxChars:         200,
		ReplyCacheEntries:          512,
		ClaudeIdentity:             true,
		RedactAccountIdentity:      true,
		AlertWebhookFormat:         "generic",
		AlertMinIntervalSec:        900,
		AlertPoolMin:               3,
		AlertRunwayHours:           24,
		AlertTrialDays:             7,
		TrustedProxies:             []string{"127.0.0.1/32", "::1/128"},
		ClientIPHeader:             DefaultClientIPHeader,
	}
}

// Load reads an optional YAML config file and overlays environment variables.
// Unknown keys are rejected so a misspelled setting fails loudly.
func Load(path string) (Config, error) {
	var data []byte
	if path != "" {
		_, _ = tempfiles.Sweep(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp", tempfiles.StaleAge)
		var err error
		if data, err = os.ReadFile(path); err != nil {
			return Default(), fmt.Errorf("read config %s: %w", path, err)
		}
	}
	return Parse(data, path)
}

// Parse is Load on bytes already read; name labels decode errors. The console
// validates an edit with it before writing the file.
func Parse(data []byte, name string) (Config, error) {
	cfg := Default()
	if len(data) > 0 {
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
			return cfg, fmt.Errorf("parse config %s: %w", name, err)
		}
	}
	for _, o := range envOverrides {
		if v := strings.TrimSpace(os.Getenv(o.env)); v != "" {
			o.apply(&cfg, v)
		}
	}
	if err := netproxy.Validate(cfg.ProxyURL); err != nil {
		return cfg, fmt.Errorf("proxy_url: %w", err)
	}
	if len(cfg.ListenAddrs) == 0 {
		cfg.ListenAddrs = []string{"127.0.0.1:18082"}
	}
	if cfg.DefaultSurface == "" {
		cfg.DefaultSurface = "QUICK_WORK_DESKTOP_WINDOWS"
	}
	if cfg.AccountsDir = strings.TrimSpace(cfg.AccountsDir); cfg.AccountsDir == "" {
		cfg.AccountsDir = "accounts"
	}
	cfg.UserLocale = strings.TrimSpace(cfg.UserLocale)
	if cfg.UserLocale == "" {
		cfg.UserLocale = "en-US"
	}
	if !localeRe.MatchString(cfg.UserLocale) {
		return cfg, fmt.Errorf("user_locale must be a BCP 47 language tag such as \"zh-CN\" or \"en-US\", got %q", cfg.UserLocale)
	}
	cfg.UserTimezone = strings.TrimSpace(cfg.UserTimezone)
	if cfg.UserTimezone == "" {
		cfg.UserTimezone = "UTC"
	}
	// "Local" names the host zone only inside this process; Quick needs an
	// IANA name.
	if _, err := time.LoadLocation(cfg.UserTimezone); err != nil || cfg.UserTimezone == "Local" {
		return cfg, fmt.Errorf("user_timezone must be an IANA time zone such as \"Asia/Shanghai\" or \"UTC\", got %q", cfg.UserTimezone)
	}
	if cfg.DeleteSession == nil {
		cfg.DeleteSession = boolPtr(true)
	}
	if cfg.RequestTimeoutSec <= 0 {
		cfg.RequestTimeoutSec = 600
	}
	if cfg.StreamIdleTimeoutSec == 0 {
		cfg.StreamIdleTimeoutSec = 120
	}
	if cfg.SSEKeepAliveSec == 0 {
		cfg.SSEKeepAliveSec = 15
	}
	if cfg.MaxBodyMB <= 0 {
		cfg.MaxBodyMB = 64
	}
	if cfg.RefreshLeadSec <= 0 {
		cfg.RefreshLeadSec = 600
	}
	if cfg.MaxConcurrentTurn <= 0 {
		cfg.MaxConcurrentTurn = 8
	}
	if cfg.SessionTTLSec <= 0 {
		cfg.SessionTTLSec = 300
	}
	if cfg.MaxSessionsPerAccount <= 0 {
		cfg.MaxSessionsPerAccount = 4
	}
	if cfg.MaxConnectionsPerAccount <= 0 {
		cfg.MaxConnectionsPerAccount = 5
	}
	if cfg.DormantTTLSec == 0 {
		cfg.DormantTTLSec = 1800
	}
	if cfg.QueueWaitSec == 0 {
		cfg.QueueWaitSec = 60
	}
	if cfg.ShutdownGraceSec == 0 {
		cfg.ShutdownGraceSec = 60
	}
	if cfg.WarmSpareSec == 0 {
		cfg.WarmSpareSec = 300
	}
	if cfg.PendingToolRetireSec == 0 {
		cfg.PendingToolRetireSec = 240
	}
	if cfg.ExperimentPercent < 0 || cfg.ExperimentPercent > 100 {
		return cfg, fmt.Errorf("experiment_percent must be between 0 and 100, got %d", cfg.ExperimentPercent)
	}
	cfg.StagingMode = strings.ToLower(strings.TrimSpace(cfg.StagingMode))
	switch cfg.StagingMode {
	case "":
		cfg.StagingMode = StagingFrames
	case StagingFrames, StagingImport:
	default:
		return cfg, fmt.Errorf("staging_mode must be %q or %q, got %q", StagingFrames, StagingImport, cfg.StagingMode)
	}
	if cfg.QuotaRefreshSec == 0 {
		cfg.QuotaRefreshSec = 600
	}
	if cfg.QuotaRefreshSec > 0 && cfg.QuotaRefreshSec < 60 {
		return cfg, fmt.Errorf("quota_refresh_sec must be at least 60, or < 0 to disable the quota refresh, got %d", cfg.QuotaRefreshSec)
	}
	if cfg.QuotaWeighting == "" {
		cfg.QuotaWeighting = "even"
	}
	if cfg.QuotaWeighting != "even" && cfg.QuotaWeighting != "stagger" {
		return cfg, fmt.Errorf("quota_weighting must be \"even\" or \"stagger\", got %q", cfg.QuotaWeighting)
	}
	if cfg.OutpostCleanupSec == 0 {
		cfg.OutpostCleanupSec = 1800
	}
	if cfg.OutpostCleanupSec > 0 && cfg.OutpostCleanupSec < 300 {
		return cfg, fmt.Errorf("outpost_cleanup_sec must be at least 300, or < 0 to disable the device cleanup, got %d", cfg.OutpostCleanupSec)
	}
	if cfg.OutpostCleanupParallel == 0 {
		cfg.OutpostCleanupParallel = 4
	}
	if cfg.OutpostCleanupParallel < 1 || cfg.OutpostCleanupParallel > maxOutpostCleanupParallel {
		return cfg, fmt.Errorf("outpost_cleanup_parallel must be between 1 and %d, got %d", maxOutpostCleanupParallel, cfg.OutpostCleanupParallel)
	}
	if cfg.IsolationSweepSec == 0 {
		cfg.IsolationSweepSec = 1800
	}
	if cfg.IsolationSweepSec > 0 && cfg.IsolationSweepSec < 300 {
		return cfg, fmt.Errorf("isolation_sweep_sec must be at least 300, or < 0 to keep agent files and memories, got %d", cfg.IsolationSweepSec)
	}
	cfg.ClientVersion = strings.TrimSpace(cfg.ClientVersion)
	if cfg.ClientVersion == "" {
		cfg.ClientVersion = clientversion.Default
	}
	if err := clientversion.Valid(cfg.ClientVersion); err != nil {
		return cfg, err
	}
	if cfg.MaxEffortRequestTimeoutSec == 0 {
		cfg.MaxEffortRequestTimeoutSec = 1800
	}
	if cfg.PreloadDemoteSec == 0 {
		cfg.PreloadDemoteSec = 3600
	}
	if cfg.PreloadDemoteSec > 0 && cfg.PreloadDemoteSec < 60 {
		return cfg, fmt.Errorf("preload_demote_sec must be at least 60, or < 0 to turn off the first-turn miss weighting, got %d", cfg.PreloadDemoteSec)
	}
	if cfg.QuotaStopPercent < 0 || cfg.QuotaStopPercent > 100 {
		return cfg, fmt.Errorf("quota_stop_percent must be between 0 (off) and 100, got %d", cfg.QuotaStopPercent)
	}
	if cfg.WarmSpareMax < 0 {
		return cfg, fmt.Errorf("warm_spare_max must be 0 (sized by the arrival rate) or a positive cap, got %d", cfg.WarmSpareMax)
	}
	if len(cfg.QuickSystemPrompt) > MaxQuickSystemPrompt {
		return cfg, fmt.Errorf("quick_system_prompt must be at most %d bytes: every user message carries it within Quick's frame limit, got %d", MaxQuickSystemPrompt, len(cfg.QuickSystemPrompt))
	}
	if cfg.ReplyCacheProbeSec == 0 {
		cfg.ReplyCacheProbeSec = 600
	}
	if cfg.ReplyCacheVariants <= 0 {
		cfg.ReplyCacheVariants = 3
	}
	if cfg.ReplyCacheMaxChars <= 0 {
		cfg.ReplyCacheMaxChars = 200
	}
	if cfg.ReplyCacheEntries <= 0 {
		cfg.ReplyCacheEntries = 512
	}
	if strings.TrimSpace(cfg.APIKeyFile) == "" {
		cfg.APIKeyFile = "api_key.txt"
	}
	if strings.TrimSpace(cfg.APIKeyPolicyFile) == "" {
		cfg.APIKeyPolicyFile = "api_key_policies.json"
	}
	for i, origin := range cfg.CORSAllowedOrigins {
		origin = strings.TrimRight(strings.TrimSpace(origin), "/")
		if origin != "*" && !strings.HasPrefix(origin, "http://") && !strings.HasPrefix(origin, "https://") {
			return cfg, fmt.Errorf("cors_allowed_origins entries must be \"*\" or an origin such as \"https://app.example.com\", got %q", origin)
		}
		cfg.CORSAllowedOrigins[i] = origin
	}
	if cfg.RequestLog == nil {
		cfg.RequestLog = boolPtr(true)
	}
	if strings.TrimSpace(cfg.RequestLogDir) == "" {
		cfg.RequestLogDir = "logs"
	}
	if cfg.LogRetentionDays == 0 {
		cfg.LogRetentionDays = 14
	}
	cfg.RequestLogContent = strings.ToLower(strings.TrimSpace(cfg.RequestLogContent))
	switch cfg.RequestLogContent {
	case "":
		cfg.RequestLogContent = ContentOff
	case ContentOff, ContentErrors, ContentAll:
	default:
		return cfg, fmt.Errorf("request_log_content must be %q, %q or %q, got %q", ContentOff, ContentErrors, ContentAll, cfg.RequestLogContent)
	}
	if cfg.RequestLogContentDays == 0 {
		cfg.RequestLogContentDays = 3
	}
	proxies := make([]string, 0, len(cfg.TrustedProxies))
	for _, entry := range cfg.TrustedProxies {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if _, err := ParseProxyPrefix(entry); err != nil {
			return cfg, fmt.Errorf("trusted_proxies: %w", err)
		}
		proxies = append(proxies, entry)
	}
	cfg.TrustedProxies = proxies
	header, err := NormalizeClientIPHeader(cfg.ClientIPHeader)
	if err != nil {
		return cfg, err
	}
	cfg.ClientIPHeader = header
	cfg.AlertWebhookURL = strings.TrimSpace(cfg.AlertWebhookURL)
	cfg.AlertWebhookFormat = strings.ToLower(strings.TrimSpace(cfg.AlertWebhookFormat))
	if cfg.AlertWebhookFormat == "" {
		cfg.AlertWebhookFormat = "generic"
	}
	switch cfg.AlertWebhookFormat {
	case "generic", "feishu", "dingtalk", "wecom", "slack":
	default:
		return cfg, fmt.Errorf("alert_webhook_format must be generic, feishu, dingtalk, wecom or slack, got %q", cfg.AlertWebhookFormat)
	}
	if cfg.AlertMinIntervalSec < 0 {
		return cfg, fmt.Errorf("alert_min_interval_sec must be 0 (default 900) or positive, got %d", cfg.AlertMinIntervalSec)
	}
	if cfg.AlertMinIntervalSec == 0 {
		cfg.AlertMinIntervalSec = 900
	}
	if cfg.AlertPoolMin < 0 {
		return cfg, fmt.Errorf("alert_pool_min must be 0 (off) or positive, got %d", cfg.AlertPoolMin)
	}
	if cfg.AlertRunwayHours < 0 {
		return cfg, fmt.Errorf("alert_runway_hours must be 0 (off) or positive, got %d", cfg.AlertRunwayHours)
	}
	if cfg.AlertTrialDays < 0 {
		return cfg, fmt.Errorf("alert_trial_days must be 0 (off) or positive, got %d", cfg.AlertTrialDays)
	}
	cfg.MetricsToken = strings.TrimSpace(cfg.MetricsToken)
	cfg.TLSCertFile = strings.TrimSpace(cfg.TLSCertFile)
	cfg.TLSKeyFile = strings.TrimSpace(cfg.TLSKeyFile)
	if (cfg.TLSCertFile == "") != (cfg.TLSKeyFile == "") {
		return cfg, errors.New("tls_cert_file and tls_key_file must both be set")
	}
	base, err := NormalizePublicBaseURL(cfg.PublicBaseURL)
	if err != nil {
		return cfg, err
	}
	cfg.PublicBaseURL = base
	cfg.resolvePaths(name)
	return cfg, nil
}

// NormalizePublicBaseURL validates public_base_url: an absolute http or https
// address with a host, no query and no fragment, without its trailing slash.
// Empty is valid and means "use the address the browser used".
func NormalizePublicBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("public_base_url is not a URL: %v", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", errors.New("public_base_url must start with http:// or https://")
	}
	if parsed.Host == "" {
		return "", errors.New("public_base_url has no host")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("public_base_url must not carry a query or fragment")
	}
	return strings.TrimRight(raw, "/"), nil
}

// resolvePaths places DataDir next to the config file named configPath and
// the data paths in DataDir; absolute paths are kept as written.
func (c *Config) resolvePaths(configPath string) {
	base := "."
	if configPath != "" {
		base = filepath.Dir(configPath)
	}
	c.DataDir = strings.TrimSpace(c.DataDir)
	if c.DataDir == "" {
		c.DataDir = "data"
	}
	if !filepath.IsAbs(c.DataDir) {
		c.DataDir = filepath.Join(base, c.DataDir)
	}
	for _, path := range []*string{&c.TLSCertFile, &c.TLSKeyFile} {
		if *path != "" && !filepath.IsAbs(*path) {
			*path = filepath.Join(base, *path)
		}
	}
	in := func(path string) string {
		path = strings.TrimSpace(path)
		if filepath.IsAbs(path) {
			return filepath.Clean(path)
		}
		return filepath.Join(c.DataDir, path)
	}
	c.AccountsDir = in(c.AccountsDir)
	c.APIKeyFile = in(c.APIKeyFile)
	c.APIKeyPolicyFile = in(c.APIKeyPolicyFile)
	c.RequestLogDir = in(c.RequestLogDir)
	if strings.TrimSpace(c.SessionStateFile) != "" {
		c.SessionStateFile = in(c.SessionStateFile)
	}
	if strings.TrimSpace(c.UsageStateFile) != "" {
		c.UsageStateFile = in(c.UsageStateFile)
	}
}

// RequestLogEnabled reports whether per-conversation request logs are written.
func (c Config) RequestLogEnabled() bool {
	return c.RequestLog == nil || *c.RequestLog
}

// LogRetention is how long idle conversation logs are kept; <= 0 keeps them.
func (c Config) LogRetention() time.Duration {
	return time.Duration(c.LogRetentionDays) * 24 * time.Hour
}

// Staging modes (staging_mode).
const (
	StagingFrames = "frames"
	StagingImport = "import"
)

// Request content logging modes.
const (
	ContentOff    = "off"
	ContentErrors = "errors"
	ContentAll    = "all"
)

// ContentLogMode is the effective content logging mode: "off" whenever the
// request log itself is off.
func (c Config) ContentLogMode() string {
	if !c.RequestLogEnabled() || c.RequestLogContent == "" {
		return ContentOff
	}
	return c.RequestLogContent
}

// ContentRetention is how long conversation text is kept; <= 0 keeps it as
// long as the metadata log.
func (c Config) ContentRetention() time.Duration {
	return time.Duration(c.RequestLogContentDays) * 24 * time.Hour
}

// SessionTTL is how long an idle cloud conversation keeps its socket.
func (c Config) SessionTTL() time.Duration {
	return time.Duration(c.SessionTTLSec) * time.Second
}

// SessionStatePath is the session state file: session_state_file, or one in
// DataDir named after the first listen address.
func (c Config) SessionStatePath() string {
	return c.statePath(c.SessionStateFile, "session_state")
}

// UsageStatePath is the usage statistics file: usage_state_file, or one in
// DataDir named after the first listen address.
func (c Config) UsageStatePath() string {
	return c.statePath(c.UsageStateFile, "usage_state")
}

// statePath is explicit when set, else prefix_<first listen address>.json in
// DataDir, so instances on different ports sharing a data directory never
// share a file.
func (c Config) statePath(explicit, prefix string) string {
	if path := strings.TrimSpace(explicit); path != "" {
		return path
	}
	name := prefix
	if len(c.ListenAddrs) > 0 {
		name += "_" + strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '.' || r == '-' {
				return r
			}
			return '_'
		}, c.ListenAddrs[0])
	}
	return filepath.Join(c.DataDir, name+".json")
}

// QuotaRefreshInterval is how often each account's quota is re-measured in
// the background; 0 disables it.
func (c Config) QuotaRefreshInterval() time.Duration {
	if c.QuotaRefreshSec < 0 {
		return 0
	}
	return time.Duration(c.QuotaRefreshSec) * time.Second
}

// OutpostCleanupInterval is how often every account's dead device records
// are removed in the background; 0 disables it.
func (c Config) OutpostCleanupInterval() time.Duration {
	if c.OutpostCleanupSec < 0 {
		return 0
	}
	return time.Duration(c.OutpostCleanupSec) * time.Second
}

// OutpostCleanupWorkers is how many accounts the device-record cleanup
// works on at the same time, in the background sweep and in a bulk cleanup
// from the console.
func (c Config) OutpostCleanupWorkers() int {
	return min(max(c.OutpostCleanupParallel, 1), maxOutpostCleanupParallel)
}

// maxOutpostCleanupParallel bounds outpost_cleanup_parallel.
const maxOutpostCleanupParallel = 16

// PreloadDemoteHalfLife is how long a first turn that missed its client-tool
// skill counts against its account; 0 turns the weighting off.
func (c Config) PreloadDemoteHalfLife() time.Duration {
	if c.PreloadDemoteSec < 0 {
		return 0
	}
	return time.Duration(c.PreloadDemoteSec) * time.Second
}

// DormantTTL is how long a retired idle session stays reattachable; 0
// disables dormancy.
func (c Config) DormantTTL() time.Duration {
	if c.DormantTTLSec < 0 {
		return 0
	}
	return time.Duration(c.DormantTTLSec) * time.Second
}

// QueueWait is how long a request waits for a free Quick connection when
// every account is full; 0 fails at once.
func (c Config) QueueWait() time.Duration {
	if c.QueueWaitSec < 0 {
		return 0
	}
	return time.Duration(c.QueueWaitSec) * time.Second
}

// ShutdownGrace is how long a signal lets in-flight requests finish; a
// negative duration means exit without draining.
func (c Config) ShutdownGrace() time.Duration {
	return time.Duration(c.ShutdownGraceSec) * time.Second
}

func (c Config) RequestTimeout() time.Duration {
	return time.Duration(c.RequestTimeoutSec) * time.Second
}

// RequestTimeoutFor is the request timeout of a request at effort (as
// models.NormalizeReasoningEffort names it): max_effort_request_timeout_sec
// for "max" when that is longer, request_timeout_sec otherwise.
func (c Config) RequestTimeoutFor(effort string) time.Duration {
	base := c.RequestTimeout()
	if effort == "max" && c.MaxEffortRequestTimeoutSec > 0 {
		if long := time.Duration(c.MaxEffortRequestTimeoutSec) * time.Second; long > base {
			return long
		}
	}
	return base
}

// IsolationSweepInterval is how often every account's agent files and
// conversation memories are cleared; 0 when isolation_sweep_sec turns it off.
func (c Config) IsolationSweepInterval() time.Duration {
	if c.IsolationSweepSec < 0 {
		return 0
	}
	return time.Duration(c.IsolationSweepSec) * time.Second
}

func (c Config) StreamIdleTimeout() time.Duration {
	if c.StreamIdleTimeoutSec < 0 {
		return 0
	}
	return time.Duration(c.StreamIdleTimeoutSec) * time.Second
}

func (c Config) SSEKeepAliveInterval() time.Duration {
	if c.SSEKeepAliveSec < 0 {
		return 0
	}
	return time.Duration(c.SSEKeepAliveSec) * time.Second
}

func (c Config) MaxBodyBytes() int64 {
	mb := c.MaxBodyMB
	if mb <= 0 {
		mb = 64
	}
	return int64(mb) << 20
}

func (c Config) RefreshLead() time.Duration {
	return time.Duration(c.RefreshLeadSec) * time.Second
}

// WarmSpare is how long an unused spare socket is kept; 0 means off.
func (c Config) WarmSpare() time.Duration {
	if c.WarmSpareSec < 0 {
		return 0
	}
	return time.Duration(c.WarmSpareSec) * time.Second
}

// PendingToolRetire is how long a session waits for tool results before its
// connection may go elsewhere; 0 means never.
func (c Config) PendingToolRetire() time.Duration {
	if c.PendingToolRetireSec < 0 {
		return 0
	}
	return time.Duration(c.PendingToolRetireSec) * time.Second
}

// PromptAffinity is how long an account stays preferred for a prompt it
// served; 0 means off.
func (c Config) PromptAffinity() time.Duration {
	if c.PromptAffinitySec <= 0 {
		return 0
	}
	return time.Duration(c.PromptAffinitySec) * time.Second
}

// ReplyCacheTTL is how long a cached reply lives; 0 means the cache is off.
func (c Config) ReplyCacheTTL() time.Duration {
	if c.ReplyCacheSec <= 0 {
		return 0
	}
	return time.Duration(c.ReplyCacheSec) * time.Second
}

// ReplyCacheProbe is how old a cached reply gets before the request goes to
// Quick again; 0 means never.
func (c Config) ReplyCacheProbe() time.Duration {
	if c.ReplyCacheProbeSec < 0 {
		return 0
	}
	return time.Duration(c.ReplyCacheProbeSec) * time.Second
}

func (c Config) ShouldDeleteSession() bool {
	return c.DeleteSession == nil || *c.DeleteSession
}

func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// EnsureAdminPassword guarantees cfg.AdminPassword is non-empty, generating a
// cryptographically random strong password when neither env nor config supplied one.
func (c *Config) EnsureAdminPassword() (password string, generated bool) {
	c.AdminPassword = strings.TrimSpace(c.AdminPassword)
	if c.AdminPassword != "" {
		return c.AdminPassword, false
	}
	c.AdminPassword = GenerateStrongPassword(20)
	return c.AdminPassword, true
}

// GenerateStrongPassword creates a random strong password containing uppercase,
// lowercase, digits, and safe punctuation using crypto/rand.
func GenerateStrongPassword(length int) string {
	if length < 16 {
		length = 16
	}
	const (
		upper   = "ABCDEFGHJKLMNPQRSTUVWXYZ"
		lower   = "abcdefghijkmnopqrstuvwxyz"
		digits  = "23456789"
		symbols = "!@#%+=._-"
		all     = upper + lower + digits + symbols
	)
	pick := func(set string) byte {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(set))))
		if err != nil {
			panic(fmt.Errorf("crypto/rand failed: %w", err))
		}
		return set[n.Int64()]
	}
	buf := make([]byte, length)
	buf[0] = pick(upper)
	buf[1] = pick(lower)
	buf[2] = pick(digits)
	buf[3] = pick(symbols)
	for i := 4; i < length; i++ {
		buf[i] = pick(all)
	}
	for i := length - 1; i > 0; i-- {
		jBig, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			panic(fmt.Errorf("crypto/rand failed: %w", err))
		}
		j := int(jBig.Int64())
		buf[i], buf[j] = buf[j], buf[i]
	}
	return string(buf)
}

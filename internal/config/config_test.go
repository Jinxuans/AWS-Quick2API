package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quick2api/internal/clientversion"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadYAMLWithComments(t *testing.T) {
	t.Setenv("QUICK2API_REQUEST_LOG_CONTENT", "")
	path := writeConfig(t, `# gateway settings
listen_addrs:
  - 127.0.0.1:18082   # loopback
  - 172.17.0.1:18082
api_keys: [sk-a, sk-b]
delete_session: false
max_body_mb: 32
request_log_content: off   # must stay the string "off", not a bool
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.ListenAddrs) != 2 || cfg.ListenAddrs[1] != "172.17.0.1:18082" {
		t.Fatalf("listen_addrs = %v", cfg.ListenAddrs)
	}
	if len(cfg.APIKeys) != 2 || cfg.APIKeys[0] != "sk-a" {
		t.Fatalf("api_keys = %v", cfg.APIKeys)
	}
	if cfg.ShouldDeleteSession() {
		t.Fatal("delete_session: false was ignored")
	}
	if cfg.MaxBodyMB != 32 {
		t.Fatalf("max_body_mb = %d", cfg.MaxBodyMB)
	}
	if cfg.RequestLogContent != ContentOff {
		t.Fatalf("request_log_content = %q", cfg.RequestLogContent)
	}
	// Unset keys keep their defaults; the data paths sit in data/ next to
	// the config file.
	if cfg.SessionTTLSec != 300 || cfg.AccountsDir != filepath.Join(filepath.Dir(path), "data", "accounts") {
		t.Fatalf("defaults lost: ttl=%d accounts=%q", cfg.SessionTTLSec, cfg.AccountsDir)
	}
}

// Relative data paths resolve against data_dir, and a relative data_dir
// against the config file's directory, wherever the process started;
// absolute paths are kept.
func TestDataPathsResolveAgainstDataDir(t *testing.T) {
	t.Setenv("QUICK2API_DATA_DIR", "")
	t.Setenv("QUICK2API_ACCOUNTS_DIR", "")
	elsewhere := t.TempDir()
	keyFile := filepath.Join(elsewhere, "key.txt")
	path := writeConfig(t, "data_dir: state\nrequest_log_dir: logs\napi_key_file: "+filepath.ToSlash(keyFile)+"\nsession_state_file: sessions.json\nusage_state_file: usage.json\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(filepath.Dir(path), "state")
	for name, got := range map[string][2]string{
		"data_dir":            {cfg.DataDir, data},
		"accounts_dir":        {cfg.AccountsDir, filepath.Join(data, "accounts")},
		"request_log_dir":     {cfg.RequestLogDir, filepath.Join(data, "logs")},
		"api_key_policy_file": {cfg.APIKeyPolicyFile, filepath.Join(data, "api_key_policies.json")},
		"api_key_file":        {cfg.APIKeyFile, keyFile},
		"session_state_file":  {cfg.SessionStatePath(), filepath.Join(data, "sessions.json")},
		"usage_state_file":    {cfg.UsageStatePath(), filepath.Join(data, "usage.json")},
	} {
		if got[0] != got[1] {
			t.Errorf("%s = %q, want %q", name, got[0], got[1])
		}
	}

	// Without a config file, data/ is in the working directory; the derived
	// session state file is named after the listen address inside it.
	t.Setenv("QUICK2API_DATA_DIR", filepath.Join(elsewhere, "env-data"))
	bare, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(elsewhere, "env-data", "session_state_127.0.0.1_18082.json"); bare.SessionStatePath() != want {
		t.Fatalf("session state = %q, want %q", bare.SessionStatePath(), want)
	}
	if want := filepath.Join(elsewhere, "env-data", "usage_state_127.0.0.1_18082.json"); bare.UsageStatePath() != want {
		t.Fatalf("usage state = %q, want %q", bare.UsageStatePath(), want)
	}
	t.Setenv("QUICK2API_DATA_DIR", "")
	if bare, err = Load(""); err != nil || bare.AccountsDir != filepath.Join("data", "accounts") {
		t.Fatalf("accounts without a config file = %q (%v), want data/accounts", bare.AccountsDir, err)
	}
}

func TestLoadRejectsUnknownKey(t *testing.T) {
	path := writeConfig(t, "max_bodymb: 32\n")
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "max_bodymb") {
		t.Fatalf("expected unknown-key error naming max_bodymb, got %v", err)
	}
}

func TestLoadUserLocale(t *testing.T) {
	cfg, err := Load(writeConfig(t, "user_locale: zh-CN\n"))
	if err != nil || cfg.UserLocale != "zh-CN" {
		t.Fatalf("user_locale = %q, err %v", cfg.UserLocale, err)
	}
	if cfg, err = Load(writeConfig(t, "# unset\n")); err != nil || cfg.UserLocale != "en-US" {
		t.Fatalf("default user_locale = %q, err %v", cfg.UserLocale, err)
	}
	if _, err = Load(writeConfig(t, "user_locale: \"zh CN\"\n")); err == nil || !strings.Contains(err.Error(), "user_locale") {
		t.Fatalf("expected an invalid user_locale to be rejected, got %v", err)
	}
}

func TestLoadUserTimezone(t *testing.T) {
	cfg, err := Load(writeConfig(t, "user_timezone: Asia/Tokyo\n"))
	if err != nil || cfg.UserTimezone != "Asia/Tokyo" {
		t.Fatalf("user_timezone = %q, err %v", cfg.UserTimezone, err)
	}
	if cfg, err = Load(writeConfig(t, "# unset\n")); err != nil || cfg.UserTimezone != "UTC" {
		t.Fatalf("default user_timezone = %q, err %v", cfg.UserTimezone, err)
	}
	for _, bad := range []string{"Asia/Tokio", "Local", "+09:00", "../etc/passwd"} {
		if _, err = Load(writeConfig(t, "user_timezone: \""+bad+"\"\n")); err == nil || !strings.Contains(err.Error(), "user_timezone") {
			t.Fatalf("expected user_timezone %q to be rejected, got %v", bad, err)
		}
	}
}

func TestLoadQuotaRefresh(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want time.Duration
	}{
		{"# unset\n", 10 * time.Minute},
		{"quota_refresh_sec: 120\n", 2 * time.Minute},
		{"quota_refresh_sec: -1\n", 0},
	} {
		cfg, err := Load(writeConfig(t, tc.yaml))
		if err != nil || cfg.QuotaRefreshInterval() != tc.want {
			t.Fatalf("%q: interval = %v, err %v; want %v", tc.yaml, cfg.QuotaRefreshInterval(), err, tc.want)
		}
	}
	if _, err := Load(writeConfig(t, "quota_refresh_sec: 30\n")); err == nil || !strings.Contains(err.Error(), "quota_refresh_sec") {
		t.Fatalf("an interval under a minute must be rejected, got %v", err)
	}
}

func TestLoadOutpostCleanup(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want time.Duration
	}{
		{"# unset\n", 30 * time.Minute},
		{"outpost_cleanup_sec: 600\n", 10 * time.Minute},
		{"outpost_cleanup_sec: -1\n", 0},
	} {
		cfg, err := Load(writeConfig(t, tc.yaml))
		if err != nil || cfg.OutpostCleanupInterval() != tc.want {
			t.Fatalf("%q: interval = %v, err %v; want %v", tc.yaml, cfg.OutpostCleanupInterval(), err, tc.want)
		}
		if cfg.OutpostCleanupDryRun {
			t.Fatalf("%q: dry-run must be off unless asked for", tc.yaml)
		}
	}
	if _, err := Load(writeConfig(t, "outpost_cleanup_sec: 60\n")); err == nil || !strings.Contains(err.Error(), "outpost_cleanup_sec") {
		t.Fatalf("an interval under five minutes must be rejected, got %v", err)
	}
	cfg, err := Load(writeConfig(t, "outpost_cleanup_dry_run: true\n"))
	if err != nil || !cfg.OutpostCleanupDryRun {
		t.Fatalf("outpost_cleanup_dry_run: true loaded as %v, err %v", cfg.OutpostCleanupDryRun, err)
	}
}

// A request at effort max gets max_effort_request_timeout_sec when that is
// longer than request_timeout_sec; every other effort, and max with the key
// below 0, gets request_timeout_sec.
func TestRequestTimeoutForEffort(t *testing.T) {
	for _, tc := range []struct {
		yaml, effort string
		want         time.Duration
	}{
		{"# unset\n", "max", 30 * time.Minute},
		{"# unset\n", "high", 10 * time.Minute},
		{"# unset\n", "", 10 * time.Minute},
		{"max_effort_request_timeout_sec: 300\n", "max", 10 * time.Minute},
		{"max_effort_request_timeout_sec: -1\n", "max", 10 * time.Minute},
		{"request_timeout_sec: 2400\n", "max", 40 * time.Minute},
	} {
		cfg, err := Load(writeConfig(t, tc.yaml))
		if err != nil || cfg.RequestTimeoutFor(tc.effort) != tc.want {
			t.Fatalf("%q effort %q: timeout = %v, err %v; want %v", tc.yaml, tc.effort, cfg.RequestTimeoutFor(tc.effort), err, tc.want)
		}
	}
}

func TestLoadIsolationSweep(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want time.Duration
	}{
		{"# unset\n", 30 * time.Minute},
		{"isolation_sweep_sec: 600\n", 10 * time.Minute},
		{"isolation_sweep_sec: -1\n", 0},
	} {
		cfg, err := Load(writeConfig(t, tc.yaml))
		if err != nil || cfg.IsolationSweepInterval() != tc.want {
			t.Fatalf("%q: interval = %v, err %v; want %v", tc.yaml, cfg.IsolationSweepInterval(), err, tc.want)
		}
	}
	if _, err := Load(writeConfig(t, "isolation_sweep_sec: 60\n")); err == nil || !strings.Contains(err.Error(), "isolation_sweep_sec") {
		t.Fatalf("an interval under five minutes must be rejected, got %v", err)
	}
}

func TestLoadClientVersion(t *testing.T) {
	cfg, err := Load(writeConfig(t, "# unset\n"))
	if err != nil || cfg.ClientVersion != clientversion.Default {
		t.Fatalf("default client_version = %q, err %v", cfg.ClientVersion, err)
	}
	cfg, err = Load(writeConfig(t, "client_version: \" 1.2.4800 \"\n"))
	if err != nil || cfg.ClientVersion != "1.2.4800" {
		t.Fatalf("client_version 1.2.4800 loaded as %q, err %v", cfg.ClientVersion, err)
	}
	for _, bad := range []string{"client_version: \"1.2\"\n", "client_version: \"v1.2.4759\"\n", "client_version: \"1.2.4759 beta\"\n"} {
		if _, err := Load(writeConfig(t, bad)); err == nil || !strings.Contains(err.Error(), "client_version") {
			t.Fatalf("%q must be rejected naming the key, got %v", bad, err)
		}
	}
	if _, err := Load(writeConfig(t, "alert_trial_days: -1\n")); err == nil || !strings.Contains(err.Error(), "alert_trial_days") {
		t.Fatalf("a negative alert_trial_days must be rejected, got %v", err)
	}
}

func TestLoadOutpostCleanupParallel(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want int
	}{
		{"# unset\n", 4},
		{"outpost_cleanup_parallel: 1\n", 1},
		{"outpost_cleanup_parallel: 16\n", 16},
	} {
		cfg, err := Load(writeConfig(t, tc.yaml))
		if err != nil || cfg.OutpostCleanupWorkers() != tc.want {
			t.Fatalf("%q: workers = %d, err %v; want %d", tc.yaml, cfg.OutpostCleanupWorkers(), err, tc.want)
		}
	}
	for _, bad := range []string{"outpost_cleanup_parallel: 17\n", "outpost_cleanup_parallel: -1\n"} {
		if _, err := Load(writeConfig(t, bad)); err == nil || !strings.Contains(err.Error(), "outpost_cleanup_parallel") {
			t.Fatalf("%q must be rejected naming the key, got %v", bad, err)
		}
	}
}

func TestLoadPreloadDemote(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want time.Duration
	}{
		{"# unset\n", time.Hour},
		{"preload_demote_sec: 600\n", 10 * time.Minute},
		{"preload_demote_sec: -1\n", 0},
	} {
		cfg, err := Load(writeConfig(t, tc.yaml))
		if err != nil || cfg.PreloadDemoteHalfLife() != tc.want {
			t.Fatalf("%q: half-life = %v, err %v; want %v", tc.yaml, cfg.PreloadDemoteHalfLife(), err, tc.want)
		}
	}
	if _, err := Load(writeConfig(t, "preload_demote_sec: 30\n")); err == nil || !strings.Contains(err.Error(), "preload_demote_sec") {
		t.Fatalf("a half-life under a minute must be rejected, got %v", err)
	}
}

func TestLoadEmptyFileUsesDefaults(t *testing.T) {
	path := writeConfig(t, "# everything commented out\n")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxBodyMB != 64 || len(cfg.ListenAddrs) != 1 {
		t.Fatalf("expected defaults, got max_body_mb=%d listen=%v", cfg.MaxBodyMB, cfg.ListenAddrs)
	}
}

func TestCloudSkillsAutoDisableDefaultsOnAndCanBeTurnedOff(t *testing.T) {
	t.Setenv("QUICK2API_CLOUD_SKILLS_AUTO_DISABLE", "")
	cfg, err := Load(writeConfig(t, "# nothing set\n"))
	if err != nil || !cfg.CloudSkillsAutoDisable {
		t.Fatalf("default: on=%v err=%v, want on", cfg.CloudSkillsAutoDisable, err)
	}
	cfg, err = Load(writeConfig(t, "cloud_skills_auto_disable: false\n"))
	if err != nil || cfg.CloudSkillsAutoDisable {
		t.Fatalf("explicit false: on=%v err=%v, want off", cfg.CloudSkillsAutoDisable, err)
	}
}

func TestClaudeIdentityDefaultsOnAndCanBeTurnedOff(t *testing.T) {
	t.Setenv("QUICK2API_CLAUDE_IDENTITY", "")
	cfg, err := Load(writeConfig(t, "# nothing set\n"))
	if err != nil || !cfg.ClaudeIdentity {
		t.Fatalf("default: on=%v err=%v, want on", cfg.ClaudeIdentity, err)
	}
	cfg, err = Load(writeConfig(t, "claude_identity: false\n"))
	if err != nil || cfg.ClaudeIdentity {
		t.Fatalf("explicit false: on=%v err=%v, want off", cfg.ClaudeIdentity, err)
	}
	t.Setenv("QUICK2API_CLAUDE_IDENTITY", "false")
	cfg, err = Load(writeConfig(t, "claude_identity: true\n"))
	if err != nil || cfg.ClaudeIdentity {
		t.Fatalf("env false over file true: on=%v err=%v, want off", cfg.ClaudeIdentity, err)
	}
}

func TestRedactAccountIdentityDefaultsOnAndCanBeTurnedOff(t *testing.T) {
	t.Setenv("QUICK2API_REDACT_ACCOUNT_IDENTITY", "")
	cfg, err := Load(writeConfig(t, "# nothing set\n"))
	if err != nil || !cfg.RedactAccountIdentity {
		t.Fatalf("default: on=%v err=%v, want on", cfg.RedactAccountIdentity, err)
	}
	cfg, err = Load(writeConfig(t, "redact_account_identity: false\n"))
	if err != nil || cfg.RedactAccountIdentity {
		t.Fatalf("explicit false: on=%v err=%v, want off", cfg.RedactAccountIdentity, err)
	}
	t.Setenv("QUICK2API_REDACT_ACCOUNT_IDENTITY", "false")
	cfg, err = Load(writeConfig(t, "redact_account_identity: true\n"))
	if err != nil || cfg.RedactAccountIdentity {
		t.Fatalf("env false over file true: on=%v err=%v, want off", cfg.RedactAccountIdentity, err)
	}
}

func TestQuickSystemPromptIsOffByDefaultAndBounded(t *testing.T) {
	cfg, err := Load(writeConfig(t, "# nothing set\n"))
	if err != nil || cfg.QuickSystemPrompt != "" {
		t.Fatalf("default: %q err=%v, want no system_prompt", cfg.QuickSystemPrompt, err)
	}
	if cfg, err = Load(writeConfig(t, "quick_system_prompt: \"Be brief.\"\n")); err != nil || cfg.QuickSystemPrompt != "Be brief." {
		t.Fatalf("set: %q err=%v", cfg.QuickSystemPrompt, err)
	}
	if _, err = Load(writeConfig(t, "quick_system_prompt: \""+strings.Repeat("x", MaxQuickSystemPrompt+1)+"\"\n")); err == nil {
		t.Fatal("a quick_system_prompt over the limit must be refused")
	}
}

func TestSelfUpdateIsOffByDefaultAndEnvCanLockIt(t *testing.T) {
	t.Setenv("QUICK2API_SELF_UPDATE", "")
	cfg, err := Load(writeConfig(t, "# nothing set\n"))
	if err != nil || cfg.SelfUpdate {
		t.Fatalf("default: on=%v err=%v, want off", cfg.SelfUpdate, err)
	}
	cfg, err = Load(writeConfig(t, "self_update: true\n"))
	if err != nil || !cfg.SelfUpdate {
		t.Fatalf("explicit true: on=%v err=%v, want on", cfg.SelfUpdate, err)
	}
	t.Setenv("QUICK2API_SELF_UPDATE", "false")
	cfg, err = Load(writeConfig(t, "self_update: true\n"))
	if err != nil || cfg.SelfUpdate {
		t.Fatalf("env false over file true: on=%v err=%v, want off", cfg.SelfUpdate, err)
	}
	if got := EnvLocked()["self_update"]; got != "QUICK2API_SELF_UPDATE" {
		t.Fatalf("the console must see the key as locked, got %q", got)
	}
}

func TestExampleConfigLoads(t *testing.T) {
	t.Setenv("QUICK2API_REQUEST_LOG_CONTENT", "")
	if _, err := Load(filepath.Join("..", "..", "config.example.yaml")); err != nil {
		t.Fatalf("config.example.yaml: %v", err)
	}
}

func TestAdminPasswordEnvAndStrongGeneration(t *testing.T) {
	cfgPath := writeConfig(t, "admin_password: from-file\n")

	t.Setenv("QUICK2API_ADMIN_PASSWORD", "")
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	p, gen := cfg.EnsureAdminPassword()
	if gen || p != "from-file" {
		t.Fatalf("expected from-file password without generation, got p=%q gen=%v", p, gen)
	}

	// Env var overrides config file.
	t.Setenv("QUICK2API_ADMIN_PASSWORD", "from-env-strong")
	cfg2, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	p2, gen2 := cfg2.EnsureAdminPassword()
	if gen2 || p2 != "from-env-strong" {
		t.Fatalf("expected env override, got p=%q gen=%v", p2, gen2)
	}

	// Empty in both file and env -> generates unique strong password.
	t.Setenv("QUICK2API_ADMIN_PASSWORD", "")
	cfg3 := Default()
	p3, gen3 := cfg3.EnsureAdminPassword()
	if !gen3 || len(p3) < 20 {
		t.Fatalf("expected generated >=20 char password, got len=%d gen=%v", len(p3), gen3)
	}
	hasUpper := strings.ContainsAny(p3, "ABCDEFGHJKLMNPQRSTUVWXYZ")
	hasLower := strings.ContainsAny(p3, "abcdefghijkmnopqrstuvwxyz")
	hasDigit := strings.ContainsAny(p3, "23456789")
	hasSym := strings.ContainsAny(p3, "!@#%+=._-")
	if !hasUpper || !hasLower || !hasDigit || !hasSym {
		t.Fatalf("generated password missing required character classes: %q", p3)
	}
	cfg4 := Default()
	p4, _ := cfg4.EnsureAdminPassword()
	if p4 == p3 {
		t.Fatal("two generated passwords collided")
	}
}

func TestWarmSpareDefaultsOnAndCanBeTunedOrTurnedOff(t *testing.T) {
	cfg, err := Load(writeConfig(t, ""))
	if err != nil || cfg.WarmSpare() != 300*time.Second {
		t.Fatalf("default: %v err=%v, want 5m", cfg.WarmSpare(), err)
	}
	cfg, err = Load(writeConfig(t, "warm_spare_sec: 90\n"))
	if err != nil || cfg.WarmSpare() != 90*time.Second {
		t.Fatalf("explicit 90: %v err=%v", cfg.WarmSpare(), err)
	}
	cfg, err = Load(writeConfig(t, "warm_spare_sec: -1\n"))
	if err != nil || cfg.WarmSpare() != 0 {
		t.Fatalf("explicit -1: %v err=%v, want off", cfg.WarmSpare(), err)
	}
}

func TestWarmSpareMaxDefaultsToAutoAndRejectsNegative(t *testing.T) {
	cfg, err := Load(writeConfig(t, ""))
	if err != nil || cfg.WarmSpareMax != 0 {
		t.Fatalf("default: %d err=%v, want 0 (sized by the arrival rate)", cfg.WarmSpareMax, err)
	}
	cfg, err = Load(writeConfig(t, "warm_spare_max: 2\n"))
	if err != nil || cfg.WarmSpareMax != 2 {
		t.Fatalf("explicit 2: %d err=%v", cfg.WarmSpareMax, err)
	}
	if _, err = Load(writeConfig(t, "warm_spare_max: -1\n")); err == nil {
		t.Fatal("a negative warm_spare_max must be rejected")
	}
}

func TestReplyCacheDefaultsOffAndNormalizesItsBounds(t *testing.T) {
	cfg, err := Load(writeConfig(t, ""))
	if err != nil || cfg.ReplyCacheTTL() != 0 || cfg.ReplyCacheProbe() != 10*time.Minute ||
		cfg.ReplyCacheVariants != 3 || cfg.ReplyCacheMaxChars != 200 || cfg.ReplyCacheEntries != 512 {
		t.Fatalf("defaults: %+v err=%v", cfg, err)
	}
	cfg, err = Load(writeConfig(t, "reply_cache_sec: 3600\nreply_cache_probe_sec: -1\nreply_cache_variants: 5\n"))
	if err != nil || cfg.ReplyCacheTTL() != time.Hour || cfg.ReplyCacheProbe() != 0 || cfg.ReplyCacheVariants != 5 {
		t.Fatalf("explicit: ttl=%v probe=%v variants=%d err=%v", cfg.ReplyCacheTTL(), cfg.ReplyCacheProbe(), cfg.ReplyCacheVariants, err)
	}
	cfg, err = Load(writeConfig(t, "reply_cache_sec: -5\nreply_cache_variants: -1\nreply_cache_entries: 0\n"))
	if err != nil || cfg.ReplyCacheTTL() != 0 || cfg.ReplyCacheVariants != 3 || cfg.ReplyCacheEntries != 512 {
		t.Fatalf("a negative ttl is off and bad bounds fall back: %+v err=%v", cfg, err)
	}
}

func TestLoadQuotaWeighting(t *testing.T) {
	cfg, err := Load(writeConfig(t, "# unset\n"))
	if err != nil || cfg.QuotaWeighting != "even" {
		t.Fatalf("default quota_weighting = %q, err %v; want \"even\"", cfg.QuotaWeighting, err)
	}
	cfg, err = Load(writeConfig(t, "quota_weighting: stagger\n"))
	if err != nil || cfg.QuotaWeighting != "stagger" {
		t.Fatalf("quota_weighting = %q, err %v; want \"stagger\"", cfg.QuotaWeighting, err)
	}
	if _, err := Load(writeConfig(t, "quota_weighting: random\n")); err == nil || !strings.Contains(err.Error(), "quota_weighting") {
		t.Fatalf("an unknown weighting must be rejected, got %v", err)
	}
}

// client_ip_header names the one forwarding header believed behind a trusted
// proxy: empty means the default, the name is canonicalized the way net/http
// stores it, and anything that is not one header name is refused.
func TestClientIPHeaderNormalization(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"", DefaultClientIPHeader},
		{"   ", DefaultClientIPHeader},
		{"  X-Forwarded-For  ", "X-Forwarded-For"},
		{"x-real-ip", "X-Real-Ip"},
		{"CF-Connecting-IP", "Cf-Connecting-Ip"},
	} {
		got, err := NormalizeClientIPHeader(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("NormalizeClientIPHeader(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
		}
	}
	for _, bad := range []string{
		"X Forwarded For", "X-Forwarded-For, X-Real-IP", "X-Forwarded-For:",
		`"X-Forwarded-For"`, "X-Forwärts",
	} {
		if _, err := NormalizeClientIPHeader(bad); err == nil || !strings.Contains(err.Error(), "client_ip_header") {
			t.Errorf("NormalizeClientIPHeader(%q) = %v, want a client_ip_header error", bad, err)
		}
	}
}

// Parse applies that validation: a hand-edited file and a console save both
// refuse a bad client_ip_header, and the default is read from a file that
// omits it.
func TestClientIPHeaderInConfigFile(t *testing.T) {
	cfg, err := Load(writeConfig(t, "client_ip_header: x-real-ip\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClientIPHeader != "X-Real-Ip" {
		t.Fatalf("client_ip_header = %q, want X-Real-Ip", cfg.ClientIPHeader)
	}
	plain, err := Load(writeConfig(t, "debug: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if plain.ClientIPHeader != DefaultClientIPHeader {
		t.Fatalf("client_ip_header = %q, want the default %q", plain.ClientIPHeader, DefaultClientIPHeader)
	}
	if _, err := Load(writeConfig(t, "client_ip_header: \"X Forwarded For\"\n")); err == nil || !strings.Contains(err.Error(), "client_ip_header") {
		t.Fatalf("Load accepted a bad client_ip_header: %v", err)
	}
}

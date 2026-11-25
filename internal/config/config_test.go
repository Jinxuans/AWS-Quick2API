package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	// Unset keys keep their defaults.
	if cfg.SessionTTLSec != 300 || cfg.AccountsFile != "accounts.json" {
		t.Fatalf("defaults lost: ttl=%d accounts=%q", cfg.SessionTTLSec, cfg.AccountsFile)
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

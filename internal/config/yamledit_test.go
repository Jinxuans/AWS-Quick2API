package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An edit must leave the rest of the file as the user wrote it: a yaml.v3
// round trip would drop every blank line and reflow the lists.
func TestSetFieldsRewritesOnlyTheEditedLines(t *testing.T) {
	src := strings.Join([]string{
		"# header",
		"",
		"# listen comment",
		"listen_addrs:",
		"  - 127.0.0.1:18082",
		"",
		"max_concurrent_turns: 300 # per host",
		"",
		"# trailing keys",
		"debug: false",
		"",
	}, "\r\n")
	out, err := SetFields([]byte(src), map[string]any{
		"listen_addrs":         []string{"127.0.0.1:1", "0.0.0.0:2"},
		"max_concurrent_turns": 900,
		"user_timezone":        "Asia/Shanghai",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"# header",
		"",
		"# listen comment",
		"listen_addrs:",
		"  - 127.0.0.1:1",
		"  - 0.0.0.0:2",
		"",
		"max_concurrent_turns: 900 # per host",
		"",
		"# trailing keys",
		"debug: false",
		"user_timezone: Asia/Shanghai",
		"",
	}, "\r\n")
	if string(out) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}
	cfg, err := Parse(out, "edited")
	if err != nil || cfg.MaxConcurrentTurn != 900 || cfg.UserTimezone != "Asia/Shanghai" || len(cfg.ListenAddrs) != 2 {
		t.Fatalf("edited file reads back as %+v, %v", cfg, err)
	}
}

// Retired keys leave with their comments and one blank line each, wherever
// they sit (between keys, in a run, at the end, inside a list), and the
// rest of the file, the header included, stays byte for byte.
func TestRemoveKeysTakesTheCommentAndOneBlankLine(t *testing.T) {
	src := strings.Join([]string{
		"# header",
		"# more header",
		"listen_addrs:",
		"  - 127.0.0.1:18082",
		"",
		"# retired one",
		"# second line",
		"session_ttl_sec: 600",
		"",
		"# kept",
		"debug: true",
		"",
		"cors_allowed_origins:",
		"  # nested comment",
		"  - https://a.example",
		"",
		"# retired two",
		"reply_cache_sec: 3600",
		"",
		"log_retention_days: 7 # a week",
		"",
		"# retired last",
		"request_log: true",
		"",
	}, "\r\n")
	out, err := RemoveKeys([]byte(src), []string{"session_ttl_sec", "cors_allowed_origins", "reply_cache_sec", "request_log"})
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Join([]string{
		"# header",
		"# more header",
		"listen_addrs:",
		"  - 127.0.0.1:18082",
		"",
		"# kept",
		"debug: true",
		"",
		"log_retention_days: 7 # a week",
		"",
	}, "\r\n")
	if string(out) != want {
		t.Fatalf("got:\n%q\nwant:\n%q", out, want)
	}
	cfg, err := Parse(out, "cleaned")
	if err != nil || len(cfg.Retired) != 0 || !cfg.Debug || cfg.LogRetentionDays != 7 {
		t.Fatalf("cleaned file reads back as %+v, %v", cfg, err)
	}
}

// The first key keeps the comment above it, which may be the file's header;
// a key the file lacks changes nothing.
func TestRemoveKeysKeepsTheHeader(t *testing.T) {
	src := "# quick2api config\nsession_ttl_sec: 600\n\ndebug: true\n"
	out, err := RemoveKeys([]byte(src), []string{"session_ttl_sec", "warm_spare_sec"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "# quick2api config\n\ndebug: true\n"; string(out) != want {
		t.Fatalf("got %q, want %q", out, want)
	}
	if out, _ := RemoveKeys([]byte(src), []string{"warm_spare_sec"}); string(out) != src {
		t.Fatalf("an absent key changed the file: %q", out)
	}
}

func TestSetFieldsOnTheExampleConfigTouchesNothingElse(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := SetFields(src, map[string]any{"log_retention_days": 7, "api_keys": []string{}, "proxy_url": "socks5h://127.0.0.1:1080"})
	if err != nil {
		t.Fatal(err)
	}
	before := strings.Split(strings.ReplaceAll(string(src), "\r\n", "\n"), "\n")
	after := strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n")
	// api_keys shrinks from two lines to one; nothing else moves.
	if len(after) != len(before)-1 {
		t.Fatalf("line count %d -> %d", len(before), len(after))
	}
	var changed []string
	for i, j := 0, 0; i < len(before); i, j = i+1, j+1 {
		if before[i] == "api_keys:" {
			changed = append(changed, after[j])
			i++ // the list item the flow form replaced
			continue
		}
		if before[i] != after[j] {
			changed = append(changed, after[j])
		}
	}
	want := []string{"api_keys: []", `proxy_url: socks5h://127.0.0.1:1080`, "log_retention_days: 7"}
	if strings.Join(changed, "|") != strings.Join(want, "|") {
		t.Fatalf("changed lines = %q, want %q", changed, want)
	}
	if _, err := Parse(out, "edited example"); err != nil {
		t.Fatal(err)
	}
}

func TestEnvLockedNamesTheOverridingVariable(t *testing.T) {
	t.Setenv("QUICK2API_PROXY_URL", "http://127.0.0.1:3128")
	t.Setenv("QUICK2API_DEBUG", "no") // not a value the override accepts
	locked := EnvLocked()
	if locked["proxy_url"] != "QUICK2API_PROXY_URL" {
		t.Fatalf("proxy_url lock = %q", locked["proxy_url"])
	}
	if _, ok := locked["debug"]; ok {
		t.Fatal("an ignored QUICK2API_DEBUG value must not lock debug")
	}
}

// A key the file does not mention already reads as its default. A console
// save must not append it: v1.3.0 decodes config.yaml with KnownFields and
// would refuse to start on a key it has never heard of.
func TestSetFieldsSkipsAbsentKeysAtTheirDefaults(t *testing.T) {
	src := []byte("# mine\nmax_concurrent_turns: 300\n")
	// Both keys are absent and at their defaults here.
	out, err := SetFields(src, map[string]any{"log_retention_days": 14, "debug": false})
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != string(src) {
		t.Fatalf("a default-valued absent key was written:\n%s", out)
	}
}

// An absent key the admin changed is still written, even though the file did
// not mention it; rollback needs the key removed first.
func TestSetFieldsAppendsAbsentKeyWithNonDefaultValue(t *testing.T) {
	src := []byte("max_concurrent_turns: 300\n")
	out, err := SetFields(src, map[string]any{"log_retention_days": 7})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "log_retention_days: 7\n") {
		t.Fatalf("changed absent key not appended:\n%s", out)
	}
	cfg, err := Parse(out, "edited")
	if err != nil || cfg.LogRetentionDays != 7 || cfg.MaxConcurrentTurn != 300 {
		t.Fatalf("edited file reads back as %+v, %v", cfg, err)
	}
}

// A key the file already carries is rewritten even when the new value equals
// the default.
func TestSetFieldsUpdatesPresentKeyToDefault(t *testing.T) {
	src := []byte("log_retention_days: 7\n")
	out, err := SetFields(src, map[string]any{"log_retention_days": 14})
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "log_retention_days: 14\n" {
		t.Fatalf("present key not rewritten:\n%s", out)
	}
}

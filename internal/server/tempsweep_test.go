package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quick2api/internal/apikeys"
	"quick2api/internal/auth"
	"quick2api/internal/config"
	"quick2api/internal/convlog"
	"quick2api/internal/telemetry"
	"quick2api/internal/tempfiles"
	"quick2api/internal/update"
)

// Every temp sweep must leave real files alone, however old they are, and
// remove only its own temp pattern. The names mirror the data directory:
// accounts, key policies, admin sessions, session/usage state, the index and
// a stored attachment.
func TestTempSweepsKeepRealFiles(t *testing.T) {
	root := t.TempDir()
	logs := filepath.Join(root, "logs")
	media := filepath.Join(logs, "media", "ab")
	for _, dir := range []string{filepath.Join(logs, "sessions"), media} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Now().Add(-2 * time.Hour)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	accountPath := filepath.Join(root, "a@b.com__acct.json")
	real := []string{
		filepath.Join(root, "config.yaml"),
		accountPath,
		filepath.Join(root, "api_key_policies.json"),
		filepath.Join(root, "admin_sessions.json"),
		filepath.Join(root, "session_state_x.json"),
		filepath.Join(root, "usage_state_x.json"),
		filepath.Join(logs, "sessions", "index.jsonl"),
		filepath.Join(media, "deadbeef.png"),
	}
	for _, path := range real {
		write(path)
	}
	for path, content := range map[string]string{
		accountPath: `{"id":"acct","tenant_url":"https://cell.example","access_token":"at","access_token_expiry":2000000000}`,
		filepath.Join(root, "api_key_policies.json"): `{"keys":{}}`,
		filepath.Join(root, "usage_state_x.json"):    `{"version":1}`,
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Now().Add(-2 * time.Hour)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	// One temp file per sweep site, all old enough to be swept.
	temps := []string{
		filepath.Join(root, ".a@b.com__acct.json-123.tmp"),
		filepath.Join(root, ".config.yaml-123.tmp"),
		filepath.Join(root, ".api_key.txt-123.tmp"),
		filepath.Join(root, "api_key_policies.json.123.tmp"),
		filepath.Join(root, ".admin_sessions.json-123.tmp"),
		filepath.Join(root, ".session_state_x.json-123.tmp"),
		filepath.Join(root, ".usage_state_x.json-123.tmp"),
		filepath.Join(logs, "sessions", "index.jsonl.456.tmp"),
		filepath.Join(media, ".tmp-deadbeef-1"),
		filepath.Join(root, ".quick2api-write-123"),
	}
	for _, path := range temps {
		write(path)
	}

	// Every site's own entry point, in the order the server starts them.
	if _, err := config.Load(filepath.Join(root, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.APIKeys = []string{"sk-test"}
	cfg.APIKeyFile = filepath.Join(root, "api_key.txt")
	if _, _, err := cfg.EnsureAPIKey(); err != nil {
		t.Fatal(err)
	}
	if _, err := apikeys.Open(filepath.Join(root, "api_key_policies.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := telemetry.NewMetrics().Load(filepath.Join(root, "usage_state_x.json")); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(t)
	// The fixture is not a real state file, so its read may fail; the sweep
	// runs before the read either way.
	_, _, _ = srv.manager.EnableSessionState(filepath.Join(root, "session_state_x.json"))
	requestLog, err := convlog.Open(logs, 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer requestLog.Close()
	if _, err := auth.NewStore(root, 5*time.Minute, ""); err != nil {
		t.Fatal(err)
	}
	if err := update.CheckWritable(filepath.Join(root, "quick2api")); err != nil {
		t.Fatal(err)
	}

	for _, path := range temps {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("temp file survived its sweep: %s (%v)", filepath.Base(path), err)
		}
	}
	for _, path := range real {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("a real file was swept: %s (%v)", filepath.Base(path), err)
		}
	}

	// The generic pattern used by accounts, config, quick state and the
	// admin session writer, called directly with a real-looking sibling.
	if err := os.WriteFile(filepath.Join(root, "notes.tmp"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tempfiles.Sweep(root, ".*.tmp", tempfiles.StaleAge); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "notes.tmp")); err != nil {
		t.Fatalf("a file without the leading dot must survive the hidden-temp sweep: %v", err)
	}
	if _, err := os.Stat(accountPath); err != nil || !strings.HasSuffix(accountPath, ".json") {
		t.Fatalf("the account file must survive: %v", err)
	}
}

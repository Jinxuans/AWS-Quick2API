package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"quick2api/internal/quick"
)

// configFieldApply reports the console's live/restart label for one key.
func configFieldApply(t *testing.T, srv *Server, key string) string {
	t.Helper()
	w := serve(t, srv, http.MethodGet, "/admin/config", "sk-test-admin", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET config = %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Fields []struct {
			Key   string `json:"key"`
			Apply string `json:"apply"`
		} `json:"fields"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	for _, field := range resp.Fields {
		if field.Key == key {
			return field.Apply
		}
	}
	t.Fatalf("%s is not a config field", key)
	return ""
}

// The keys this branch adds to the ones the console already edits: each
// label must match what applyConfig does with the key, and a save must reach
// the component that holds the value.
func TestConfigApplyCoversIntegratedKeys(t *testing.T) {
	srv := newTestServer(t)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("api_keys:\n  - sk-test-secret\nadmin_api_keys:\n  - sk-test-admin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.SetConfigFile(cfgPath)

	// Read from the running config at use time, or pushed to the manager.
	for _, tc := range []struct {
		key   string
		value any
		// effect reports what the next request does with the saved value.
		effect func() bool
		why    string
	}{
		{"staging_mode", "import", func() bool { return srv.manager.StagingImport() }, "fresh sessions import the earlier parts"},
		{"pending_tool_retire_sec", 120, func() bool { return srv.manager.PendingToolRetire() == 120*time.Second }, "a waiting session is retired after 120 s"},
		{"prompt_affinity_sec", 45, func() bool { return srv.manager.PromptAffinity() == 45*time.Second }, "an account stays preferred for 45 s"},
		{"experiment_percent", 0, func() bool { return srv.manager.Cohort("t1") == quick.CohortControl }, "every account is the control"},
		{"enforce_max_tokens", true, func() bool { return srv.conf().EnforceMaxTokens }, "a request's output limit cuts the reply"},
		{"redact_account_identity", false, func() bool { return !srv.conf().RedactAccountIdentity }, "replies keep the serving account's identity"},
		{"quick_system_prompt", "Answer in one line.", func() bool { return srv.conf().QuickSystemPrompt == "Answer in one line." }, "user messages carry it"},
	} {
		resp := putConfigField(t, srv, tc.key, tc.value)
		if !hasKey(resp.Applied, tc.key) || hasKey(resp.Restart, tc.key) {
			t.Fatalf("%s: applied=%v restart=%v; want a live key", tc.key, resp.Applied, resp.Restart)
		}
		if got := configFieldApply(t, srv, tc.key); got != applyHot {
			t.Fatalf("%s: console label %q, want %q", tc.key, got, applyHot)
		}
		if !tc.effect() {
			t.Fatalf("%s saved but %s", tc.key, tc.why)
		}
	}

	// The pool's device is picked when a conversation dials: a save reaches
	// the conversations opened after it, and the console says so.
	resp := putConfigField(t, srv, "device_pool", true)
	if !hasKey(resp.Applied, "device_pool") || hasKey(resp.Restart, "device_pool") {
		t.Fatalf("device_pool: applied=%v restart=%v; want an applied key", resp.Applied, resp.Restart)
	}
	if got := configFieldApply(t, srv, "device_pool"); got != applyNewSessions {
		t.Fatalf("device_pool: console label %q, want %q", got, applyNewSessions)
	}
	if !srv.manager.DevicePool() {
		t.Fatal("device_pool saved but the manager still dials a new device per conversation")
	}
}

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/config"
	"quick2api/internal/quick"
)

const testConfigYAML = `# test config

api_keys:
  - sk-test-secret-0001

admin_api_keys:
  - sk-test-admin-0001

# turns at once
max_concurrent_turns: 300

listen_addrs:
  - 127.0.0.1:18082
`

// newConfigServer runs a Server from a real config.yaml, as main does.
func newConfigServer(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	accounts := newAccountsDir(t, `{"accounts":[{"id":"t1","tenant_url":"https://example.invalid","access_token":"at","access_token_expiry":2000000000}]}`)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(testConfigYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AccountsDir = accounts
	store, err := auth.NewStore(cfg.AccountsDir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := quick.NewManager(store, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	srv := New(cfg, store, mgr)
	srv.SetConfigFile(path)
	return srv, path
}

func adminCall(t *testing.T, srv *Server, cookie *http.Cookie, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var reader *strings.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = strings.NewReader(string(data))
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, reader)
	req.AddCookie(cookie)
	req.Header.Set(adminCSRFHeader, adminCSRFValue)
	withConsoleOrigin(req)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func configHash(t *testing.T, srv *Server, cookie *http.Cookie) string {
	t.Helper()
	code, view := adminCall(t, srv, cookie, http.MethodGet, "/admin/config", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /admin/config: %d %v", code, view)
	}
	return view["hash"].(string)
}

func configField(view map[string]any, key string) map[string]any {
	for _, f := range view["fields"].([]any) {
		if field := f.(map[string]any); field["key"] == key {
			return field
		}
	}
	return nil
}

// orphan_grace_sec reaches the session manager at start and on a console
// save, without a restart.
func TestConfigEditAppliesOrphanGrace(t *testing.T) {
	srv, _ := newConfigServer(t)
	if got := srv.manager.OrphanGrace(); got != 90*time.Second {
		t.Fatalf("grace at start %s, want the 90s default", got)
	}
	cookie := adminCookie(t, srv)
	hash := configHash(t, srv, cookie)
	code, change := adminCall(t, srv, cookie, http.MethodPut, "/admin/config", map[string]any{
		"hash": hash, "values": map[string]any{"orphan_grace_sec": 12},
	})
	if got, _ := change["applied"].([]any); code != http.StatusOK || len(got) != 1 || got[0] != "orphan_grace_sec" {
		t.Fatalf("PUT: %d %v", code, change)
	}
	if got := srv.manager.OrphanGrace(); got != 12*time.Second {
		t.Fatalf("grace after the save %s, want 12s", got)
	}
}

// affinity_wait_sec and affinity_wait_min_tokens reach the session manager at
// start and on a console save, without a restart.
func TestConfigEditAppliesAffinityWait(t *testing.T) {
	srv, _ := newConfigServer(t)
	if wait, tokens := srv.manager.AffinityWait(); wait != 5*time.Second || tokens != 50000 {
		t.Fatalf("affinity wait at start %s / %d tokens, want the 5s / 50000 defaults", wait, tokens)
	}
	cookie := adminCookie(t, srv)
	hash := configHash(t, srv, cookie)
	code, change := adminCall(t, srv, cookie, http.MethodPut, "/admin/config", map[string]any{
		"hash": hash, "values": map[string]any{"affinity_wait_sec": 9, "affinity_wait_min_tokens": 1234},
	})
	if got, _ := change["applied"].([]any); code != http.StatusOK || len(got) != 2 {
		t.Fatalf("PUT: %d %v", code, change)
	}
	if wait, tokens := srv.manager.AffinityWait(); wait != 9*time.Second || tokens != 1234 {
		t.Fatalf("affinity wait after the save %s / %d tokens, want 9s / 1234", wait, tokens)
	}
}

// A saved setting runs at once when it can; one only a restart applies is
// written and reported, while the process keeps the value it runs with.
func TestConfigEditAppliesAtOnceOrWaitsForRestart(t *testing.T) {
	srv, path := newConfigServer(t)
	cookie := adminCookie(t, srv)
	hash := configHash(t, srv, cookie)

	code, change := adminCall(t, srv, cookie, http.MethodPut, "/admin/config", map[string]any{
		"hash":   hash,
		"values": map[string]any{"max_concurrent_turns": 900, "listen_addrs": []string{"127.0.0.1:19999"}},
	})
	if code != http.StatusOK {
		t.Fatalf("PUT: %d %v", code, change)
	}
	if got := change["applied"].([]any); len(got) != 1 || got[0] != "max_concurrent_turns" {
		t.Fatalf("applied = %v", got)
	}
	if got := change["restart"].([]any); len(got) != 1 || got[0] != "listen_addrs" {
		t.Fatalf("restart = %v", got)
	}
	if srv.conf().MaxConcurrentTurn != 900 || srv.conf().ListenAddrs[0] != "127.0.0.1:18082" {
		t.Fatalf("running config: turns %d, listen %v", srv.conf().MaxConcurrentTurn, srv.conf().ListenAddrs)
	}
	if srv.conf().AccountsDir == "" || filepath.Dir(srv.conf().AccountsDir) == srv.conf().DataDir {
		t.Fatalf("a save moved the running accounts directory to %q", srv.conf().AccountsDir)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "# turns at once\nmax_concurrent_turns: 900\n") || !strings.Contains(string(data), "# test config\n\napi_keys:") {
		t.Fatalf("the file lost its comments or blank lines:\n%s", data)
	}

	_, view := adminCall(t, srv, cookie, http.MethodGet, "/admin/config", nil)
	if field := configField(view, "listen_addrs"); field["pending_restart"] != true {
		t.Fatalf("listen_addrs view = %v", field)
	}
	if strings.Contains(string(mustJSON(view)), "sk-test-secret-0001") {
		t.Fatal("GET /admin/config returned a full API key")
	}

	// An edit based on a stale read is refused.
	if code, body := adminCall(t, srv, cookie, http.MethodPut, "/admin/config", map[string]any{
		"hash": hash, "values": map[string]any{"max_concurrent_turns": 60},
	}); code != http.StatusConflict {
		t.Fatalf("stale hash: %d %v", code, body)
	}
	// So is a value the next start would reject; the file stays as it was.
	before, _ := os.ReadFile(path)
	if code, body := adminCall(t, srv, cookie, http.MethodPut, "/admin/config", map[string]any{
		"hash": change["hash"], "values": map[string]any{"user_timezone": "Mars/Base"},
	}); code != http.StatusBadRequest {
		t.Fatalf("invalid value: %d %v", code, body)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("a rejected edit was written")
	}
}

func TestConfigEditRefusesEnvironmentLockedKeys(t *testing.T) {
	t.Setenv("QUICK2API_DEBUG", "1")
	srv, _ := newConfigServer(t)
	cookie := adminCookie(t, srv)
	_, view := adminCall(t, srv, cookie, http.MethodGet, "/admin/config", nil)
	if field := configField(view, "debug"); field["locked_by"] != "QUICK2API_DEBUG" {
		t.Fatalf("debug view = %v", field)
	}
	if code, body := adminCall(t, srv, cookie, http.MethodPut, "/admin/config", map[string]any{
		"hash": view["hash"], "values": map[string]any{"debug": false},
	}); code != http.StatusBadRequest {
		t.Fatalf("locked key: %d %v", code, body)
	}
}

// A created key works at once and is shown only in the creating response; a
// revoked key stops working at once; the last inference key stays.
func TestConfigKeysCreateAndRevoke(t *testing.T) {
	srv, _ := newConfigServer(t)
	cookie := adminCookie(t, srv)
	models := func(key string) int {
		return serveWith(srv, http.MethodGet, "/v1/models", bearer(key)).Code
	}

	code, created := adminCall(t, srv, cookie, http.MethodPost, "/admin/config/keys", map[string]any{
		"hash": configHash(t, srv, cookie), "kind": "api_keys", "action": "create",
	})
	if code != http.StatusOK || created["key"] == nil {
		t.Fatalf("create: %d %v", code, created)
	}
	newKey := created["key"].(string)
	if models(newKey) != http.StatusOK || models("sk-test-secret-0001") != http.StatusOK {
		t.Fatal("both keys should work after a create")
	}

	if code, body := adminCall(t, srv, cookie, http.MethodPost, "/admin/config/keys", map[string]any{
		"hash": created["hash"], "kind": "api_keys", "action": "revoke", "id": keyID("sk-test-secret-0001"),
	}); code != http.StatusOK {
		t.Fatalf("revoke: %d %v", code, body)
	}
	if models("sk-test-secret-0001") != http.StatusUnauthorized || models(newKey) != http.StatusOK {
		t.Fatal("the revoked key must stop working, the new one keep working")
	}
	if code, body := adminCall(t, srv, cookie, http.MethodPost, "/admin/config/keys", map[string]any{
		"hash": configHash(t, srv, cookie), "kind": "api_keys", "action": "revoke", "id": keyID(newKey),
	}); code != http.StatusBadRequest {
		t.Fatalf("revoking the last key: %d %v", code, body)
	}

	// Minting keys needs the console session; an admin API key cannot.
	req := httptest.NewRequest(http.MethodPost, "/admin/config/keys", strings.NewReader(`{"kind":"api_keys","action":"create"}`))
	req.Header.Set("Authorization", "Bearer sk-test-admin-0001")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("admin API key on /admin/config/keys: %d", w.Code)
	}
}

func TestConfigPasswordChangeSignsOutOtherSessions(t *testing.T) {
	srv, path := newConfigServer(t)
	cookie := adminCookie(t, srv)
	other := login(t, srv, testAdminPassword)
	const next = "a-much-longer-password-42"

	if code, _ := adminCall(t, srv, cookie, http.MethodPost, "/admin/config/password", map[string]any{
		"hash": configHash(t, srv, cookie), "current": "wrong", "new": next,
	}); code != http.StatusForbidden {
		t.Fatalf("wrong current password: %d", code)
	}
	if code, body := adminCall(t, srv, cookie, http.MethodPost, "/admin/config/password", map[string]any{
		"hash": configHash(t, srv, cookie), "current": testAdminPassword, "new": next,
	}); code != http.StatusOK {
		t.Fatalf("change: %d %v", code, body)
	}
	if code, _ := adminCall(t, srv, other, http.MethodGet, "/admin/config", nil); code != http.StatusUnauthorized {
		t.Fatalf("another session survived the change: %d", code)
	}
	if code, _ := adminCall(t, srv, cookie, http.MethodGet, "/admin/config", nil); code != http.StatusOK {
		t.Fatalf("the changing session was signed out: %d", code)
	}
	if loginCode(srv, testAdminPassword) != http.StatusUnauthorized || loginCode(srv, next) != http.StatusOK {
		t.Fatal("only the new password should sign in")
	}
	if cfg, err := config.Load(path); err != nil || cfg.AdminPassword != next {
		t.Fatalf("the next start would not use the new password: %v", err)
	}
}

// A file written for an older version keeps working in the console: its
// retired keys are listed with what the gateway does instead, never shown or
// accepted as settings, and a save leaves their lines alone. A key the file
// lacks shows its default and description.
func TestConfigPageListsRetiredKeys(t *testing.T) {
	srv, path := newConfigServer(t)
	if err := os.WriteFile(path, []byte(testConfigYAML+"warm_spare_sec: 60\nreply_cache_sec: 3600\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cookie := adminCookie(t, srv)
	code, view := adminCall(t, srv, cookie, http.MethodGet, "/admin/config", nil)
	if code != http.StatusOK || view["error"] != nil {
		t.Fatalf("GET: %d %v", code, view)
	}
	retired, _ := view["retired"].([]any)
	if len(retired) != 2 {
		t.Fatalf("retired = %v, want the two old keys", view["retired"])
	}
	for i, key := range []string{"warm_spare_sec", "reply_cache_sec"} {
		entry, _ := retired[i].(map[string]any)
		if entry["key"] != key || entry["note"] == "" {
			t.Fatalf("retired[%d] = %v, want %s with a note", i, entry, key)
		}
		if configField(view, key) != nil {
			t.Fatalf("%s is shown as a setting", key)
		}
	}
	if field := configField(view, "trusted_proxies"); field == nil || field["in_file"] != false || field["comment"] == "" {
		t.Fatalf("trusted_proxies view = %v, want its default with a description", field)
	}
	// Every row carries this version's description, never the file's own
	// comment, which an older file may have written about retired keys.
	fields, _ := view["fields"].([]any)
	for _, raw := range fields {
		field, _ := raw.(map[string]any)
		key, _ := field["key"].(string)
		if want := config.DefaultComment(key); want == "" || field["comment"] != want {
			t.Errorf("%s comment = %q, want the built-in description", key, field["comment"])
		}
	}

	if code, body := adminCall(t, srv, cookie, http.MethodPut, "/admin/config", map[string]any{
		"hash": configHash(t, srv, cookie), "values": map[string]any{"warm_spare_sec": 300},
	}); code != http.StatusBadRequest {
		t.Fatalf("a retired key was accepted: %d %v", code, body)
	}
	code, change := adminCall(t, srv, cookie, http.MethodPut, "/admin/config", map[string]any{
		"hash": configHash(t, srv, cookie), "values": map[string]any{"debug": true},
	})
	if code != http.StatusOK {
		t.Fatalf("PUT beside retired keys: %d %v", code, change)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "warm_spare_sec: 60\n") || !strings.Contains(string(data), "debug: true\n") {
		t.Fatalf("the save rewrote the retired lines or lost the new one:\n%s", data)
	}

	// The console takes the retired keys out of the file and nothing else.
	if code, body := adminCall(t, srv, cookie, http.MethodPost, "/admin/config/retired", map[string]any{"hash": "stale"}); code != http.StatusConflict {
		t.Fatalf("a stale hash was accepted: %d %v", code, body)
	}
	if code, body := adminCall(t, srv, cookie, http.MethodPost, "/admin/config/retired", map[string]any{"hash": configHash(t, srv, cookie)}); code != http.StatusOK {
		t.Fatalf("remove retired: %d %v", code, body)
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), "warm_spare_sec") || strings.Contains(string(data), "reply_cache_sec") ||
		!strings.Contains(string(data), "debug: true\n") || !strings.Contains(string(data), "# turns at once\nmax_concurrent_turns: 300\n") {
		t.Fatalf("the cleanup left a retired key or touched another line:\n%s", data)
	}
	if code, view := adminCall(t, srv, cookie, http.MethodGet, "/admin/config", nil); code != http.StatusOK || view["retired"] != nil {
		t.Fatalf("after the cleanup: %d retired=%v", code, view["retired"])
	}
}

func loginCode(srv *Server, password string) int {
	req := httptest.NewRequest(http.MethodPost, "/admin/auth/login", strings.NewReader(`{"username":"root","password":"`+password+`"}`))
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w.Code
}

func login(t *testing.T, srv *Server, password string) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/admin/auth/login", strings.NewReader(`{"username":"root","password":"`+password+`"}`))
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("login: %d", w.Code)
	}
	return w.Result().Cookies()[0]
}

// Conversation recording is switched on in the file only: a console save or an
// admin key cannot turn it on, while an edit of config.yaml reloads as usual.
func TestConfigEditCannotChangeContentLogging(t *testing.T) {
	srv, path := newConfigServer(t)
	cookie := adminCookie(t, srv)
	hash := configHash(t, srv, cookie)
	before, _ := os.ReadFile(path)

	code, body := adminCall(t, srv, cookie, http.MethodPut, "/admin/config", map[string]any{
		"hash": hash, "values": map[string]any{"request_log_content": "all"},
	})
	if code != http.StatusForbidden || !strings.Contains(string(mustJSON(body)), "config_file_only") {
		t.Fatalf("PUT request_log_content: %d %v", code, body)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("a refused edit was written")
	}
	if srv.conf().ContentLogMode() != config.ContentOff {
		t.Fatalf("running mode = %q", srv.conf().ContentLogMode())
	}

	// Saving something else still works, and the mode stays as it is.
	if code, body := adminCall(t, srv, cookie, http.MethodPut, "/admin/config", map[string]any{
		"hash": hash, "values": map[string]any{"orphan_grace_sec": 33},
	}); code != http.StatusOK {
		t.Fatalf("unrelated save: %d %v", code, body)
	}

	// The operator edits the file and reloads it.
	data, _ := os.ReadFile(path)
	if err := os.WriteFile(path, append(data, []byte("\nrequest_log_content: errors\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, body := adminCall(t, srv, cookie, http.MethodPost, "/admin/config/reload", nil); code != http.StatusOK {
		t.Fatalf("reload: %d %v", code, body)
	}
	if srv.conf().ContentLogMode() != config.ContentErrors {
		t.Fatalf("running mode after the reload = %q, want errors", srv.conf().ContentLogMode())
	}
	// A later console save keeps the file's value instead of tripping the guard.
	hash = configHash(t, srv, cookie)
	if code, body := adminCall(t, srv, cookie, http.MethodPut, "/admin/config", map[string]any{
		"hash": hash, "values": map[string]any{"orphan_grace_sec": 34},
	}); code != http.StatusOK {
		t.Fatalf("save after the reload: %d %v", code, body)
	}
}

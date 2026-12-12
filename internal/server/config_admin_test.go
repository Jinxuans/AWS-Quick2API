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

# idle socket time
session_ttl_sec: 300

listen_addrs:
  - 127.0.0.1:18082
`

// newConfigServer runs a Server from a real config.yaml, as main does.
func newConfigServer(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	accounts := newAccountsDir(t, `{"accounts":[{"id":"t1","tenant_url":"https://example.invalid","access_token":"at","access_token_expiry":2000000000}]}`)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(testConfigYAML+"accounts_dir: "+filepath.ToSlash(accounts)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewStore(cfg.AccountsDir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := quick.NewManager(store, "", true, "", false)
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

// A saved setting runs at once when it can; one only a restart applies is
// written and reported, while the process keeps the value it runs with.
func TestConfigEditAppliesAtOnceOrWaitsForRestart(t *testing.T) {
	srv, path := newConfigServer(t)
	cookie := adminCookie(t, srv)
	hash := configHash(t, srv, cookie)

	code, change := adminCall(t, srv, cookie, http.MethodPut, "/admin/config", map[string]any{
		"hash":   hash,
		"values": map[string]any{"session_ttl_sec": 900, "listen_addrs": []string{"127.0.0.1:19999"}},
	})
	if code != http.StatusOK {
		t.Fatalf("PUT: %d %v", code, change)
	}
	if got := change["applied"].([]any); len(got) != 1 || got[0] != "session_ttl_sec" {
		t.Fatalf("applied = %v", got)
	}
	if got := change["restart"].([]any); len(got) != 1 || got[0] != "listen_addrs" {
		t.Fatalf("restart = %v", got)
	}
	if srv.conf().SessionTTLSec != 900 || srv.conf().ListenAddrs[0] != "127.0.0.1:18082" {
		t.Fatalf("running config: ttl %d, listen %v", srv.conf().SessionTTLSec, srv.conf().ListenAddrs)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "# idle socket time\nsession_ttl_sec: 900\n") || !strings.Contains(string(data), "# test config\n\napi_keys:") {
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
		"hash": hash, "values": map[string]any{"session_ttl_sec": 60},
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

// The warm spare and reply cache keys show up on the settings page with a
// description although config.yaml does not mention them; saving one writes
// it into the file and applies it at once, and a bad value is refused.
func TestConfigPageListsAndAppliesTheCacheAndSpareKeys(t *testing.T) {
	srv, path := newConfigServer(t)
	cookie := adminCookie(t, srv)
	code, view := adminCall(t, srv, cookie, http.MethodGet, "/admin/config", nil)
	if code != http.StatusOK {
		t.Fatalf("GET: %d %v", code, view)
	}
	for _, key := range []string{"warm_spare_sec", "warm_spare_max", "reply_cache_sec", "reply_cache_probe_sec", "reply_cache_variants", "reply_cache_max_chars", "reply_cache_entries"} {
		field := configField(view, key)
		if field == nil {
			t.Fatalf("%s is missing from the settings page", key)
		}
		if field["type"] != "int" || field["apply"] != "hot" || field["in_file"] != false {
			t.Fatalf("%s view = %v, want a hot int shown with its default", key, field)
		}
		if comment, _ := field["comment"].(string); comment == "" {
			t.Fatalf("%s has no description on the settings page", key)
		}
	}

	hash := configHash(t, srv, cookie)
	code, change := adminCall(t, srv, cookie, http.MethodPut, "/admin/config", map[string]any{
		"hash": hash, "values": map[string]any{"reply_cache_sec": 3600, "warm_spare_max": 2},
	})
	if code != http.StatusOK {
		t.Fatalf("PUT: %d %v", code, change)
	}
	if !srv.replies.Enabled() || srv.conf().WarmSpareMax != 2 {
		t.Fatalf("not applied: cache on=%v, warm_spare_max=%d", srv.replies.Enabled(), srv.conf().WarmSpareMax)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "reply_cache_sec: 3600") || !strings.Contains(string(data), "warm_spare_max: 2") {
		t.Fatalf("the file does not carry the new values:\n%s", data)
	}

	if code, body := adminCall(t, srv, cookie, http.MethodPut, "/admin/config", map[string]any{
		"hash": configHash(t, srv, cookie), "values": map[string]any{"warm_spare_max": -1},
	}); code != http.StatusBadRequest {
		t.Fatalf("a negative warm_spare_max: %d %v", code, body)
	}
	if srv.conf().WarmSpareMax != 2 {
		t.Fatal("a refused edit must leave the running value alone")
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

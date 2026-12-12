package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

type configChangeResp struct {
	Applied []string `json:"applied"`
	Restart []string `json:"restart"`
}

func applyConfigHash(t *testing.T, srv *Server) string {
	t.Helper()
	w := serve(t, srv, http.MethodGet, "/admin/config", "sk-test-admin", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET config = %d %s", w.Code, w.Body.String())
	}
	var resp struct {
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp.Hash
}

func putConfigValues(t *testing.T, srv *Server, values map[string]any) configChangeResp {
	t.Helper()
	body, err := json.Marshal(map[string]any{"hash": applyConfigHash(t, srv), "values": values})
	if err != nil {
		t.Fatal(err)
	}
	w := serve(t, srv, http.MethodPut, "/admin/config", "sk-test-admin", string(body), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT %v = %d %s", values, w.Code, w.Body.String())
	}
	var resp configChangeResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

func putConfigField(t *testing.T, srv *Server, key string, value any) configChangeResp {
	t.Helper()
	return putConfigValues(t, srv, map[string]any{key: value})
}

func hasKey(list []string, key string) bool {
	for _, item := range list {
		if item == key {
			return true
		}
	}
	return false
}

// Every key the console edits is either live (and the running component sees
// it) or flagged for restart; the label comes from applyClass and must match
// what the code actually does.
func TestConfigApplyLabelsMatchBehavior(t *testing.T) {
	srv := newTestServer(t)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	// The file must name the running keys: a save applies the whole parsed
	// file, and keys are not restart-only.
	if err := os.WriteFile(cfgPath, []byte("api_keys:\n  - sk-test-secret\nadmin_api_keys:\n  - sk-test-admin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.SetConfigFile(cfgPath)

	for _, tc := range []struct {
		key   string
		value any
	}{
		// Read from s.conf() at use time or pushed to a component here.
		{"quota_weighting", "stagger"},
		{"trusted_proxies", []string{"10.9.8.0/24"}},
		{"alert_runway_hours", 6},
		{"alert_pool_min", 9},
		{"metrics_token", "metrics-from-config"},
		{"public_base_url", "https://quick.example.com/"},
	} {
		resp := putConfigField(t, srv, tc.key, tc.value)
		if !hasKey(resp.Applied, tc.key) || hasKey(resp.Restart, tc.key) {
			t.Fatalf("%s: applied=%v restart=%v; want a live key", tc.key, resp.Applied, resp.Restart)
		}
	}
	if got := srv.store.QuotaWeighting(); got != "stagger" {
		t.Fatalf("quota_weighting not applied to the store: %q", got)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.RemoteAddr = "10.9.8.5:1234"
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	if got := srv.clientIP(req); got != "203.0.113.9" {
		t.Fatalf("trusted_proxies not applied: client ip %q", got)
	}
	if got := srv.conf().AlertRunwayHours; got != 6 {
		t.Fatalf("alert_runway_hours = %d", got)
	}
	if got := srv.conf().PublicBaseURL; got != "https://quick.example.com" {
		t.Fatalf("public_base_url = %q", got)
	}
	if w := serve(t, srv, http.MethodGet, "/metrics", "metrics-from-config", "", nil); w.Code != http.StatusOK {
		t.Fatalf("metrics_token not applied: %d %s", w.Code, w.Body.String())
	}

	for _, tc := range []struct {
		key   string
		value any
		old   any
	}{
		{"alert_webhook_url", "https://hooks.example/x", ""},
		{"alert_webhook_format", "slack", "generic"},
		{"alert_min_interval_sec", 60, 900},
		{"shutdown_grace_sec", 120, 60},
	} {
		before := srv.conf().Get(tc.key)
		resp := putConfigField(t, srv, tc.key, tc.value)
		if !hasKey(resp.Restart, tc.key) || hasKey(resp.Applied, tc.key) {
			t.Fatalf("%s: applied=%v restart=%v; want a restart key", tc.key, resp.Applied, resp.Restart)
		}
		if got := srv.conf().Get(tc.key); !reflect.DeepEqual(got, before) || !reflect.DeepEqual(got, tc.old) {
			t.Fatalf("%s: running value = %v, want %v", tc.key, got, tc.old)
		}
	}

	resp := putConfigValues(t, srv, map[string]any{
		"tls_cert_file": "/tmp/quick2api.crt",
		"tls_key_file":  "/tmp/quick2api.key",
	})
	for _, key := range []string{"tls_cert_file", "tls_key_file"} {
		if !hasKey(resp.Restart, key) || hasKey(resp.Applied, key) {
			t.Fatalf("%s: applied=%v restart=%v; want a restart key", key, resp.Applied, resp.Restart)
		}
	}
	if srv.conf().TLSCertFile != "" || srv.conf().TLSKeyFile != "" {
		t.Fatal("TLS files changed in the running config")
	}
}

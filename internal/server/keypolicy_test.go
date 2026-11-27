package server

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"quick2api/internal/apikeys"
	"quick2api/internal/models"
)

func serve(t *testing.T, srv *Server, method, path, key, body string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

// A key's model allowlist hides other models from its listing and refuses
// turns on them in every protocol. A pattern may name the catalog tier, so a
// model alias resolving to it (quick-sonnet-5.5 -> quick-balanced) is allowed.
func TestKeyPolicyModelAllowlist(t *testing.T) {
	srv := newTestServer(t)
	if err := srv.keys.SetPolicy("sk-test-secret", &apikeys.Policy{Models: []string{"quick-balanced"}}); err != nil {
		t.Fatal(err)
	}
	w := serve(t, srv, http.MethodGet, "/v1/models", "sk-test-secret", "", nil)
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Data) != 1 || list.Data[0].ID != "quick-balanced" {
		t.Fatalf("listing = %d %s, want only quick-balanced", w.Code, w.Body.String())
	}
	chat := serve(t, srv, http.MethodPost, "/v1/chat/completions", "sk-test-secret",
		`{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`, nil)
	msgs := serve(t, srv, http.MethodPost, "/v1/messages", "sk-test-secret",
		`{"model":"quick-opus-5.5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if chat.Code != http.StatusForbidden || !strings.Contains(chat.Body.String(), "model_not_allowed") ||
		msgs.Code != http.StatusForbidden || !strings.Contains(msgs.Body.String(), "permission_error") {
		t.Fatalf("disallowed model: chat %d %s; messages %d %s", chat.Code, chat.Body.String(), msgs.Code, msgs.Body.String())
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req = req.WithContext(context.WithValue(req.Context(), apiKeyCtx{}, "sk-test-secret"))
	if target, ok := models.Resolve("quick-sonnet-5.5", ""); !ok || !srv.keyAllowsTarget(req, "quick-sonnet-5.5", target) {
		t.Fatal("an alias of an allowed tier must be allowed")
	}
}

// Only turns count toward a key's daily requests: listings and requests
// refused before a turn starts (invalid, disallowed model) do not. Over the
// limit a key gets 429 with a retry hint; an expired key gets 401.
func TestKeyPolicyDailyLimitAndExpiry(t *testing.T) {
	srv := newTestServer(t)
	if err := srv.keys.SetPolicy("sk-test-secret", &apikeys.Policy{DailyRequests: 1, Models: []string{"quick-balanced"}}); err != nil {
		t.Fatal(err)
	}
	_ = serve(t, srv, http.MethodGet, "/v1/models", "sk-test-secret", "", nil)
	_ = serve(t, srv, http.MethodPost, "/v1/chat/completions", "sk-test-secret", `{`, nil)
	_ = serve(t, srv, http.MethodPost, "/v1/chat/completions", "sk-test-secret",
		`{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`, nil)
	if _, usage := srv.keys.Lookup("sk-test-secret"); usage.DayRequests != 0 {
		t.Fatalf("requests refused before a turn counted: %+v", usage)
	}
	// The one turn allowed today (counted here; a test server cannot reach Quick).
	if err := srv.keys.Admit("sk-test-secret", true); err != nil {
		t.Fatal(err)
	}
	w := serve(t, srv, http.MethodPost, "/v1/chat/completions", "sk-test-secret", `{`, nil)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "rate_limit_exceeded") {
		t.Fatalf("over the daily limit: %d %s retry=%q", w.Code, w.Body.String(), w.Header().Get("Retry-After"))
	}
	if err := srv.keys.SetPolicy("sk-test-secret", &apikeys.Policy{ExpiresAt: time.Now().Add(-time.Minute).Unix()}); err != nil {
		t.Fatal(err)
	}
	if w := serve(t, srv, http.MethodGet, "/v1/models", "sk-test-secret", "", nil); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "api_key_expired") {
		t.Fatalf("expired key: %d %s", w.Code, w.Body.String())
	}
}

// The console sets a key's limits by its id and gets the key's limits back.
func TestAdminKeyPolicyEndpoint(t *testing.T) {
	srv := newTestServer(t)
	post := func(body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		srv.handleAdminKeyPolicy(w, httptest.NewRequest(http.MethodPost, "/admin/config/key-policy", strings.NewReader(body)))
		return w
	}
	id := keyID("sk-test-secret")
	w := post(`{"id":"` + id + `","action":"set","policy":{"name":"ci","daily_requests":3}}`)
	var view keyLimitView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil || w.Code != http.StatusOK || view.Policy == nil || view.Policy.DailyRequests != 3 {
		t.Fatalf("set: %d %s", w.Code, w.Body.String())
	}
	if w := post(`{"id":"` + id + `","action":"set","policy":{"daily_requests":-1}}`); w.Code != http.StatusBadRequest {
		t.Fatalf("a negative limit must be refused: %d", w.Code)
	}
	if w := post(`{"id":"deadbeef","action":"clear"}`); w.Code != http.StatusNotFound {
		t.Fatalf("unknown id: %d", w.Code)
	}
	if w := post(`{"id":"` + id + `","action":"clear"}`); w.Code != http.StatusOK || strings.Contains(w.Body.String(), `"policy"`) {
		t.Fatalf("clear: %d %s", w.Code, w.Body.String())
	}
}

// cors_allowed_origins answers only listed origins; empty answers all.
func TestCORSAllowlist(t *testing.T) {
	srv := newTestServer(t)
	preflight := func(origin string) http.Header {
		return serve(t, srv, http.MethodOptions, "/v1/chat/completions", "", "", map[string]string{"Origin": origin}).Header()
	}
	if got := preflight("https://any.example").Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("default origin = %q, want *", got)
	}
	srv.conf().CORSAllowedOrigins = []string{"https://ok.example"}
	if h := preflight("https://ok.example"); h.Get("Access-Control-Allow-Origin") != "https://ok.example" || h.Get("Vary") != "Origin" {
		t.Fatalf("listed origin: %v", h)
	}
	if got := preflight("https://evil.example").Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("unlisted origin got %q", got)
	}
}

// The export is a ZIP with the runtime log; /healthz reports the upstream.
func TestLogExportAndHealth(t *testing.T) {
	srv := newTestServer(t)
	_, _ = srv.logs.Write([]byte("[chat] exported line\n"))
	w := serve(t, srv, http.MethodGet, "/admin/logs/export", "sk-test-admin", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("export: %d %s", w.Code, w.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil || len(zr.File) == 0 || zr.File[0].Name != "runtime.log" {
		t.Fatalf("export is not the expected ZIP: %v", err)
	}
	f, _ := zr.File[0].Open()
	var runtime bytes.Buffer
	_, _ = runtime.ReadFrom(f)
	if !strings.Contains(runtime.String(), "exported line") {
		t.Fatalf("runtime.log = %q", runtime.String())
	}
	if w := serve(t, srv, http.MethodGet, "/admin/logs/export?days=99", "sk-test-admin", "", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("days out of range: %d", w.Code)
	}
	var health struct {
		Upstream struct {
			Status string `json:"status"`
		} `json:"upstream"`
	}
	h := serve(t, srv, http.MethodGet, "/healthz", "", "", nil)
	if err := json.Unmarshal(h.Body.Bytes(), &health); err != nil || health.Upstream.Status != "idle" {
		t.Fatalf("healthz: %s", h.Body.String())
	}
}

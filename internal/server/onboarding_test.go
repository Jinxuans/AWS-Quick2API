package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"quick2api/internal/apikeys"
	"quick2api/internal/config"
)

type onboardingView struct {
	BaseURL string `json:"base_url"`
	Key     struct {
		ID     string `json:"id"`
		Masked string `json:"masked"`
	} `json:"key"`
	Models   []string `json:"models"`
	Snippets struct {
		ClaudeCode struct {
			Env          map[string]string `json:"env"`
			SettingsJSON string            `json:"settings_json"`
		} `json:"claude_code"`
		Codex struct {
			ConfigTOML string `json:"config_toml"`
		} `json:"codex"`
		OpenAI struct {
			BaseURL string `json:"base_url"`
			Model   string `json:"model"`
			APIKey  string `json:"api_key"`
		} `json:"openai"`
		CCSwitch struct {
			ImportURL string `json:"import_url"`
		} `json:"ccswitch"`
	} `json:"snippets"`
}

// onboardingSession signs an administrator in: resolving a key for a copy is
// deliberately out of reach for an admin API key.
func onboardingSession(t *testing.T, srv *Server) *http.Cookie {
	t.Helper()
	const password = "OnboardingPass!42"
	srv.adminAuth = newAdminAuthManager(config.AdminUsername, password)
	req := httptest.NewRequest(http.MethodPost, "/admin/auth/login", strings.NewReader(`{"username":"root","password":"`+password+`"}`))
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("admin login = %d %s", recorder.Code, recorder.Body.String())
	}
	cookies := recorder.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("session cookies = %v", cookies)
	}
	return cookies[0]
}

// postOnboardingCopy asks the server to resolve one key, the way the console's
// copy button does.
func postOnboardingCopy(t *testing.T, srv *Server, cookie *http.Cookie, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/admin/onboarding", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(adminCSRFHeader, adminCSRFValue)
	req.Header.Set("Origin", "http://example.com")
	req.AddCookie(cookie)
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, req)
	return recorder
}

func decodeOnboarding(t *testing.T, body string) onboardingView {
	t.Helper()
	var view onboardingView
	if err := json.Unmarshal([]byte(body), &view); err != nil {
		t.Fatalf("onboarding payload = %s: %v", body, err)
	}
	return view
}

// The read-only view names the key only in masked form and leaves a
// placeholder where the snippets want it, so a page never holds the secret.
func TestOnboardingMaskedView(t *testing.T) {
	srv := newTestServer(t)
	id := keyID("sk-test-secret")
	w := serve(t, srv, http.MethodGet, "/admin/onboarding?key="+id, "sk-test-admin", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("onboarding = %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "sk-test-secret") {
		t.Fatalf("the masked view carries the key: %s", w.Body.String())
	}
	view := decodeOnboarding(t, w.Body.String())
	if view.Key.ID != id || view.Key.Masked != maskKey("sk-test-secret") {
		t.Fatalf("key = %+v", view.Key)
	}
	if view.BaseURL != "http://example.com" {
		t.Fatalf("base_url = %q, want the request host", view.BaseURL)
	}
	if len(view.Models) != 3 {
		t.Fatalf("models = %v", view.Models)
	}
	if view.Snippets.ClaudeCode.Env["ANTHROPIC_AUTH_TOKEN"] != onboardingKeyPlaceholder {
		t.Fatalf("claude env = %v", view.Snippets.ClaudeCode.Env)
	}
	if !strings.Contains(view.Snippets.ClaudeCode.SettingsJSON, onboardingKeyPlaceholder) {
		t.Fatalf("settings_json = %s", view.Snippets.ClaudeCode.SettingsJSON)
	}
	if view.Snippets.CCSwitch.ImportURL != "" {
		t.Fatalf("a read-only view built a link with the key: %s", view.Snippets.CCSwitch.ImportURL)
	}
	if view.Snippets.Codex.ConfigTOML == "" || !strings.Contains(view.Snippets.Codex.ConfigTOML, `wire_api = "responses"`) {
		t.Fatalf("codex toml = %q", view.Snippets.Codex.ConfigTOML)
	}
	if view.Snippets.OpenAI.BaseURL != "http://example.com/v1" {
		t.Fatalf("openai base = %q", view.Snippets.OpenAI.BaseURL)
	}
}

// A copy resolves the key, and only then does the CC Switch link carry it.
func TestOnboardingCopyRevealsKey(t *testing.T) {
	srv := newTestServer(t)
	id := keyID("sk-test-secret")
	w := postOnboardingCopy(t, srv, onboardingSession(t, srv), `{"id":"`+id+`"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("copy = %d %s", w.Code, w.Body.String())
	}
	view := decodeOnboarding(t, w.Body.String())
	if view.Snippets.ClaudeCode.Env["ANTHROPIC_AUTH_TOKEN"] != "sk-test-secret" {
		t.Fatalf("claude env = %v", view.Snippets.ClaudeCode.Env)
	}
	if view.Snippets.OpenAI.APIKey != "sk-test-secret" {
		t.Fatalf("openai key = %q", view.Snippets.OpenAI.APIKey)
	}
	if !strings.HasPrefix(view.Snippets.CCSwitch.ImportURL, "ccswitch://v1/import?") {
		t.Fatalf("ccswitch link = %q", view.Snippets.CCSwitch.ImportURL)
	}
	if !strings.Contains(view.Snippets.CCSwitch.ImportURL, "apiKey=sk-test-secret") ||
		!strings.Contains(view.Snippets.CCSwitch.ImportURL, "app=claude") {
		t.Fatalf("ccswitch link = %q", view.Snippets.CCSwitch.ImportURL)
	}
}

// The key's model allowlist filters the snippets the same way /v1/models
// filters its listing, and a restricted key still gets a working default.
func TestOnboardingModelFiltering(t *testing.T) {
	srv := newTestServer(t)
	if err := srv.keys.SetPolicy("sk-test-secret", &apikeys.Policy{Models: []string{"quick-balanced"}}); err != nil {
		t.Fatal(err)
	}
	id := keyID("sk-test-secret")
	view := decodeOnboarding(t, serve(t, srv, http.MethodGet, "/admin/onboarding?key="+id, "sk-test-admin", "", nil).Body.String())
	if len(view.Models) != 1 || view.Models[0] != "quick-balanced" {
		t.Fatalf("models = %v", view.Models)
	}
	if view.Snippets.ClaudeCode.Env["ANTHROPIC_DEFAULT_SONNET_MODEL"] != "quick-balanced" {
		t.Fatalf("claude env = %v", view.Snippets.ClaudeCode.Env)
	}
	// Claude Code asks for a haiku, sonnet and opus model by name, so a key
	// with one allowed model gets that model in every slot rather than a name
	// the gateway would refuse.
	for _, slot := range []string{"ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL"} {
		if got := view.Snippets.ClaudeCode.Env[slot]; got != "quick-balanced" {
			t.Fatalf("%s = %q, want quick-balanced", slot, got)
		}
	}
	if view.Snippets.OpenAI.Model != "quick-balanced" {
		t.Fatalf("openai model = %q", view.Snippets.OpenAI.Model)
	}
	if !strings.Contains(view.Snippets.Codex.ConfigTOML, `model = "quick-balanced"`) {
		t.Fatalf("codex toml = %q", view.Snippets.Codex.ConfigTOML)
	}
}

// public_base_url wins over the request address, and its trailing slash is
// dropped so the /v1 suffixes stay clean.
func TestOnboardingPublicBaseURL(t *testing.T) {
	srv := newTestServer(t)
	cfg := *srv.conf()
	cfg.PublicBaseURL = "https://quick.example.com/"
	srv.cfg.Store(&cfg)

	id := keyID("sk-test-secret")
	view := decodeOnboarding(t, serve(t, srv, http.MethodGet, "/admin/onboarding?key="+id, "sk-test-admin", "", nil).Body.String())
	if view.BaseURL != "https://quick.example.com" {
		t.Fatalf("base_url = %q", view.BaseURL)
	}
	if view.Snippets.ClaudeCode.Env["ANTHROPIC_BASE_URL"] != "https://quick.example.com" ||
		view.Snippets.OpenAI.BaseURL != "https://quick.example.com/v1" {
		t.Fatalf("snippets = %+v", view.Snippets)
	}
}

// Only an administrator reaches the endpoint, and only for a key that exists.
func TestOnboardingErrors(t *testing.T) {
	srv := newTestServer(t)
	id := keyID("sk-test-secret")
	if w := serve(t, srv, http.MethodGet, "/admin/onboarding?key="+id, "", "", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated = %d %s", w.Code, w.Body.String())
	}
	if w := serve(t, srv, http.MethodGet, "/admin/onboarding", "sk-test-admin", "", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("missing key = %d %s", w.Code, w.Body.String())
	}
	if w := serve(t, srv, http.MethodGet, "/admin/onboarding?key=deadbeef", "sk-test-admin", "", nil); w.Code != http.StatusNotFound {
		t.Fatalf("unknown key = %d %s", w.Code, w.Body.String())
	}
	// A copy resolves the secret, so an admin API key is refused even though
	// the same key may read the masked view above.
	if w := serve(t, srv, http.MethodPost, "/admin/onboarding", "sk-test-admin", `{"id":"`+id+`"}`, nil); w.Code != http.StatusForbidden ||
		!strings.Contains(w.Body.String(), "admin_session_required") {
		t.Fatalf("admin key copy = %d %s", w.Code, w.Body.String())
	}
	cookie := onboardingSession(t, srv)
	if w := postOnboardingCopy(t, srv, cookie, `{"id":"deadbeef"}`); w.Code != http.StatusNotFound {
		t.Fatalf("unknown copy = %d %s", w.Code, w.Body.String())
	}
	if w := postOnboardingCopy(t, srv, cookie, `{"id":"`+id+`"}`); w.Code != http.StatusOK {
		t.Fatalf("session copy = %d %s", w.Code, w.Body.String())
	}
	put := httptest.NewRequest(http.MethodPut, "/admin/onboarding", nil)
	put.Header.Set(adminCSRFHeader, adminCSRFValue)
	put.Header.Set("Origin", "http://example.com")
	put.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, put)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT = %d %s", rec.Code, rec.Body.String())
	}
}

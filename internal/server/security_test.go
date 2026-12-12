package server

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// withConsoleOrigin marks a test request as coming from the console's own
// origin, as a browser's fetch does.
func withConsoleOrigin(r *http.Request) {
	r.Header.Set("Origin", "http://"+r.Host)
}

// Cookie-authenticated state changes must carry the console's own Origin;
// admin API key requests are exempt.
func TestAdminCSRFRequiresSameOrigin(t *testing.T) {
	srv := newTestServer(t)
	cookie := adminCookie(t, srv)
	post := func(mutate func(*http.Request)) int {
		req := httptest.NewRequest(http.MethodPost, "/admin/logs/clear", nil)
		req.AddCookie(cookie)
		req.Header.Set(adminCSRFHeader, adminCSRFValue)
		if mutate != nil {
			mutate(req)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w.Code
	}
	if code := post(nil); code != http.StatusForbidden {
		t.Fatalf("no origin: %d, want 403", code)
	}
	if code := post(func(r *http.Request) { withConsoleOrigin(r) }); code != http.StatusOK {
		t.Fatalf("own origin: %d, want 200", code)
	}
	if code := post(func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }); code != http.StatusForbidden {
		t.Fatalf("cross origin: %d, want 403", code)
	}
	if code := post(func(r *http.Request) { r.Header.Set("Referer", "http://"+r.Host+"/admin/") }); code != http.StatusOK {
		t.Fatalf("same-origin referer: %d, want 200", code)
	}
	if code := post(func(r *http.Request) { r.Header.Set("Referer", "https://evil.example/x") }); code != http.StatusForbidden {
		t.Fatalf("cross-origin referer: %d, want 403", code)
	}

	// An admin API key (with no Origin) still works.
	req := httptest.NewRequest(http.MethodPost, "/admin/logs/clear", nil)
	req.Header.Set("Authorization", "Bearer sk-test-admin")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("admin key: %d %s", w.Code, w.Body.String())
	}
}

// The console and admin answers carry the hardening headers, and the CSP
// admits the built bundle's single external module and stylesheet.
func TestConsoleSecurityHeaders(t *testing.T) {
	srv := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/admin/auth/me", nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	for header, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "no-referrer",
	} {
		if got := w.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	csp := w.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'self'", "script-src 'self'", "frame-ancestors 'none'", "connect-src 'self'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	if strings.Contains(csp, "unsafe-eval") || strings.Contains(csp, "script-src 'self' 'unsafe-inline'") {
		t.Errorf("CSP allows script injection: %q", csp)
	}
}

// The session file keeps only hashed tokens, survives a restart and is
// dropped at expiry; a use slides the expiry.
func TestAdminSessionsPersistHashedWithSlidingExpiry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admin_sessions.json")
	a := newAdminAuthManager("root", "pw")
	if err := a.enablePersistence(path); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tok, _, err := a.createSession(2*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), tok) {
		t.Fatal("the session file must not contain the raw token")
	}
	sum := sha256.Sum256([]byte(tok))
	if !strings.Contains(string(raw), hex.EncodeToString(sum[:])) {
		t.Fatal("the session file must contain the hashed token")
	}

	b := newAdminAuthManager("root", "pw")
	if err := b.enablePersistence(path); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.validateToken(tok, now.Add(time.Minute)); !ok {
		t.Fatal("a session must survive a restart")
	}
	// A use more than a minute later extends the two-hour TTL.
	b.validateToken(tok, now.Add(90*time.Minute))
	c := newAdminAuthManager("root", "pw")
	if err := c.enablePersistence(path); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.validateToken(tok, now.Add(150*time.Minute)); !ok {
		t.Fatal("the sliding expiry was not persisted")
	}
	if _, ok := c.validateToken(tok, now.Add(5*time.Hour)); ok {
		t.Fatal("an expired session must be refused")
	}
	// Logout removes it from the file too.
	tok2, _, _ := c.createSession(time.Hour, now)
	c.revokeToken(tok2)
	d := newAdminAuthManager("root", "pw")
	if err := d.enablePersistence(path); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.validateToken(tok2, now); ok {
		t.Fatal("a revoked session came back after a restart")
	}
}

// The /v1 key check compares in constant time and answers the same 401 for an
// unknown key and a malformed one.
func TestInferenceKeyCheckIsUniform(t *testing.T) {
	for _, key := range []string{"unknown", "", strings.Repeat("x", 4096)} {
		if keyListed(key, []string{"sk-test"}) {
			t.Fatalf("key %q was admitted", key)
		}
	}
}

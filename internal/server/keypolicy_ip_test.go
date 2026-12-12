package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"quick2api/internal/apikeys"
)

// requestFromKey sends one request with the inference key and a chosen peer.
func requestFromKey(srv *Server, method, path, body, remote string, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-test-secret")
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = remote
	for k, v := range header {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

func mustSetIPPolicy(t *testing.T, srv *Server, ips ...string) {
	t.Helper()
	if err := srv.keys.SetPolicy("sk-test-secret", &apikeys.Policy{AllowedIPs: ips}); err != nil {
		t.Fatal(err)
	}
}

// An IPv4 CIDR, an IPv6 prefix and an empty list decide whether the trusted
// peer may use the key.
func TestKeyIPAllowlistRanges(t *testing.T) {
	srv := newTestServer(t)
	mustSetIPPolicy(t, srv, "203.0.113.0/24")
	if w := requestFromKey(srv, http.MethodGet, "/v1/models", "", "203.0.113.9:4000", nil); w.Code == http.StatusForbidden {
		t.Fatalf("a client inside the CIDR was refused: %s", w.Body.String())
	}
	if w := requestFromKey(srv, http.MethodGet, "/v1/models", "", "198.51.100.7:4000", nil); w.Code != http.StatusForbidden {
		t.Fatalf("a client outside the CIDR = %d, want 403", w.Code)
	} else if !strings.Contains(w.Body.String(), "198.51.100.7") || !strings.Contains(w.Body.String(), "ip_not_allowed") {
		t.Fatalf("OpenAI refusal body = %s", w.Body.String())
	}

	mustSetIPPolicy(t, srv, "2001:db8::/32")
	if w := requestFromKey(srv, http.MethodGet, "/v1/models", "", "[2001:db8::1]:4000", nil); w.Code == http.StatusForbidden {
		t.Fatalf("an IPv6 client inside the prefix was refused: %s", w.Body.String())
	}
	if w := requestFromKey(srv, http.MethodGet, "/v1/models", "", "[2001:db9::1]:4000", nil); w.Code != http.StatusForbidden {
		t.Fatalf("an IPv6 client outside the prefix = %d, want 403", w.Code)
	}

	mustSetIPPolicy(t, srv)
	if w := requestFromKey(srv, http.MethodGet, "/v1/models", "", "192.0.2.55:4000", nil); w.Code != http.StatusOK {
		t.Fatalf("an empty allowlist refused the key: %d %s", w.Code, w.Body.String())
	}
}

// The trusted-proxy-aware address decides: a trusted peer's X-Forwarded-For
// is used, an untrusted peer's is ignored, and the refusal names the client.
func TestKeyIPAllowlistBehindProxy(t *testing.T) {
	srv := newTestServer(t) // default trusted proxies: loopback
	mustSetIPPolicy(t, srv, "10.1.2.0/24")

	trusted := map[string]string{"X-Forwarded-For": "198.51.100.4, 10.1.2.9"}
	if w := requestFromKey(srv, http.MethodGet, "/v1/models", "", "127.0.0.1:5555", trusted); w.Code == http.StatusForbidden {
		t.Fatalf("the forwarded client inside the range was refused: %s", w.Body.String())
	}

	denied := map[string]string{"X-Forwarded-For": "203.0.113.5"}
	w := requestFromKey(srv, http.MethodGet, "/v1/models", "", "127.0.0.1:5555", denied)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "203.0.113.5") {
		t.Fatalf("forwarded client outside the range = %d %s", w.Code, w.Body.String())
	}

	// A header from an untrusted peer must not whitelist that peer.
	spoofed := map[string]string{"X-Forwarded-For": "10.1.2.9"}
	w = requestFromKey(srv, http.MethodGet, "/v1/models", "", "198.51.100.9:5555", spoofed)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "198.51.100.9") {
		t.Fatalf("untrusted X-Forwarded-For was believed: %d %s", w.Code, w.Body.String())
	}
}

// Anthropic routes answer the same refusal in their own shape.
func TestKeyIPAllowlistAnthropicShape(t *testing.T) {
	srv := newTestServer(t)
	mustSetIPPolicy(t, srv, "10.0.0.0/8")
	w := requestFromKey(srv, http.MethodPost, "/v1/messages", `{"model":"quick-fast","max_tokens":8,"messages":[]}`, "198.51.100.7:4000", nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403: %s", w.Code, w.Body.String())
	}
	var body struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Type != "error" || body.Error.Type != "permission_error" || !strings.Contains(body.Error.Message, "198.51.100.7") {
		t.Fatalf("Anthropic refusal = %s", w.Body.String())
	}
}

// GET /v1/key reports the allowlist.
func TestKeyInfoReportsAllowedIPs(t *testing.T) {
	srv := newTestServer(t)
	mustSetIPPolicy(t, srv, "203.0.113.0/24", "2001:db8::/32")
	w := requestFromKey(srv, http.MethodGet, "/v1/key", "", "203.0.113.9:4000", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("key info = %d %s", w.Code, w.Body.String())
	}
	var info struct {
		AllowedIPs []string `json:"allowed_ips"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if len(info.AllowedIPs) != 2 || info.AllowedIPs[0] != "203.0.113.0/24" {
		t.Fatalf("allowed_ips = %v", info.AllowedIPs)
	}
}

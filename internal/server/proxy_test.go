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

// A reverse proxy that rewrites Host (the nginx default without
// proxy_set_header Host $host) still lets the console write when the proxy is
// trusted and names the public host in X-Forwarded-Host.
func TestTrustedForwardedHostAdmitsConsoleWrites(t *testing.T) {
	srv := newTestServer(t)
	srv.conf().TrustedProxies = []string{"172.17.0.0/16"}
	cookie := adminCookie(t, srv)

	req := httptest.NewRequest(http.MethodPost, "http://172.17.0.1/admin/logs/clear", nil)
	req.RemoteAddr = "172.17.0.1:54321"
	req.AddCookie(cookie)
	req.Header.Set(adminCSRFHeader, adminCSRFValue)
	req.Header.Set("Origin", "https://quick.example.com")
	req.Header.Set("X-Forwarded-Host", "quick.example.com")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("trusted X-Forwarded-Host: %d %s", w.Code, w.Body.String())
	}

	// The same request from a peer that is not trusted is refused, and the
	// message names both values and the fix.
	req2 := httptest.NewRequest(http.MethodPost, "http://172.17.0.1/admin/logs/clear", nil)
	req2.RemoteAddr = "203.0.113.9:54321"
	req2.AddCookie(cookie)
	req2.Header.Set(adminCSRFHeader, adminCSRFValue)
	req2.Header.Set("Origin", "https://quick.example.com")
	req2.Header.Set("X-Forwarded-Host", "quick.example.com")
	w2 := httptest.NewRecorder()
	srv.ServeHTTP(w2, req2)
	if w2.Code != http.StatusForbidden {
		t.Fatalf("untrusted X-Forwarded-Host: %d %s", w2.Code, w2.Body.String())
	}
	body := w2.Body.String()
	for _, want := range []string{"quick.example.com", "172.17.0.1", "trusted_proxies", "proxy_set_header Host"} {
		if !strings.Contains(body, want) {
			t.Errorf("rejection %q lacks %q", body, want)
		}
	}
}

// A trusted proxy's client_ip_header gives each client its own login-failure
// bucket, so one attacker cannot lock out everybody.
func TestTrustedProxySeparatesLoginBuckets(t *testing.T) {
	srv := newTestServer(t)
	srv.conf().TrustedProxies = []string{"172.17.0.0/16"}
	srv.adminAuth = newAdminAuthManager(config.AdminUsername, testAdminPassword)
	login := func(clientIP, password string) *httptest.ResponseRecorder {
		body := `{"username":"root","password":"` + password + `"}`
		req := httptest.NewRequest(http.MethodPost, "http://172.17.0.1/admin/auth/login", strings.NewReader(body))
		req.RemoteAddr = "172.17.0.1:54321"
		req.Header.Set("X-Forwarded-For", clientIP)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	for i := 0; i < maxLoginFailures; i++ {
		if w := login("198.51.100.7", "wrong"); w.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d: %d %s", i, w.Code, w.Body.String())
		}
	}
	if w := login("198.51.100.7", "wrong"); w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("locked client: %d %s retry=%q", w.Code, w.Body.String(), w.Header().Get("Retry-After"))
	}
	if w := login("198.51.100.8", testAdminPassword); w.Code != http.StatusOK {
		t.Fatalf("another client was locked out: %d %s", w.Code, w.Body.String())
	}
}

// Behind a trusted proxy that terminates TLS, the session cookie is Secure.
func TestTrustedProxySetsSecureCookie(t *testing.T) {
	srv := newTestServer(t)
	srv.conf().TrustedProxies = []string{"172.17.0.0/16"}
	srv.adminAuth = newAdminAuthManager(config.AdminUsername, testAdminPassword)
	body, _ := json.Marshal(map[string]string{"username": "root", "password": testAdminPassword})
	req := httptest.NewRequest(http.MethodPost, "http://172.17.0.1/admin/auth/login", strings.NewReader(string(body)))
	req.RemoteAddr = "172.17.0.1:54321"
	req.Header.Set("X-Forwarded-Proto", "https")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("login: %d %s", w.Code, w.Body.String())
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].Secure {
		t.Fatalf("cookie over a trusted HTTPS proxy = %+v", cookies)
	}
}

// clientIP believes client_ip_header only when the peer is trusted, walks its
// hops from the right, skips the ones in trusted_proxies and stops at the first
// untrusted hop. An empty or unparsable hop stops the walk at the peer, and
// X-Real-IP is just another header the default does not read.
func TestClientIPFromForwardingHeader(t *testing.T) {
	srv := newTestServer(t)
	srv.conf().TrustedProxies = []string{"172.17.0.0/16"}
	cases := []struct {
		name   string
		peer   string
		header map[string][]string
		want   string
	}{
		{"untrusted peer sends headers", "198.51.100.9:1",
			map[string][]string{"X-Forwarded-For": {"203.0.113.5"}, "X-Real-IP": {"198.51.100.7"}}, "198.51.100.9"},
		{"trusted hops are skipped", "172.17.0.2:1",
			map[string][]string{"X-Forwarded-For": {"203.0.113.5, 198.51.100.7, 172.17.0.9"}}, "198.51.100.7"},
		{"several header lines", "172.17.0.2:1",
			map[string][]string{"X-Forwarded-For": {"203.0.113.5", "198.51.100.7, 172.17.0.9"}}, "198.51.100.7"},
		{"ip:port hop", "172.17.0.2:1",
			map[string][]string{"X-Forwarded-For": {"198.51.100.7:5555"}}, "198.51.100.7"},
		{"[v6]:port hop", "172.17.0.2:1",
			map[string][]string{"X-Forwarded-For": {"[2001:db8::7]:443"}}, "2001:db8::7"},
		{"ipv4-mapped hop", "172.17.0.2:1",
			map[string][]string{"X-Forwarded-For": {"::ffff:198.51.100.7"}}, "198.51.100.7"},
		{"unparsable hop fails closed", "172.17.0.2:1",
			map[string][]string{"X-Forwarded-For": {"198.51.100.7, not-an-address"}}, "172.17.0.2"},
		{"empty hop fails closed", "172.17.0.2:1",
			map[string][]string{"X-Forwarded-For": {"198.51.100.7, "}}, "172.17.0.2"},
		{"header absent", "172.17.0.2:1", nil, "172.17.0.2"},
		{"X-Real-IP alone is ignored", "172.17.0.2:1",
			map[string][]string{"X-Real-IP": {"198.51.100.7"}}, "172.17.0.2"},
		{"every hop trusted", "172.17.0.2:1",
			map[string][]string{"X-Forwarded-For": {"172.17.0.9, 172.17.0.8"}}, "172.17.0.9"},
		{"v6 peer", "[2001:db8::1]:1", nil, "2001:db8::1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tc.peer
			for name, values := range tc.header {
				for _, value := range values {
					req.Header.Add(name, value)
				}
			}
			if got := srv.clientIP(req); got != tc.want {
				t.Errorf("peer %q header %v: got %q, want %q", tc.peer, tc.header, got, tc.want)
			}
		})
	}
}

// With client_ip_header naming X-Real-IP, that header decides the address and
// a client-supplied X-Forwarded-For is ignored.
func TestClientIPHeaderNamesTheTrustedHeader(t *testing.T) {
	srv := newTestServer(t)
	srv.conf().TrustedProxies = []string{"172.17.0.0/16"}
	srv.conf().ClientIPHeader = "X-Real-IP"
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "172.17.0.2:1"
	req.Header.Set("X-Real-IP", "198.51.100.7")
	req.Header.Set("X-Forwarded-For", "203.0.113.5")
	if got := srv.clientIP(req); got != "198.51.100.7" {
		t.Fatalf("X-Real-IP configured: client ip %q, want 198.51.100.7", got)
	}
	alone := httptest.NewRequest(http.MethodGet, "/", nil)
	alone.RemoteAddr = "172.17.0.2:1"
	alone.Header.Set("X-Forwarded-For", "203.0.113.5")
	if got := srv.clientIP(alone); got != "172.17.0.2" {
		t.Fatalf("X-Forwarded-For alone: client ip %q, want the peer", got)
	}
}

// configHashAs is the settings page's hash, read with the fixture's admin key.
func configHashAs(t *testing.T, srv *Server, adminKey string) string {
	t.Helper()
	get := serve(t, srv, http.MethodGet, "/admin/config", adminKey, "", nil)
	if get.Code != http.StatusOK {
		t.Fatalf("GET config = %d %s", get.Code, get.Body.String())
	}
	var view struct {
		Hash string `json:"hash"`
	}
	if err := json.Unmarshal(get.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	return view.Hash
}

// putConfigKey saves one key through the console, as its admin API key would.
func putConfigKey(t *testing.T, srv *Server, key string, value any) configChangeResp {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"hash":   configHashAs(t, srv, "sk-test-admin-0001"),
		"values": map[string]any{key: value},
	})
	if err != nil {
		t.Fatal(err)
	}
	w := serve(t, srv, http.MethodPut, "/admin/config", "sk-test-admin-0001", string(body), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT %s = %d %s", key, w.Code, w.Body.String())
	}
	var resp configChangeResp
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	return resp
}

// D1: allowed_ips is a security control, but it is evaluated against the
// address clientIP returns. Behind a trusted proxy that does not overwrite
// X-Real-IP, a caller could choose that address and defeat the allowlist. Only
// client_ip_header (X-Forwarded-For by default) is believed now.
func TestAllowedIPsIgnoresClientChosenXRealIP(t *testing.T) {
	srv, _ := newConfigServer(t)
	putConfigKey(t, srv, "trusted_proxies", []string{"192.0.2.0/24"})
	if err := srv.keys.SetPolicy("sk-test-secret-0001", &apikeys.Policy{AllowedIPs: []string{"203.0.113.5"}}); err != nil {
		t.Fatal(err)
	}
	// The real client is 198.51.100.7 (the last X-Forwarded-For hop); it adds
	// an X-Real-IP of its own.
	w := serve(t, srv, http.MethodGet, "/v1/key", "sk-test-secret-0001", "", map[string]string{
		"X-Forwarded-For": "198.51.100.7",
		"X-Real-IP":       "203.0.113.5",
	})
	if w.Code != http.StatusForbidden {
		t.Fatalf("a client-chosen X-Real-IP defeated the key's IP allowlist (HTTP %d %s)", w.Code, w.Body.String())
	}
}

// client_ip_header is read through the running configuration: a console save
// changes which header is believed without a restart, and the console labels
// the key live.
func TestClientIPHeaderAppliesWithoutRestart(t *testing.T) {
	srv, _ := newConfigServer(t)
	putConfigKey(t, srv, "trusted_proxies", []string{"192.0.2.0/24"})
	if err := srv.keys.SetPolicy("sk-test-secret-0001", &apikeys.Policy{AllowedIPs: []string{"198.51.100.7"}}); err != nil {
		t.Fatal(err)
	}
	const key = "sk-test-secret-0001"
	headers := map[string]string{"X-Forwarded-For": "203.0.113.5", "X-Real-IP": "198.51.100.7"}
	if w := serve(t, srv, http.MethodGet, "/v1/key", key, "", headers); w.Code != http.StatusForbidden {
		t.Fatalf("default header: %d %s (X-Real-IP must not decide the address)", w.Code, w.Body.String())
	}

	resp := putConfigKey(t, srv, "client_ip_header", "X-Real-IP")
	if !hasKey(resp.Applied, "client_ip_header") || hasKey(resp.Restart, "client_ip_header") {
		t.Fatalf("client_ip_header applied=%v restart=%v; want a live key", resp.Applied, resp.Restart)
	}
	if w := serve(t, srv, http.MethodGet, "/v1/key", key, "", headers); w.Code != http.StatusOK {
		t.Fatalf("after the save: %d %s (X-Real-IP must be believed now)", w.Code, w.Body.String())
	}
	w := serve(t, srv, http.MethodGet, "/v1/key", key, "", map[string]string{"X-Forwarded-For": "198.51.100.7"})
	if w.Code != http.StatusForbidden {
		t.Fatalf("X-Forwarded-For alone: %d %s (only the configured header is read)", w.Code, w.Body.String())
	}
}

// The console refuses a client_ip_header that is not one header name.
func TestClientIPHeaderSaveRejectsBadName(t *testing.T) {
	srv, _ := newConfigServer(t)
	for _, bad := range []string{"X Forwarded For", "X-Forwarded-For, X-Real-IP", "X-Forwarded-For:"} {
		body, err := json.Marshal(map[string]any{
			"hash":   configHashAs(t, srv, "sk-test-admin-0001"),
			"values": map[string]any{"client_ip_header": bad},
		})
		if err != nil {
			t.Fatal(err)
		}
		w := serve(t, srv, http.MethodPut, "/admin/config", "sk-test-admin-0001", string(body), nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%q: %d %s, want 400", bad, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "client_ip_header") {
			t.Fatalf("%q: the rejection does not name the key: %s", bad, w.Body.String())
		}
	}
}

// A long forwarding header is neither joined nor split: the rightmost hop
// answers, and the walk stops after maxClientIPHops hops instead of reading a
// header whose length the caller chose.
func TestClientIPLongForwardedHeader(t *testing.T) {
	srv := newTestServer(t)
	srv.conf().TrustedProxies = []string{"172.17.0.0/16"}
	header := strings.Repeat("172.17.0.9,", 9999) + "198.51.100.7"
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "172.17.0.2:1"
	req.Header.Set("X-Forwarded-For", header)
	if got := srv.clientIP(req); got != "198.51.100.7" {
		t.Fatalf("rightmost hop of a 10000-hop header = %q, want 198.51.100.7", got)
	}
	// netip.Addr.String is the one allocation left; the header itself is read
	// in place.
	allocs := testing.AllocsPerRun(100, func() { _ = srv.clientIP(req) })
	t.Logf("a 10000-hop header costs %.0f allocations per call", allocs)
	if allocs > 2 {
		t.Fatalf("clientIP allocates %.1f times per call on a 10000-hop header, want <= 2", allocs)
	}
}

// The walk reads at most maxClientIPHops hops: 31 trusted proxies followed by
// the client resolve, a 32nd trusted hop (or anything further left) fails
// closed to the peer.
func TestClientIPHopCap(t *testing.T) {
	srv := newTestServer(t)
	srv.conf().TrustedProxies = []string{"172.17.0.0/16"}
	// A forwarding header is append-only: the client is the leftmost hop and
	// each proxy appends itself on its right.
	forwarded := func(client string, trusted int) string {
		hops := make([]string, 0, trusted+1)
		hops = append(hops, client)
		for range trusted {
			hops = append(hops, "172.17.0.9")
		}
		return strings.Join(hops, ",")
	}
	cases := []struct {
		name string
		xff  string
		want string
	}{
		{"33 trusted hops", forwarded("172.17.0.9", 33), "172.17.0.2"},
		{"32 trusted hops then the client", forwarded("198.51.100.7", 32), "172.17.0.2"},
		{"31 trusted hops then the client", forwarded("198.51.100.7", 31), "198.51.100.7"},
		{"30 trusted hops then the client", forwarded("198.51.100.7", 30), "198.51.100.7"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = "172.17.0.2:1"
			req.Header.Set("X-Forwarded-For", tc.xff)
			if got := srv.clientIP(req); got != tc.want {
				t.Errorf("%s: client ip %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

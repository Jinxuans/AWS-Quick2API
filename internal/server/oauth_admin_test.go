package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/quick"
)

func TestGuardAccountEndpointsGateway(t *testing.T) {
	acct := auth.Account{
		ID:            "enterprise-1",
		Provider:      auth.ProviderGateway,
		TenantURL:     "https://d31yh6h2v.us-east-1.enterprise.quick.aws.com",
		AuthEndpoint:  "https://auth-31yh6h2v.us-east-1.enterprise.quick.aws.com/oauth2/authorize",
		TokenEndpoint: "https://auth-31yh6h2v.us-east-1.enterprise.quick.aws.com/oauth2/token",
		Region:        "us-east-1",
	}
	if err := guardAccountEndpoints(&acct); err != nil {
		t.Fatalf("valid gateway account rejected: %v", err)
	}
	bad := acct
	bad.TokenEndpoint = "https://evil.example.com/oauth2/token"
	if err := guardAccountEndpoints(&bad); err == nil {
		t.Fatal("gateway token_endpoint outside enterprise zone accepted")
	}
	missing := acct
	missing.TokenEndpoint = ""
	if err := guardAccountEndpoints(&missing); err == nil {
		t.Fatal("gateway account without token_endpoint accepted")
	}
	badTenant := acct
	badTenant.TenantURL = "https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev"
	if err := guardAccountEndpoints(&badTenant); err == nil {
		t.Fatal("gateway account with social tenant_url accepted")
	}
}

// Pasting the consent page's own address is refused with a 400 the console
// can explain, and the login stays in authorize so the next paste can finish
// it. The view carries the loopback port so the console can spell out both
// addresses.
func TestAdminOAuthPasteOfTheConsentPageKeepsTheLogin(t *testing.T) {
	srv := newTestServer(t)
	srv.conf().AdminAPIKeys = []string{"admin-secret"}
	// The dead proxy keeps the account probes after saving off the network.
	mgr, err := quick.NewManager(srv.store, "socks5h://127.0.0.1:1", false)
	if err != nil {
		t.Fatal(err)
	}
	srv.manager.Close()
	srv.manager = mgr
	defer mgr.Close()

	awsMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/client/register" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"clientId": "mock-client-id", "clientSecret": "mock-client-secret", "clientSecretExpiresAt": time.Now().Add(time.Hour).Unix()})
	}))
	defer awsMock.Close()
	srv.oauthBaseURL, srv.oauthTenantBase = awsMock.URL, awsMock.URL

	post := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer admin-secret")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}
	decode := func(w *httptest.ResponseRecorder) webLoginView {
		t.Helper()
		var v webLoginView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatalf("login view %s: %v", w.Body.String(), err)
		}
		return v
	}

	start := decode(post("/admin/oauth/login", `{}`))
	link, _ := url.Parse(start.URL)
	surface := strings.Split(link.Query().Get("qwSurface"), ":")
	if len(surface) != 4 || start.CallbackPort == 0 || start.Phase != "login" {
		t.Fatalf("start view %+v", start)
	}
	nonce, port := surface[1], surface[2]
	if start.CallbackPort != mustPort(t, port) {
		t.Fatalf("callback_port %d, want %s", start.CallbackPort, port)
	}
	paste := func(raw string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]string{"login_id": start.LoginID, "url": raw})
		return post("/admin/oauth/paste", string(b))
	}
	signedIn := "http://localhost:" + port + "/callback?nonce=" + nonce + "&issuerUrl=https%3A%2F%2Fidentitycenter.amazonaws.com%2Fssoins-web&tenantUrl=https%3A%2F%2Fcell-web.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev&idcRegion=us-east-1"
	authorizing := decode(paste(signedIn))
	if authorizing.Phase != "authorize" || authorizing.AuthorizeURL == "" || authorizing.CallbackPort != start.CallbackPort {
		t.Fatalf("sign-in paste: %+v", authorizing)
	}

	w := paste(authorizing.AuthorizeURL)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "oauth_paste_rejected") || !strings.Contains(w.Body.String(), "consent page") {
		t.Fatalf("pasting the consent page: %d %s", w.Code, w.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/oauth/login?login_id="+start.LoginID, nil)
	req.Header.Set("Authorization", "Bearer admin-secret")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	polled := decode(rec)
	if rec.Code != http.StatusOK || polled.Phase != "authorize" || polled.AuthorizeURL != authorizing.AuthorizeURL || polled.CallbackPort != start.CallbackPort {
		t.Fatalf("after the refusal: %d %+v", rec.Code, polled)
	}
}

func mustPort(t *testing.T, s string) int {
	t.Helper()
	var p int
	for _, c := range s {
		if c < '0' || c > '9' {
			t.Fatalf("callback port %q", s)
		}
		p = p*10 + int(c-'0')
	}
	return p
}

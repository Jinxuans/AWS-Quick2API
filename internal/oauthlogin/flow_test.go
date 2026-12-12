package oauthlogin

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"quick2api/internal/clientversion"
)

const (
	testTenant = "https://qbs-cell1.dp.appintegrations.us-west-2.prod.plato.ai.aws.dev"
	testIssuer = "https://identitycenter.amazonaws.com/ssoins-test"
)

// fakeAWS stands in for oidc.<region>.amazonaws.com and the tenant.
type fakeAWS struct {
	srv *httptest.Server

	mu         sync.Mutex
	registered map[string]any
	exchanged  map[string]any
	userInfo   map[string]any
	infoStatus int
}

func newFakeAWS(t *testing.T) *fakeAWS {
	f := &fakeAWS{userInfo: map[string]any{"userInfo": map[string]any{"email": "a@example.com", "displayName": "Alice", "awsAccountId": "123456789012"}}, infoStatus: http.StatusOK}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/client/register":
			f.registered = body
			_ = json.NewEncoder(w).Encode(map[string]any{"clientId": "cid", "clientSecret": "csec", "clientSecretExpiresAt": 2000000000})
		case "/token":
			f.exchanged = body
			_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": "aoa_x", "refreshToken": "aor_x", "expiresIn": 3600})
		case "/integration/quick-work/user-info":
			if r.Header.Get("Authorization") != "Bearer aoa_x" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(f.infoStatus)
			_ = json.NewEncoder(w).Encode(f.userInfo)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAWS) options(complete func(context.Context, Result) (string, error)) Options {
	return Options{
		Complete:   complete,
		OIDCBase:   func(string) string { return f.srv.URL },
		TenantBase: func(string) string { return f.srv.URL },
	}
}

func startFlow(t *testing.T, opts Options) *Flow {
	t.Helper()
	flow, err := Start(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(flow.Close)
	return flow
}

// signInParts reads the nonce and port from the sign-in link.
func signInParts(t *testing.T, flow *Flow) (nonce, port string) {
	t.Helper()
	u, err := url.Parse(flow.URL())
	if err != nil || u.Host != "quick.aws.com" || u.Path != "/sn" {
		t.Fatalf("sign-in link %q", flow.URL())
	}
	parts := strings.Split(u.Query().Get("qwSurface"), ":")
	if len(parts) != 4 || parts[0] != "desktop" || parts[3] != clientversion.Version {
		t.Fatalf("qwSurface %q", u.Query().Get("qwSurface"))
	}
	return parts[1], parts[2]
}

func callbackURL(port, nonce string, extra url.Values) string {
	q := url.Values{"nonce": {nonce}, "tenantUrl": {testTenant + "/"}, "issuerUrl": {testIssuer}, "idcRegion": {"us-west-2"}}
	for k, v := range extra {
		q[k] = v
	}
	return "http://localhost:" + port + "/callback?" + q.Encode()
}

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// A browser on this machine only opens the link: the sign-in callback goes
// on to the consent page by itself, and the consent callback stores the
// account under the identity user-info reports.
func TestLocalBrowserSignsInThroughTheListener(t *testing.T) {
	aws := newFakeAWS(t)
	var got Result
	flow := startFlow(t, aws.options(func(_ context.Context, r Result) (string, error) {
		got = r
		return "", nil
	}))
	nonce, port := signInParts(t, flow)

	resp, err := noRedirect.Get(strings.Replace(callbackURL(port, nonce, nil), "localhost", "127.0.0.1", 1))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	auth, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || auth == nil || !strings.HasPrefix(auth.String(), aws.srv.URL+"/authorize?") {
		t.Fatalf("sign-in callback answered %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	redirect := "http://127.0.0.1:" + port
	q := auth.Query()
	if q.Get("redirect_uri") != redirect || q.Get("scope") != DefaultScope || q.Get("client_id") != "cid" || q.Get("code_challenge_method") != "S256" || flow.Phase() != PhaseAuthorize {
		t.Fatalf("consent page %v, phase %s", q, flow.Phase())
	}
	aws.mu.Lock()
	reg := aws.registered
	aws.mu.Unlock()
	if reg["issuerUrl"] != testIssuer || reg["clientName"] != clientName || reg["redirectUris"].([]any)[0] != redirect {
		t.Fatalf("client registration %v", reg)
	}

	resp, err = http.Get(redirect + "/?code=the-code&state=" + url.QueryEscape(q.Get("state")))
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(page), "a@example.com") {
		t.Fatalf("consent callback answered %d %s", resp.StatusCode, page)
	}
	<-flow.Done()
	aws.mu.Lock()
	ex := aws.exchanged
	aws.mu.Unlock()
	sum := sha256.Sum256([]byte(ex["codeVerifier"].(string)))
	if ex["code"] != "the-code" || ex["redirectUri"] != redirect || base64.RawURLEncoding.EncodeToString(sum[:]) != q.Get("code_challenge") {
		t.Fatalf("token exchange %v", ex)
	}
	if flow.Phase() != PhaseDone || flow.Err() != nil {
		t.Fatalf("phase %s err %v", flow.Phase(), flow.Err())
	}
	want := Result{TenantURL: testTenant, IssuerURL: testIssuer, Region: "us-west-2", Email: "a@example.com", DisplayName: "Alice", AWSAccountID: "123456789012"}
	if got.TenantURL != want.TenantURL || got.IssuerURL != want.IssuerURL || got.Region != want.Region || got.Email != want.Email ||
		got.DisplayName != want.DisplayName || got.AWSAccountID != want.AWSAccountID || got.Tokens.RefreshToken != "aor_x" || got.Client.ClientSecret != "csec" {
		t.Fatalf("result %+v", got)
	}
	acct := got.Account("social-1", "direct", time.Unix(1000, 0))
	if acct.ID != "social-1" || acct.Email != "a@example.com" || acct.AccessTokenExpiry != 4600 || acct.ProxyURL != "direct" || acct.ClientID != "cid" {
		t.Fatalf("account %+v", acct)
	}
	// The listener closes once the login has ended.
	waitClosed(t, redirect)
}

func waitClosed(t *testing.T, base string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := http.Get(base + "/"); err != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the loopback listener is still open")
}

// A browser on another machine lands on addresses it cannot open; pasting
// them runs the same steps. Addresses from another login or out of order are
// refused without ending the login.
func TestPastedAddressesRunTheStepsAndStrayOnesAreRefused(t *testing.T) {
	aws := newFakeAWS(t)
	aws.infoStatus = http.StatusInternalServerError // user-info failing does not fail the login
	flow := startFlow(t, aws.options(nil))
	nonce, port := signInParts(t, flow)

	refused := func(raw, why string) {
		t.Helper()
		if _, err := flow.Paste(raw); !IsRejected(err) {
			t.Fatalf("%s: got %v, want a refusal", why, err)
		}
	}
	refused("", "empty paste")
	refused("https://example.com/page", "not a callback")
	refused(callbackURL(port, "other-nonce", nil), "another login's sign-in")
	refused("http://127.0.0.1:"+port+"/?code=c&state=whatever", "consent before sign-in")
	if flow.Phase() != PhaseLogin {
		t.Fatalf("refusals changed the phase to %s", flow.Phase())
	}

	next, err := flow.Paste(callbackURL(port, nonce, nil))
	if err != nil || !strings.HasPrefix(next, aws.srv.URL+"/authorize?") {
		t.Fatalf("sign-in paste: %q %v", next, err)
	}
	if again, err := flow.Paste(callbackURL(port, nonce, nil)); err != nil || again != next {
		t.Fatalf("repeating the sign-in paste: %q %v", again, err)
	}
	u, _ := url.Parse(next)
	state := u.Query().Get("state")
	refused("http://127.0.0.1:"+port+"/?code=c&state=wrong", "another login's consent")

	// Only the query matters: a pasted bare query string works too.
	if next, err := flow.Paste("code=c&state=" + url.QueryEscape(state)); err != nil || next != "" {
		t.Fatalf("consent paste: %q %v", next, err)
	}
	if flow.Phase() != PhaseDone || flow.Result().Email != "" || flow.Result().Tokens.AccessToken != "aoa_x" {
		t.Fatalf("phase %s result %+v", flow.Phase(), flow.Result())
	}
	if _, err := flow.Paste("code=c&state=" + url.QueryEscape(state)); err != nil {
		t.Fatalf("repeating the consent paste after the login: %v", err)
	}
}

// The consent page's own address carries this login's state but no code. A
// paste of it must not end the login, and neither the sign-in link nor the
// consent page is a callback to run.
func TestConsentAddressWithoutCodeIsRefusedAndTheLoginSurvives(t *testing.T) {
	aws := newFakeAWS(t)
	var got Result
	flow := startFlow(t, aws.options(func(_ context.Context, r Result) (string, error) {
		got = r
		return "", nil
	}))
	nonce, port := signInParts(t, flow)
	next, err := flow.Paste(callbackURL(port, nonce, nil))
	if err != nil {
		t.Fatal(err)
	}
	consent, _ := url.Parse(next)
	state := consent.Query().Get("state")

	if _, err := flow.Paste("http://127.0.0.1:" + port + "/?state=" + url.QueryEscape(state)); !IsRejected(err) || !strings.Contains(err.Error(), "carries no code") {
		t.Fatalf("consent address without a code: got %v, want a refusal", err)
	}
	if flow.Phase() != PhaseAuthorize {
		t.Fatalf("the refusal ended the login: phase %s", flow.Phase())
	}
	if _, err := flow.Paste(next); !IsRejected(err) || !strings.Contains(err.Error(), "consent page") {
		t.Fatalf("the consent page itself: got %v, want a refusal naming it", err)
	}
	if _, err := flow.Paste(flow.URL()); !IsRejected(err) || !strings.Contains(err.Error(), "sign-in link") {
		t.Fatalf("the sign-in link itself: got %v, want a refusal naming it", err)
	}
	// Repeating step 1 is idempotent; the loopback listener relies on it.
	if again, err := flow.Paste(callbackURL(port, nonce, nil)); err != nil || again != next {
		t.Fatalf("repeating step 1: %q %v", again, err)
	}
	if flow.Phase() != PhaseAuthorize {
		t.Fatalf("phase after the refusals: %s", flow.Phase())
	}
	if next, err := flow.Paste("http://127.0.0.1:" + port + "/?code=the-code&state=" + url.QueryEscape(state)); err != nil || next != "" {
		t.Fatalf("a valid code after the refusals: %q %v", next, err)
	}
	<-flow.Done()
	if flow.Phase() != PhaseDone || flow.Err() != nil || got.Email != "a@example.com" {
		t.Fatalf("phase %s err %v result %+v", flow.Phase(), flow.Err(), got)
	}
}

// The tenant comes from the sign-in callback only: one without it fails the
// login instead of guessing an address whose quota could never be read.
func TestSignInWithoutTenantFailsTheLogin(t *testing.T) {
	aws := newFakeAWS(t)
	flow := startFlow(t, aws.options(nil))
	nonce, port := signInParts(t, flow)
	raw := strings.Replace(callbackURL(port, nonce, nil), "tenantUrl=", "x=", 1)
	if _, err := flow.Paste(raw); err == nil || IsRejected(err) || !strings.Contains(err.Error(), "tenantUrl") {
		t.Fatalf("got %v", err)
	}
	if flow.Phase() != PhaseFailed {
		t.Fatalf("phase %s", flow.Phase())
	}
	select {
	case <-flow.Done():
	default:
		t.Fatal("a failed login is not done")
	}
}

func TestSignInErrorAndDeniedConsentFailTheLogin(t *testing.T) {
	aws := newFakeAWS(t)
	flow := startFlow(t, aws.options(nil))
	nonce, port := signInParts(t, flow)
	next, err := flow.Paste(callbackURL(port, nonce, nil))
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(next)
	_, err = flow.Paste("error=access_denied&error_description=user+said+no&state=" + url.QueryEscape(u.Query().Get("state")))
	if err == nil || IsRejected(err) || !strings.Contains(err.Error(), "user said no") || flow.Phase() != PhaseFailed {
		t.Fatalf("denied consent: %v, phase %s", err, flow.Phase())
	}

	flow2 := startFlow(t, aws.options(nil))
	nonce2, port2 := signInParts(t, flow2)
	if _, err := flow2.Paste(callbackURL(port2, nonce2, url.Values{"error": {"login_failed"}})); err == nil || IsRejected(err) || flow2.Phase() != PhaseFailed {
		t.Fatalf("sign-in error: %v, phase %s", err, flow2.Phase())
	}
}

func TestCloseAndTimeoutEndALogin(t *testing.T) {
	aws := newFakeAWS(t)
	flow := startFlow(t, aws.options(nil))
	flow.Close()
	<-flow.Done()
	if flow.Phase() != PhaseFailed || !strings.Contains(flow.Err().Error(), "cancelled") {
		t.Fatalf("closed login: phase %s err %v", flow.Phase(), flow.Err())
	}
	opts := aws.options(nil)
	opts.Timeout = 50 * time.Millisecond
	timed := startFlow(t, opts)
	select {
	case <-timed.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the login did not time out")
	}
	if !strings.Contains(timed.Err().Error(), "timed out") {
		t.Fatalf("timeout error %v", timed.Err())
	}
}

func TestRegionFromTenant(t *testing.T) {
	cases := map[string]string{
		"https://cell-1.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev":         "us-east-1",
		"https://qbs-cell9.dp.appintegrations.ap-northeast-1.prod.plato.ai.aws.dev": "ap-northeast-1",
		"https://quick.aws.com": "",
		"":                      "",
	}
	for in, want := range cases {
		if got := regionFromTenant(in); got != want {
			t.Errorf("regionFromTenant(%q) = %q, want %q", in, got, want)
		}
	}
}

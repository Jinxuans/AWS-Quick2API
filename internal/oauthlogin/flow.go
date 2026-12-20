package oauthlogin

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/netguard"
)

// A Flow is one sign-in, from the quick.aws.com link to a stored account:
//
//	quick.aws.com/sn?qwSurface=desktop:<nonce>:<port>:<version>   (social sign-in)
//	  → localhost:<port>/callback?nonce&tenantUrl&issuerUrl&idcRegion
//	  → client/register, then 302 to oidc.<region>.amazonaws.com/authorize
//	  → 127.0.0.1:<port>/?code&state                                (consent)
//	  → token exchange, user-info, Options.Complete
//
// With Options.Enterprise the whole sign-in runs against Amazon Quick's
// enterprise gateway instead:
//
//	<region>.quicksight.aws.amazon.com/sn/start/app-integrations/quickwork-enterprise-login
//	  → localhost:18080/callback?nonce&clientId&tenantUrl&authEndpoint&tokenEndpoint&...
//	  → 302 to authEndpoint (AIDP PKCE authorize, resource=<tenantUrl>)
//	  → localhost:18080/?code&state
//	  → enterprise token exchange, currentUser, Options.Complete
//
// A browser on the same machine reaches the loopback listener by itself, so
// the user only opens the link. A browser elsewhere lands on an address it
// cannot open; pasting that address into Paste runs the same step.

// Phase is how far a login got.
type Phase string

const (
	PhaseLogin     Phase = "login"     // waiting for the sign-in on quick.aws.com
	PhaseAuthorize Phase = "authorize" // waiting for consent on the AWS page
	PhaseSaving    Phase = "saving"    // exchanging the code and storing the account
	PhaseDone      Phase = "done"
	PhaseFailed    Phase = "failed"
)

const (
	defaultTimeout = 10 * time.Minute
	callTimeout    = 25 * time.Second
)

// Options configure a Flow.
type Options struct {
	// HTTPClient carries the account's egress proxy to AWS and the tenant.
	HTTPClient *http.Client
	// Proxy is redacted from network errors.
	Proxy string
	// Scopes default to DefaultScope.
	Scopes []string
	// Timeout ends a login nobody finishes; default 10 minutes.
	Timeout time.Duration
	// Complete stores the signed-in account. Its label (the email) is shown
	// on the browser's final page; an error fails the login.
	Complete func(ctx context.Context, r Result) (label string, err error)
	// OIDCBase and TenantBase point the AWS and tenant calls elsewhere in tests.
	OIDCBase   func(region string) string
	TenantBase func(tenantURL string) string
	// Enterprise selects the Amazon Quick enterprise SSO (AIDP Gateway) flow.
	Enterprise bool
	// Region is the AWS region of the enterprise account (default us-east-1).
	Region string
	// AllowCustomEndpoints lets tests point the enterprise flow at stand-in
	// servers; production callers leave it false.
	AllowCustomEndpoints bool
}

// Result is a signed-in account.
type Result struct {
	TenantURL, IssuerURL, Region string
	Client                       Registration
	Tokens                       Tokens
	// Email, DisplayName and AWSAccountID come from user-info; they are empty
	// when it failed, which does not fail the login.
	Email, DisplayName, AWSAccountID string
	// Enterprise fields. Provider is auth.ProviderGateway for an enterprise
	// sign-in and empty for a social sign-in.
	Provider                                                              string
	AuthEndpoint, TokenEndpoint, Namespace, AccountName, UserARN, Edition string
}

// Account is r as a stored account.
func (r Result) Account(id, proxyURL string, now time.Time) auth.Account {
	expiresIn := r.Tokens.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	acct := auth.Account{
		ID:                    id,
		Email:                 r.Email,
		DisplayName:           r.DisplayName,
		AWSAccountID:          r.AWSAccountID,
		ProxyURL:              proxyURL,
		Provider:              r.Provider,
		Edition:               r.Edition,
		TenantURL:             r.TenantURL,
		IssuerURL:             r.IssuerURL,
		AuthEndpoint:          r.AuthEndpoint,
		TokenEndpoint:         r.TokenEndpoint,
		Region:                r.Region,
		Namespace:             r.Namespace,
		AccountName:           r.AccountName,
		UserARN:               r.UserARN,
		ClientID:              r.Client.ClientID,
		ClientSecret:          r.Client.ClientSecret,
		ClientSecretExpiresAt: float64(r.Client.ClientSecretExpiresAt),
		AccessToken:           r.Tokens.AccessToken,
		AccessTokenExpiry:     float64(now.Unix() + expiresIn),
		RefreshToken:          r.Tokens.RefreshToken,
	}
	return acct
}

// RejectedError is a callback that does not fit the login's current step: a
// link from another login, the steps out of order, a repeat. The login
// carries on.
type RejectedError struct{ msg string }

func (e *RejectedError) Error() string { return e.msg }

func rejected(msg string) error { return &RejectedError{msg: msg} }

// IsRejected reports a RejectedError.
func IsRejected(err error) bool {
	var r *RejectedError
	return errors.As(err, &r)
}

// Flow is one running login.
type Flow struct {
	opts                              Options
	ctx                               context.Context
	cancel                            context.CancelFunc
	nonce, state, verifier, challenge string
	port                              int
	redirectURI                       string
	signInURL                         string
	srv                               *http.Server
	timer                             *time.Timer
	stopOnce                          sync.Once
	done                              chan struct{}

	enterprise bool
	region     string

	mu      sync.Mutex
	phase   Phase
	busy    bool // a client registration is running
	authURL string
	disc    discovery
	reg     Registration
	entDisc enterpriseDiscovery
	result  Result
	label   string
	err     error
}

type discovery struct{ tenant, issuer, region string }

// Start listens on a free loopback port and returns the login whose URL the
// user opens.
func Start(opts Options) (*Flow, error) {
	if opts.HTTPClient == nil {
		opts.HTTPClient = &http.Client{Timeout: callTimeout}
	}
	if len(opts.Scopes) == 0 {
		opts.Scopes = []string{DefaultScope}
	}
	if opts.Enterprise {
		if opts.Region == "" {
			opts.Region = "us-east-1"
		}
		if err := netguard.Region(opts.Region); err != nil {
			return nil, err
		}
	}
	if opts.Timeout <= 0 {
		opts.Timeout = defaultTimeout
	}
	if opts.OIDCBase == nil {
		opts.OIDCBase = oidcBase
	}
	if opts.TenantBase == nil {
		opts.TenantBase = func(tenant string) string { return tenant }
	}
	bindPort := 0
	if opts.Enterprise && !opts.AllowCustomEndpoints {
		// The pre-registered enterprise desktop OAuth client only accepts
		// http://localhost:18080 as its redirect URI.
		bindPort = EnterpriseCallbackPort
	}
	ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", bindPort))
	if err != nil {
		if bindPort != 0 {
			return nil, fmt.Errorf("listen on enterprise callback port %d: %w", bindPort, err)
		}
		return nil, fmt.Errorf("listen on a loopback port: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	listeners := []net.Listener{ln}
	// quick.aws.com sends the browser to localhost, which may resolve to ::1
	// first; without IPv6 the browser falls back to 127.0.0.1.
	if ln6, err := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", port)); err == nil {
		listeners = append(listeners, ln6)
	}
	nonce, state := randomHex(16), randomHex(16)
	redirectHost := "127.0.0.1"
	signInURL := discoveryURL(nonce, port)
	if opts.Enterprise {
		nonce, state = randomURLSafe(32), randomURLSafe(32)
		redirectHost = "localhost"
		signInURL = enterpriseDiscoveryURL(opts.Region, nonce, port)
	}
	f := &Flow{
		opts:        opts,
		enterprise:  opts.Enterprise,
		region:      opts.Region,
		nonce:       nonce,
		state:       state,
		port:        port,
		redirectURI: fmt.Sprintf("http://%s:%d", redirectHost, port),
		phase:       PhaseLogin,
		done:        make(chan struct{}),
	}
	f.verifier, f.challenge = pkce()
	f.signInURL = signInURL
	f.ctx, f.cancel = context.WithCancel(context.Background())
	f.srv = &http.Server{Handler: http.HandlerFunc(f.serve), ReadHeaderTimeout: 10 * time.Second}
	// Armed before serving: a step that ends the login stops the timer. The
	// timer's goroutine starts inside AfterFunc, before the assignment, so
	// both sides take mu; otherwise the race detector (rightly) sees the
	// assignment racing with shutdown's read.
	minutes := int(opts.Timeout.Round(time.Minute) / time.Minute)
	f.mu.Lock()
	f.timer = time.AfterFunc(opts.Timeout, func() {
		f.finish(fmt.Errorf("the login timed out after %d minutes; start a new one", minutes), true)
	})
	f.mu.Unlock()
	for _, l := range listeners {
		go func(l net.Listener) { _ = f.srv.Serve(l) }(l)
	}
	return f, nil
}

// URL is the sign-in link the user opens.
func (f *Flow) URL() string { return f.signInURL }

// Done closes when the login has finished or failed.
func (f *Flow) Done() <-chan struct{} { return f.done }

// Phase is how far the login got.
func (f *Flow) Phase() Phase {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.phase
}

// Port is the loopback port the browser is redirected to.
func (f *Flow) Port() int { return f.port }

// RedirectURI is the OAuth redirect URI of this login: http://127.0.0.1:<port>
// for social sign-in, http://localhost:<port> for enterprise sign-in.
func (f *Flow) RedirectURI() string { return f.redirectURI }

// Enterprise reports whether this is the enterprise SSO flow.
func (f *Flow) Enterprise() bool { return f.enterprise }

// AuthorizeURL is the AWS consent page, once the sign-in arrived.
func (f *Flow) AuthorizeURL() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.authURL
}

// Err is why the login failed.
func (f *Flow) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

// Label is what Complete called the stored account.
func (f *Flow) Label() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.label
}

// Result is the signed-in account, once done.
func (f *Flow) Result() Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.result
}

// Close cancels a login that has not reached its saving step.
func (f *Flow) Close() { f.finish(errors.New("the login was cancelled"), true) }

// Paste runs the step of an address the browser was redirected to but could
// not open. After the sign-in it returns the consent page to open next;
// after the consent it returns "" once the account is stored.
func (f *Flow) Paste(raw string) (next string, err error) {
	q, err := callbackQuery(raw)
	if err != nil {
		return "", err
	}
	return f.handle(q)
}

func callbackQuery(raw string) (url.Values, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, rejected("paste the full address the browser was redirected to")
	}
	if !strings.Contains(s, "://") {
		s = "http://127.0.0.1/?" + strings.TrimPrefix(s, "?")
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, rejected("the pasted text is not a URL")
	}
	q := u.Query()
	if frag := strings.TrimPrefix(u.Fragment, "?"); strings.Contains(frag, "=") {
		if fq, err := url.ParseQuery(frag); err == nil {
			for k, v := range fq {
				if q.Get(k) == "" {
					q[k] = v
				}
			}
		}
	}
	return q, nil
}

// handle runs the step q is the callback of.
func (f *Flow) handle(q url.Values) (string, error) {
	switch {
	case q.Get("nonce") != "":
		return f.signedIn(q)
	case q.Get("qwSurface") != "":
		return "", rejected("this is the sign-in link itself; open it, sign in, then paste the localhost address the browser lands on")
	case q.Get("client_id") != "" && q.Get("response_type") != "" && !q.Has("code"):
		if f.opts.Enterprise {
			return "", rejected(fmt.Sprintf("this is the enterprise sign-in page itself; open it, finish signing in, then paste the %s/?code=… address", f.redirectURI))
		}
		return "", rejected(fmt.Sprintf("this is the AWS consent page itself; open it, choose Allow, then paste the %s/?code=… address", f.redirectURI))
	case q.Has("code") || q.Has("state") || q.Has("error"):
		return "", f.authorized(q)
	}
	return "", rejected("this is not a sign-in callback; paste the full address the browser was redirected to")
}

// signedIn handles the quick.aws.com callback: it registers a client for the
// account's Identity Center and returns the consent page.
func (f *Flow) signedIn(q url.Values) (string, error) {
	if !sameSecret(q.Get("nonce"), f.nonce) {
		return "", rejected("this sign-in address belongs to another login; use the link of this one")
	}
	f.mu.Lock()
	switch {
	case f.phase == PhaseFailed:
		err := f.err
		f.mu.Unlock()
		return "", err
	case f.phase == PhaseAuthorize:
		next := f.authURL
		f.mu.Unlock()
		return next, nil
	case f.phase != PhaseLogin:
		f.mu.Unlock()
		return "", rejected("this login is already past the sign-in step")
	case f.busy:
		f.mu.Unlock()
		return "", rejected("the sign-in is being processed; wait a moment")
	}
	f.busy = true
	f.mu.Unlock()

	if q.Get("error") != "" {
		return "", f.fail(fmt.Errorf("sign-in failed: %s", describeError(q)))
	}
	if f.opts.Enterprise {
		ed, err := parseEnterpriseDiscovery(q, f.opts.AllowCustomEndpoints, f.opts.Region)
		if err != nil {
			return "", f.fail(err)
		}
		next := enterpriseAuthorizeURL(ed.authEndpoint, ed.clientID, f.redirectURI, f.state, f.challenge, ed.tenant)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.phase != PhaseLogin { // cancelled or timed out meanwhile
			return "", f.err
		}
		f.entDisc, f.authURL, f.phase, f.busy = ed, next, PhaseAuthorize, false
		return next, nil
	}
	d, err := parseDiscovery(q)
	if err != nil {
		return "", f.fail(err)
	}
	base := f.opts.OIDCBase(d.region)
	ctx, cancel := context.WithTimeout(f.ctx, callTimeout)
	reg, err := registerClient(ctx, f.opts.HTTPClient, base, d.issuer, f.redirectURI, f.opts.Scopes, f.opts.Proxy)
	cancel()
	if err != nil {
		return "", f.fail(err)
	}
	next := authorizeURL(base, reg.ClientID, f.redirectURI, f.opts.Scopes, f.state, f.challenge)

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.phase != PhaseLogin { // cancelled or timed out meanwhile
		return "", f.err
	}
	f.disc, f.reg, f.authURL, f.phase, f.busy = d, reg, next, PhaseAuthorize, false
	return next, nil
}

func parseDiscovery(q url.Values) (discovery, error) {
	first := func(keys ...string) string {
		for _, k := range keys {
			if v := strings.TrimSpace(q.Get(k)); v != "" {
				return v
			}
		}
		return ""
	}
	var d discovery
	tenant := first("tenantUrl", "tenant_url")
	if tenant == "" {
		return d, errors.New("the sign-in callback carries no tenantUrl; sign in again")
	}
	var err error
	if d.tenant, err = netguard.TenantURL(strings.TrimRight(tenant, "/")); err != nil {
		return d, err
	}
	issuer := first("issuerUrl", "issuer_url", "issuer")
	if issuer == "" {
		if id := first("idcInstanceId", "idc_instance_id"); id != "" {
			issuer = "https://identitycenter.amazonaws.com/" + id
		}
	}
	if issuer == "" {
		return d, errors.New("the sign-in callback carries no issuerUrl; sign in again")
	}
	if d.issuer, err = netguard.IssuerURL(issuer); err != nil {
		return d, err
	}
	d.region = first("idcRegion", "idc_region")
	if d.region == "" {
		d.region = regionFromTenant(d.tenant)
	}
	if d.region == "" {
		d.region = "us-east-1"
	}
	return d, netguard.Region(d.region)
}

// authorized handles the consent callback: it exchanges the code, reads the
// account's identity and stores the account.
func (f *Flow) authorized(q url.Values) error {
	if !sameSecret(q.Get("state"), f.state) {
		return rejected("this authorization address belongs to another login; use the consent page of this one")
	}
	f.mu.Lock()
	switch f.phase {
	case PhaseDone:
		f.mu.Unlock()
		return nil
	case PhaseFailed:
		err := f.err
		f.mu.Unlock()
		return err
	case PhaseLogin:
		f.mu.Unlock()
		return rejected("finish the sign-in step first: its address comes before this one")
	case PhaseSaving:
		f.mu.Unlock()
		return rejected("the authorization is being processed; wait a moment")
	}
	// This login's state without a code or an error is the consent page's own
	// address, not the browser's way back: keep the login so a valid code can
	// still complete it.
	if q.Get("error") == "" && strings.TrimSpace(q.Get("code")) == "" {
		f.mu.Unlock()
		return rejected("this authorization address carries no code; open the AWS consent page, choose Allow, then paste the address the browser lands on")
	}
	f.phase = PhaseSaving
	d, reg := f.disc, f.reg
	ed := f.entDisc
	f.mu.Unlock()

	if q.Get("error") != "" {
		return f.fail(fmt.Errorf("authorization failed: %s", describeError(q)))
	}
	code := strings.TrimSpace(q.Get("code"))
	if code == "" {
		return f.fail(errors.New("the authorization callback carries no code"))
	}
	var res Result
	if f.opts.Enterprise {
		ctx, cancel := context.WithTimeout(f.ctx, callTimeout)
		tok, err := exchangeEnterpriseCode(ctx, f.opts.HTTPClient, ed.tokenEndpoint, ed.clientID, f.redirectURI, code, f.verifier, ed.tenant, f.opts.Proxy)
		cancel()
		if err != nil {
			return f.fail(err)
		}
		res = Result{
			Provider:      auth.ProviderGateway,
			TenantURL:     ed.tenant,
			AuthEndpoint:  ed.authEndpoint,
			TokenEndpoint: ed.tokenEndpoint,
			Region:        ed.region,
			Namespace:     ed.namespace,
			AWSAccountID:  ed.account,
			Client:        Registration{ClientID: ed.clientID},
			Tokens:        tok,
		}
		ctx, cancel = context.WithTimeout(f.ctx, 10*time.Second)
		if info, err := fetchEnterpriseUserInfo(ctx, f.opts.HTTPClient, f.opts.TenantBase(ed.tenant), tok.AccessToken, f.opts.Proxy); err == nil {
			res.Email, res.DisplayName, res.AWSAccountID, res.AccountName, res.UserARN, res.Edition =
				info.Email, info.DisplayName, info.AWSAccountID, info.AccountName, info.UserARN, info.Edition
			if res.AWSAccountID == "" {
				res.AWSAccountID = ed.account
			}
		}
		cancel()
	} else {
		ctx, cancel := context.WithTimeout(f.ctx, callTimeout)
		tok, err := exchangeCode(ctx, f.opts.HTTPClient, f.opts.OIDCBase(d.region), reg, f.redirectURI, code, f.verifier, f.opts.Proxy)
		cancel()
		if err != nil {
			return f.fail(err)
		}
		res = Result{TenantURL: d.tenant, IssuerURL: d.issuer, Region: d.region, Client: reg, Tokens: tok}
		ctx, cancel = context.WithTimeout(f.ctx, 10*time.Second)
		if info, err := fetchUserInfo(ctx, f.opts.HTTPClient, f.opts.TenantBase(d.tenant), tok.AccessToken, f.opts.Proxy); err == nil {
			res.Email, res.DisplayName, res.AWSAccountID = info.Email, info.DisplayName, info.AWSAccountID
		}
		cancel()
	}
	label := res.Email
	if f.opts.Complete != nil {
		ctx, cancel := context.WithTimeout(f.ctx, time.Minute)
		named, err := f.opts.Complete(ctx, res)
		cancel()
		if err != nil {
			return f.fail(err)
		}
		if named != "" {
			label = named
		}
	}

	f.mu.Lock()
	f.phase, f.result, f.label = PhaseDone, res, label
	close(f.done)
	f.mu.Unlock()
	f.shutdown()
	return nil
}

func describeError(q url.Values) string {
	msg := strings.TrimSpace(q.Get("error"))
	if desc := strings.TrimSpace(q.Get("error_description")); desc != "" {
		msg += ": " + desc
	}
	return msg
}

func (f *Flow) fail(err error) error { return f.finish(err, false) }

// finish fails a login that has not ended. A stop from outside (timeout,
// Close) leaves a login that is saving to end on its own, so a stored account
// is never reported as failed.
func (f *Flow) finish(err error, external bool) error {
	f.mu.Lock()
	if f.phase == PhaseDone || f.phase == PhaseFailed || (external && f.phase == PhaseSaving) {
		prev := f.err
		f.mu.Unlock()
		return prev
	}
	f.phase, f.err, f.busy = PhaseFailed, err, false
	close(f.done)
	f.mu.Unlock()
	f.shutdown()
	return err
}

// shutdown stops the listener once the page of the step that ended the login
// has gone out.
func (f *Flow) shutdown() {
	f.stopOnce.Do(func() {
		f.mu.Lock()
		timer := f.timer
		f.mu.Unlock()
		if timer != nil {
			timer.Stop()
		}
		f.cancel()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = f.srv.Shutdown(ctx)
		}()
	})
}

func sameSecret(got, want string) bool {
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// serve answers the browser on the loopback listener.
func (f *Flow) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/favicon.ico" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.URL.Path != "/" && r.URL.Path != "/callback" {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	if r.URL.Path == "/" && !q.Has("code") && !q.Has("state") && !q.Has("error") {
		page(w, http.StatusOK, "等待登录 / Waiting for sign-in", "请在 quick.aws.com 完成登录。<br>Finish signing in on quick.aws.com.")
		return
	}
	next, err := f.handle(q)
	switch {
	case next != "":
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, next, http.StatusFound)
	case err == nil:
		who := html.EscapeString(f.Label())
		page(w, http.StatusOK, "登录完成 / Signed in", who+" 已添加，可以关闭此页面。<br>"+who+" was added. You can close this tab.")
	case IsRejected(err):
		page(w, http.StatusBadRequest, "链接未被接受 / Link not accepted", html.EscapeString(err.Error()))
	default:
		page(w, http.StatusBadGateway, "登录失败 / Sign-in failed", html.EscapeString(err.Error()))
	}
}

func page(w http.ResponseWriter, status int, title, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><title>quick2api</title>
<style>body{font-family:system-ui,sans-serif;max-width:34rem;margin:15vh auto;padding:0 1.5rem;line-height:1.6;color:#222}h1{font-size:1.25rem}</style>
</head><body><h1>%s</h1><p>%s</p></body></html>`, html.EscapeString(title), body)
}

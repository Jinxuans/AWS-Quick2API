package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/netguard"
	"quick2api/internal/netproxy"
	"quick2api/internal/oauthlogin"
	"quick2api/internal/quick"
)

// Console sign-in runs oauthlogin: each login listens on its own loopback
// port until it ends. The console polls the login's phase; a browser on
// another machine pastes the addresses it lands on instead.

const (
	// maxWebLogins bounds the logins running at once; a new one cancels the
	// oldest.
	maxWebLogins = 8
	// webLoginKeep is how long an ended login stays readable.
	webLoginKeep = 15 * time.Minute
	webLoginTTL  = 10 * time.Minute
)

type webLogin struct {
	id      string
	flow    *oauthlogin.Flow
	started time.Time

	mu        sync.Mutex
	accountID string
	added     bool
	usageOK   bool
	usageNote string
}

type webLogins struct {
	mu     sync.Mutex
	logins map[string]*webLogin
}

func newWebLogins() *webLogins { return &webLogins{logins: make(map[string]*webLogin)} }

// add tracks l, forgets logins older than webLoginKeep and cancels the oldest
// running ones beyond maxWebLogins.
func (w *webLogins) add(l *webLogin) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var running []*webLogin
	for id, old := range w.logins {
		if time.Since(old.started) > webLoginKeep {
			old.flow.Close()
			delete(w.logins, id)
			continue
		}
		if p := old.flow.Phase(); p != oauthlogin.PhaseDone && p != oauthlogin.PhaseFailed {
			running = append(running, old)
		}
	}
	for len(running) >= maxWebLogins {
		oldest := 0
		for i, r := range running {
			if r.started.Before(running[oldest].started) {
				oldest = i
			}
		}
		running[oldest].flow.Close()
		running = append(running[:oldest], running[oldest+1:]...)
	}
	w.logins[l.id] = l
}

func (w *webLogins) get(id string) *webLogin {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.logins[strings.TrimSpace(id)]
}

func randomOAuthHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// webLoginView is what the console shows of a login.
type webLoginView struct {
	LoginID      string              `json:"login_id"`
	Phase        oauthlogin.Phase    `json:"phase"`
	Provider     string              `json:"provider,omitempty"`
	URL          string              `json:"url"`
	CallbackPort int                 `json:"callback_port"`
	RedirectURI  string              `json:"redirect_uri,omitempty"`
	AuthorizeURL string              `json:"authorize_url,omitempty"`
	Error        string              `json:"error,omitempty"`
	ExpiresInSec int                 `json:"expires_in_sec"`
	Account      *auth.AccountStatus `json:"account,omitempty"`
	Added        bool                `json:"added,omitempty"`
	UsageOK      bool                `json:"usage_ok,omitempty"`
	UsageNote    string              `json:"usage_note,omitempty"`
}

func (s *Server) webLoginView(l *webLogin) webLoginView {
	v := webLoginView{LoginID: l.id, Phase: l.flow.Phase(), URL: l.flow.URL(), CallbackPort: l.flow.Port(), RedirectURI: l.flow.RedirectURI(), AuthorizeURL: l.flow.AuthorizeURL()}
	if l.flow.Enterprise() {
		v.Provider = "enterprise"
	} else {
		v.Provider = auth.ProviderSocial
	}
	if err := l.flow.Err(); err != nil {
		v.Error = err.Error()
	}
	if left := webLoginTTL - time.Since(l.started); left > 0 && v.Phase != oauthlogin.PhaseDone && v.Phase != oauthlogin.PhaseFailed {
		v.ExpiresInSec = int(left.Seconds())
	}
	l.mu.Lock()
	accountID := l.accountID
	v.Added, v.UsageOK, v.UsageNote = l.added, l.usageOK, l.usageNote
	l.mu.Unlock()
	if accountID != "" {
		for _, st := range s.store.Statuses() {
			if st.ID == accountID {
				st := st
				v.Account = &st
				break
			}
		}
	}
	return v
}

// handleAdminOAuthLogin starts a login (POST {"id","proxy_url"}) or reports
// one (GET ?login_id=).
func (s *Server) handleAdminOAuthLogin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		l := s.webLogins.get(r.URL.Query().Get("login_id"))
		if l == nil {
			writeOpenAIError(w, http.StatusNotFound, "oauth_login_not_found", "invalid_request_error", "This login has ended or was never started; start a new one.")
			return
		}
		writeJSON(w, http.StatusOK, s.webLoginView(l))
	case http.MethodPost:
		s.startWebLogin(w, r)
	default:
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET and POST are allowed.")
	}
}

func (s *Server) startWebLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID       string `json:"id"`
		ProxyURL string `json:"proxy_url"`
		Provider string `json:"provider"`
		Region   string `json:"region"`
	}
	if r.ContentLength != 0 {
		if err := decodeStrictJSON(r, 4096, &req); err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
			return
		}
	}
	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	if provider == "" {
		provider = auth.ProviderSocial
	}
	enterprise := provider == "enterprise" || provider == auth.ProviderGateway
	if !enterprise && provider != auth.ProviderSocial {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_provider", "invalid_request_error", "provider must be social or enterprise")
		return
	}
	region := strings.TrimSpace(req.Region)
	if enterprise {
		if region == "" {
			region = "us-east-1"
		}
		if err := netguard.Region(region); err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_region", "invalid_request_error", err.Error())
			return
		}
	}
	acctProxy := strings.TrimSpace(req.ProxyURL)
	if err := netproxy.Validate(acctProxy); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_proxy", "invalid_request_error", err.Error())
		return
	}
	effProxy := netproxy.Resolve(acctProxy, s.conf().ProxyURL)
	tr, err := netproxy.NewTransport(nil, effProxy)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_proxy", "invalid_request_error", err.Error())
		return
	}
	accountID := strings.TrimSpace(req.ID)
	if accountID == "" {
		if enterprise {
			accountID = "enterprise-" + randomOAuthHex(6)
		} else {
			accountID = "social-" + randomOAuthHex(6)
		}
	}
	login := &webLogin{id: randomOAuthHex(12), started: time.Now()}
	opts := oauthlogin.Options{
		HTTPClient: &http.Client{Transport: tr, Timeout: 30 * time.Second},
		Proxy:      effProxy,
		Timeout:    webLoginTTL,
		Enterprise: enterprise,
		Region:     region,
		Complete: func(ctx context.Context, res oauthlogin.Result) (string, error) {
			return s.storeWebLogin(ctx, login, res, accountID, acctProxy)
		},
	}
	if s.oauthBaseURL != "" {
		opts.OIDCBase = func(string) string { return s.oauthBaseURL }
	}
	if s.oauthTenantBase != "" {
		opts.TenantBase = func(string) string { return s.oauthTenantBase }
	}
	if login.flow, err = oauthlogin.Start(opts); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "oauth_login_failed", "api_error", err.Error())
		return
	}
	s.webLogins.add(login)
	log.Printf("[admin] web login started login=%s provider=%s region=%s proxy=%s", login.id, provider, region, netproxy.Redact(effProxy))
	writeJSON(w, http.StatusOK, s.webLoginView(login))
}

// storeWebLogin saves a signed-in account, reloads the pool and probes its
// quota. It returns the label the browser's final page shows.
func (s *Server) storeWebLogin(ctx context.Context, l *webLogin, res oauthlogin.Result, accountID, proxyURL string) (string, error) {
	added, updated, err := auth.UpsertAccounts(s.conf().AccountsDir, []auth.Account{res.Account(accountID, proxyURL, time.Now())})
	if err != nil {
		return "", fmt.Errorf("save the account: %w", err)
	}
	if _, err := s.ReloadAccounts(); err != nil {
		return "", fmt.Errorf("saved the account, but reloading the pool failed: %w", err)
	}
	stored := ""
	if len(added) > 0 {
		stored = added[0]
	} else if len(updated) > 0 {
		stored = updated[0]
	}
	acct, _ := s.store.GetAccount(stored)
	usageOK, usageNote := false, ""
	uctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	if raw, err := s.manager.FetchUsage(uctx, acct); err != nil {
		usageNote = err.Error()
	} else if q := quick.ParseQuota(raw); q != nil {
		s.store.UpdateQuota(stored, q)
		usageOK = true
	}
	cancel()
	if acct.Email == "" {
		ictx, cancel := context.WithTimeout(ctx, 6*time.Second)
		_ = s.manager.FetchIdentity(ictx, acct)
		cancel()
	}
	l.mu.Lock()
	l.accountID, l.added, l.usageOK, l.usageNote = stored, len(added) > 0, usageOK, usageNote
	l.mu.Unlock()
	log.Printf("[admin] web login stored account=%s added=%v usage_ok=%v usage_note=%q", stored, len(added) > 0, usageOK, usageNote)
	if acct, ok := s.store.GetAccount(stored); ok && acct.Email != "" {
		return acct.Email, nil
	}
	return stored, nil
}

// handleAdminOAuthPaste runs the step of an address a browser on another
// machine landed on ({"login_id","url"}).
func (s *Server) handleAdminOAuthPaste(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		LoginID string `json:"login_id"`
		URL     string `json:"url"`
	}
	if err := decodeStrictJSON(r, 16384, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	l := s.webLogins.get(req.LoginID)
	if l == nil {
		writeOpenAIError(w, http.StatusNotFound, "oauth_login_not_found", "invalid_request_error", "This login has ended or was never started; start a new one.")
		return
	}
	if _, err := l.flow.Paste(req.URL); err != nil {
		code := "oauth_login_failed"
		if oauthlogin.IsRejected(err) {
			code = "oauth_paste_rejected"
		}
		writeOpenAIError(w, http.StatusBadRequest, code, "invalid_request_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.webLoginView(l))
}

// handleAdminOAuthCancel ends a login ({"login_id"}).
func (s *Server) handleAdminOAuthCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		LoginID string `json:"login_id"`
	}
	if err := decodeStrictJSON(r, 4096, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	l := s.webLogins.get(req.LoginID)
	if l == nil {
		writeOpenAIError(w, http.StatusNotFound, "oauth_login_not_found", "invalid_request_error", "This login has ended or was never started.")
		return
	}
	l.flow.Close()
	writeJSON(w, http.StatusOK, s.webLoginView(l))
}

// handleAdminAccountImport stores pasted JSON and uploaded files, each a
// single account, an array or the {"accounts":[...]} envelope, so a whole
// old accounts.json or another tool's per-account files import at once.
func (s *Server) handleAdminAccountImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		Payload json.RawMessage `json:"payload"`
		Files   []struct {
			Name    string          `json:"name"`
			Payload json.RawMessage `json:"payload"`
		} `json:"files"`
		ProxyURL string `json:"proxy_url"`
	}
	if err := decodeStrictJSON(r, 8<<20, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	overrideProxy := strings.TrimSpace(req.ProxyURL)
	if err := netproxy.Validate(overrideProxy); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_proxy", "invalid_request_error", err.Error())
		return
	}
	type source struct {
		label   string
		payload json.RawMessage
	}
	var sources []source
	if len(bytes.TrimSpace(req.Payload)) > 0 && string(bytes.TrimSpace(req.Payload)) != "null" {
		sources = append(sources, source{"pasted JSON", req.Payload})
	}
	for _, f := range req.Files {
		sources = append(sources, source{f.Name, f.Payload})
	}
	if len(sources) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "empty_accounts", "invalid_request_error", "Paste account JSON or choose files to import.")
		return
	}
	var incoming []auth.Account
	for _, src := range sources {
		parsed, err := auth.ParseAccountsJSONBytes(src.payload)
		if err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_accounts_json", "invalid_request_error", fmt.Sprintf("%s: %v", src.label, err))
			return
		}
		for _, p := range parsed {
			a := *p
			name := src.label + ": account " + a.Label()
			if a.AccessToken == "" && a.RefreshToken == "" {
				writeOpenAIError(w, http.StatusBadRequest, "missing_tokens", "invalid_request_error", name+" is missing access_token and refresh_token.")
				return
			}
			if err := guardAccountEndpoints(&a); err != nil {
				writeOpenAIError(w, http.StatusBadRequest, "invalid_account_endpoint", "invalid_request_error", fmt.Sprintf("%s: %v.", name, err))
				return
			}
			if overrideProxy != "" {
				a.ProxyURL = overrideProxy
			}
			incoming = append(incoming, a)
		}
	}
	if len(incoming) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "empty_accounts", "invalid_request_error", "The JSON contains no accounts.")
		return
	}
	added, updated, err := auth.UpsertAccounts(s.conf().AccountsDir, incoming)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "import_failed", "invalid_request_error", err.Error())
		return
	}
	if _, err := s.ReloadAccounts(); err != nil {
		writeOpenAIError(w, http.StatusInternalServerError, "reload_failed", "api_error", fmt.Sprintf("Saved accounts but reload failed: %v", err))
		return
	}
	// Best-effort identity backfill for stored accounts missing email (bounded to first 5).
	probed := 0
	for _, id := range append(append([]string(nil), added...), updated...) {
		if probed >= 5 {
			break
		}
		liveAcct, ok := s.store.GetAccount(id)
		if !ok || liveAcct.Disabled || liveAcct.Email != "" {
			continue
		}
		probed++
		idCtx, idCancel := context.WithTimeout(r.Context(), 4*time.Second)
		_ = s.manager.FetchIdentity(idCtx, liveAcct)
		idCancel()
	}
	log.Printf("[admin] imported %d account(s) via web ui added=%v updated=%v", len(incoming), added, updated)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"added":    added,
		"updated":  updated,
		"accounts": s.store.Statuses(),
	})
}

// guardAccountEndpoints canonicalizes an imported account's endpoints and rejects any that
// are not official: tokens are sent to tenant_url and region selects the sso-oidc host.
func guardAccountEndpoints(a *auth.Account) error {
	if a.IsGateway() {
		tenant, err := netguard.EnterpriseTenantURL(a.TenantURL)
		if err != nil {
			return err
		}
		a.TenantURL = tenant
		if a.AuthEndpoint == "" {
			return fmt.Errorf("gateway account %s is missing auth_endpoint", a.Label())
		}
		if a.AuthEndpoint, err = netguard.EnterpriseEndpoint("auth_endpoint", a.AuthEndpoint, "/oauth2/authorize"); err != nil {
			return err
		}
		if a.TokenEndpoint == "" {
			return fmt.Errorf("gateway account %s is missing token_endpoint", a.Label())
		}
		if a.TokenEndpoint, err = netguard.EnterpriseEndpoint("token_endpoint", a.TokenEndpoint, "/oauth2/token"); err != nil {
			return err
		}
		if a.Region != "" {
			return netguard.Region(a.Region)
		}
		return nil
	}
	tenant, err := netguard.TenantURL(a.TenantURL)
	if err != nil {
		return err
	}
	a.TenantURL = tenant
	if a.IssuerURL != "" {
		if a.IssuerURL, err = netguard.IssuerURL(a.IssuerURL); err != nil {
			return err
		}
	}
	if a.Region != "" {
		return netguard.Region(a.Region)
	}
	return nil
}

func (s *Server) handleAdminAccountToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		ID       string `json:"id"`
		Disabled bool   `json:"disabled"`
	}
	if err := decodeStrictJSON(r, 4096, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if req.ID == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", "Account `id` is required.")
		return
	}
	changed, st, err := s.store.SetAccountDisabled(req.ID, req.Disabled)
	if err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "not found") {
			code = http.StatusNotFound
		}
		writeOpenAIError(w, code, "toggle_failed", "invalid_request_error", err.Error())
		return
	}
	if changed && req.Disabled {
		s.manager.InvalidateConn(req.ID)
	}
	if changed && !req.Disabled {
		s.queueCloudSkills(req.ID)
	}
	log.Printf("[admin] set account=%s disabled=%v", req.ID, req.Disabled)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"changed": changed,
		"account": st,
	})
}

func (s *Server) handleAdminAccountDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := decodeStrictJSON(r, 4096, &req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	req.ID = strings.TrimSpace(req.ID)
	if req.ID == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", "Account `id` is required.")
		return
	}
	if _, err := s.store.DeleteAccount(req.ID); err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "not found") {
			code = http.StatusNotFound
		}
		writeOpenAIError(w, code, "delete_failed", "invalid_request_error", err.Error())
		return
	}
	s.manager.InvalidateConn(req.ID)
	log.Printf("[admin] deleted account=%s", req.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"deleted": req.ID,
	})
}

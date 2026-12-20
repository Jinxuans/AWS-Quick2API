package oauthlogin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"quick2api/internal/clientversion"
	"quick2api/internal/netguard"
	"quick2api/internal/netproxy"
)

// EnterpriseCallbackPort is the fixed loopback port the official desktop
// enterprise OAuth client has registered as its redirect URI
// (http://localhost:18080). The AIDP authorize endpoint rejects other ports.
const EnterpriseCallbackPort = 18080

// enterpriseDiscovery is what the quickwork-enterprise-login sign-in callback
// hands to the loopback listener.
type enterpriseDiscovery struct {
	clientID      string
	tenant        string
	authEndpoint  string
	tokenEndpoint string
	account       string
	namespace     string
	region        string
}

// enterpriseDiscoveryURL is the enterprise sign-in entry point:
// https://<region>.quicksight.aws.amazon.com/sn/start/app-integrations/quickwork-enterprise-login?qwSurface=desktop:<nonce>:<port>:<version>
func enterpriseDiscoveryURL(region, nonce string, port int) string {
	q := url.Values{}
	q.Set("qwSurface", fmt.Sprintf("desktop:%s:%d:%s", nonce, port, clientversion.Version))
	return fmt.Sprintf("https://%s.quicksight.aws.amazon.com/sn/start/app-integrations/quickwork-enterprise-login?%s", region, q.Encode())
}

// parseEnterpriseDiscovery reads the enterprise sign-in callback:
//
//	nonce=<nonce>&clientId=<id>&tenantUrl=<origin>
//	&authEndpoint=<origin>/oauth2/authorize
//	&tokenEndpoint=<origin>/oauth2/token
//	&account=<aws account>&namespace=default&region=<aws region>
func parseEnterpriseDiscovery(q url.Values, allowCustom bool, wantRegion string) (enterpriseDiscovery, error) {
	first := func(keys ...string) string {
		for _, k := range keys {
			if v := strings.TrimSpace(q.Get(k)); v != "" {
				return v
			}
		}
		return ""
	}
	var ed enterpriseDiscovery
	ed.clientID = first("clientId", "client_id")
	if ed.clientID == "" {
		return ed, errors.New("the enterprise sign-in callback carries no clientId; sign in again")
	}
	tenantRaw := first("tenantUrl", "tenant_url")
	if tenantRaw == "" {
		return ed, errors.New("the enterprise sign-in callback carries no tenantUrl; sign in again")
	}
	authRaw := first("authEndpoint", "auth_endpoint")
	if authRaw == "" {
		return ed, errors.New("the enterprise sign-in callback carries no authEndpoint; sign in again")
	}
	tokenRaw := first("tokenEndpoint", "token_endpoint")
	if tokenRaw == "" {
		return ed, errors.New("the enterprise sign-in callback carries no tokenEndpoint; sign in again")
	}
	ed.account = first("account", "awsAccountId", "aws_account_id")
	if ed.account == "" {
		return ed, errors.New("the enterprise sign-in callback carries no account; sign in again")
	}
	ed.namespace = first("namespace")
	if ed.namespace == "" {
		ed.namespace = "default"
	}
	ed.region = first("region", "idcRegion", "idc_region")

	var err error
	if allowCustom {
		if ed.tenant, err = customEnterpriseEndpoint("tenantUrl", tenantRaw, "", true); err != nil {
			return ed, err
		}
		if ed.authEndpoint, err = customEnterpriseEndpoint("authEndpoint", authRaw, "/oauth2/authorize", false); err != nil {
			return ed, err
		}
		if ed.tokenEndpoint, err = customEnterpriseEndpoint("tokenEndpoint", tokenRaw, "/oauth2/token", false); err != nil {
			return ed, err
		}
	} else {
		if ed.tenant, err = netguard.EnterpriseTenantURL(strings.TrimRight(tenantRaw, "/")); err != nil {
			return ed, err
		}
		if ed.authEndpoint, err = netguard.EnterpriseEndpoint("authEndpoint", authRaw, "/oauth2/authorize"); err != nil {
			return ed, err
		}
		if ed.tokenEndpoint, err = netguard.EnterpriseEndpoint("tokenEndpoint", tokenRaw, "/oauth2/token"); err != nil {
			return ed, err
		}
	}
	if ed.region == "" {
		ed.region = regionFromTenant(ed.tenant)
	}
	if ed.region == "" {
		ed.region = wantRegion
	}
	if ed.region == "" {
		ed.region = "us-east-1"
	}
	if err := netguard.Region(ed.region); err != nil {
		return ed, err
	}
	if wantRegion != "" && !strings.EqualFold(ed.region, wantRegion) {
		return ed, fmt.Errorf("the enterprise sign-in belongs to region %q, not %q; start a new login in %q", ed.region, wantRegion, ed.region)
	}
	return ed, nil
}

// customEnterpriseEndpoint canonicalizes an endpoint for tests only
// (AllowCustomEndpoints): http or https, any host, optional port, nothing
// beyond the required path.
func customEnterpriseEndpoint(field, raw, wantPath string, originOnly bool) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || strings.Contains(raw, "#") {
		return "", fmt.Errorf("%s is not a valid URL", field)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("%s must use http:// or https://", field)
	}
	path := strings.TrimRight(u.EscapedPath(), "/")
	if originOnly {
		if path != "" {
			return "", fmt.Errorf("%s must be a bare origin without a path, got %q", field, path)
		}
		return u.Scheme + "://" + u.Host, nil
	}
	if path != wantPath {
		return "", fmt.Errorf("%s path %q is not %q", field, path, wantPath)
	}
	return u.Scheme + "://" + u.Host + wantPath, nil
}

// enterpriseAuthorizeURL is the enterprise AIDP authorization request. It
// carries resource=<tenantUrl> and no scope; the AIDP token endpoint issues
// its default offline_access scope.
func enterpriseAuthorizeURL(authEndpoint, clientID, redirectURI, state, challenge, resource string) string {
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("resource", resource)
	return strings.TrimRight(authEndpoint, "/") + "?" + q.Encode()
}

type enterpriseTokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	TokenType        string `json:"token_type"`
	ExpiresIn        int64  `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// exchangeEnterpriseCode trades the AIDP authorization code and PKCE verifier
// for tokens at the enterprise token endpoint (form-encoded OAuth 2.0).
func exchangeEnterpriseCode(ctx context.Context, hc *http.Client, tokenEndpoint, clientID, redirectURI, code, verifier, resource, proxyURL string) (Tokens, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", clientID)
	form.Set("code_verifier", verifier)
	form.Set("resource", resource)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return Tokens{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "AmazonQuickDesktop/"+clientversion.Version)
	resp, err := hc.Do(req)
	if err != nil {
		return Tokens{}, fmt.Errorf("enterprise token exchange: %w", netproxy.SanitizeError(err, proxyURL))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Tokens{}, err
	}
	var parsed enterpriseTokenResponse
	_ = json.Unmarshal(raw, &parsed)
	if resp.StatusCode != http.StatusOK {
		msg := parsed.ErrorDescription
		if msg == "" {
			msg = parsed.Error
		}
		if msg == "" {
			msg = strings.TrimSpace(string(raw))
			if len(msg) > 300 {
				msg = msg[:300] + "…"
			}
		}
		return Tokens{}, fmt.Errorf("enterprise token exchange: HTTP %d: %s", resp.StatusCode, msg)
	}
	if parsed.AccessToken == "" {
		return Tokens{}, errors.New("enterprise token exchange returned no access_token")
	}
	if parsed.ExpiresIn <= 0 {
		parsed.ExpiresIn = 3600
	}
	return Tokens{
		AccessToken:  parsed.AccessToken,
		RefreshToken: parsed.RefreshToken,
		TokenType:    parsed.TokenType,
		ExpiresIn:    parsed.ExpiresIn,
	}, nil
}

// enterpriseUserInfo is the identity an enterprise account's
// GET /identityservice/users/currentUser reports.
type enterpriseUserInfo struct {
	Email        string
	DisplayName  string
	AWSAccountID string
	AccountName  string
	UserARN      string
	Edition      string
}

// fetchEnterpriseUserInfo reads the signed-in enterprise user's identity. The
// email lets a re-login update the stored account instead of adding a second
// one; the currentUser response capitalizes its top-level keys.
func fetchEnterpriseUserInfo(ctx context.Context, hc *http.Client, tenantBase, accessToken, proxyURL string) (enterpriseUserInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(tenantBase, "/")+"/identityservice/users/currentUser", nil)
	if err != nil {
		return enterpriseUserInfo{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("User-Agent", "AmazonQuickDesktop/"+clientversion.Version)
	resp, err := hc.Do(req)
	if err != nil {
		return enterpriseUserInfo{}, fmt.Errorf("enterprise user-info: %w", netproxy.SanitizeError(err, proxyURL))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return enterpriseUserInfo{}, err
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 300 {
			msg = msg[:300] + "…"
		}
		return enterpriseUserInfo{}, fmt.Errorf("enterprise user-info: HTTP %d: %s", resp.StatusCode, msg)
	}
	var parsed struct {
		AccountName  string `json:"AccountName"`
		AwsAccountID string `json:"AwsAccountId"`
		Edition      string `json:"Edition"`
		User         struct {
			Arn         string `json:"Arn"`
			Email       string `json:"Email"`
			UserName    string `json:"UserName"`
			DisplayName string `json:"displayName"`
			FirstName   string `json:"firstName"`
			LastName    string `json:"lastName"`
		} `json:"User"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return enterpriseUserInfo{}, fmt.Errorf("enterprise user-info returned invalid JSON: %w", err)
	}
	clean := func(v string) string { return strings.Join(strings.Fields(v), " ") }
	out := enterpriseUserInfo{
		Email:        clean(parsed.User.Email),
		DisplayName:  clean(parsed.User.DisplayName),
		AWSAccountID: clean(parsed.AwsAccountID),
		AccountName:  clean(parsed.AccountName),
		UserARN:      clean(parsed.User.Arn),
		Edition:      clean(parsed.Edition),
	}
	if out.DisplayName == "" {
		out.DisplayName = clean(clean(parsed.User.FirstName) + " " + clean(parsed.User.LastName))
	}
	if out.DisplayName == "" {
		out.DisplayName = clean(parsed.User.UserName)
	}
	return out, nil
}

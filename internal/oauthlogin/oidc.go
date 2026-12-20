// Package oauthlogin signs an Amazon Quick account in the way Amazon Quick
// Desktop does, from one link: quick.aws.com resolves the account and hands
// its tenant, Identity Center issuer and region to a loopback listener, which
// registers an OIDC client and sends the browser on to the AWS consent page.
package oauthlogin

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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

const (
	// DefaultScope is the production OIDC scope Amazon Quick DataPlane APIs require.
	DefaultScope = "quicksight:read_write"
	// clientName matches the official Amazon Quick Desktop client registration.
	clientName = "AmazonQuick-Desktop"
	// discoveryBase is Amazon Quick's sign-in entry point for every account.
	discoveryBase = "https://quick.aws.com/sn"
)

// discoveryURL is the sign-in link: qwSurface=desktop:<nonce>:<port>:<version>
// makes quick.aws.com redirect to localhost:<port>/callback once it knows the
// account. The version is the one the gateway reports everywhere
// (internal/clientversion).
func discoveryURL(nonce string, port int) string {
	q := url.Values{}
	q.Set("qwSurface", fmt.Sprintf("desktop:%s:%d:%s", nonce, port, clientversion.Version))
	return discoveryBase + "?" + q.Encode()
}

func oidcBase(region string) string {
	return fmt.Sprintf("https://oidc.%s.amazonaws.com", region)
}

// Registration is an AWS sso-oidc public client.
type Registration struct {
	ClientID              string `json:"clientId"`
	ClientSecret          string `json:"clientSecret"`
	ClientSecretExpiresAt int64  `json:"clientSecretExpiresAt"`
}

// Tokens is the AWS sso-oidc authorization_code exchange response.
type Tokens struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	TokenType    string `json:"tokenType"`
	ExpiresIn    int64  `json:"expiresIn"`
}

// registerClient registers a public loopback PKCE client for issuerURL.
func registerClient(ctx context.Context, hc *http.Client, base, issuerURL, redirectURI string, scopes []string, proxyURL string) (Registration, error) {
	var out Registration
	err := postJSON(ctx, hc, strings.TrimRight(base, "/")+"/client/register", map[string]any{
		"clientName":   clientName,
		"clientType":   "public",
		"issuerUrl":    issuerURL,
		"grantTypes":   []string{"authorization_code", "refresh_token"},
		"redirectUris": []string{redirectURI},
		"scopes":       scopes,
	}, "", proxyURL, &out)
	if err != nil {
		return Registration{}, fmt.Errorf("oidc client/register: %w", err)
	}
	if out.ClientID == "" || out.ClientSecret == "" {
		return Registration{}, errors.New("oidc client/register returned incomplete credentials")
	}
	return out, nil
}

// authorizeURL is the AWS consent page, with PKCE S256 and the parameters the
// desktop app sends.
func authorizeURL(base, clientID, redirectURI string, scopes []string, state, challenge string) string {
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", strings.Join(scopes, " "))
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	return strings.TrimRight(base, "/") + "/authorize?" + q.Encode()
}

// exchangeCode trades an authorization code and PKCE verifier for tokens.
func exchangeCode(ctx context.Context, hc *http.Client, base string, reg Registration, redirectURI, code, verifier, proxyURL string) (Tokens, error) {
	var out Tokens
	err := postJSON(ctx, hc, strings.TrimRight(base, "/")+"/token", map[string]any{
		"clientId":     reg.ClientID,
		"clientSecret": reg.ClientSecret,
		"grantType":    "authorization_code",
		"code":         code,
		"codeVerifier": verifier,
		"redirectUri":  redirectURI,
	}, "", proxyURL, &out)
	if err != nil {
		return Tokens{}, fmt.Errorf("oidc token exchange: %w", err)
	}
	if out.AccessToken == "" {
		return Tokens{}, errors.New("oidc token exchange returned no accessToken")
	}
	return out, nil
}

// userInfo is the identity Quick reports for an access token.
type userInfo struct {
	Email        string
	DisplayName  string
	AWSAccountID string
}

// fetchUserInfo reads the account's identity from its tenant. The email lets
// a re-login update the stored account instead of adding a second one.
func fetchUserInfo(ctx context.Context, hc *http.Client, tenantBase, accessToken, proxyURL string) (userInfo, error) {
	var raw map[string]any
	if err := postJSON(ctx, hc, strings.TrimRight(tenantBase, "/")+"/integration/quick-work/user-info", map[string]any{}, accessToken, proxyURL, &raw); err != nil {
		return userInfo{}, fmt.Errorf("user-info: %w", err)
	}
	if nested, ok := raw["userInfo"].(map[string]any); ok {
		raw = nested
	}
	pick := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := raw[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.Join(strings.Fields(v), " ")
			}
		}
		return ""
	}
	out := userInfo{
		Email:        pick("email", "emailAddress"),
		DisplayName:  pick("displayName", "display_name"),
		AWSAccountID: pick("awsAccountId", "aws_account_id", "accountId"),
	}
	if out.DisplayName == "" {
		out.DisplayName = strings.TrimSpace(pick("firstName", "first_name") + " " + pick("lastName", "last_name"))
	}
	return out, nil
}

// postJSON posts body and decodes a 200 JSON response into out. An upstream
// error body is quoted, bounded, so a failure says why.
func postJSON(ctx context.Context, hc *http.Client, endpoint string, body any, bearer, proxyURL string, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return netproxy.SanitizeError(err, proxyURL)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 300 {
			msg = msg[:300] + "…"
		}
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("invalid JSON response: %w", err)
	}
	return nil
}

// pkce returns an RFC 7636 verifier and its S256 challenge.
func pkce() (verifier, challenge string) {
	var raw [32]byte
	_, _ = rand.Read(raw[:])
	verifier = base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// randomURLSafe returns n random bytes base64url-encoded, the 43-character
// shape the enterprise desktop client uses for its nonce and state.
func randomURLSafe(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// regionFromTenant is the AWS region in a DataPlane host such as
// <cell>.dp.appintegrations.<region>.prod.plato.ai.aws.dev, or "".
func regionFromTenant(tenantURL string) string {
	u, err := url.Parse(tenantURL)
	if err != nil {
		return ""
	}
	for _, label := range strings.Split(strings.ToLower(u.Hostname()), ".") {
		if netguard.Region(label) == nil {
			return label
		}
	}
	return ""
}

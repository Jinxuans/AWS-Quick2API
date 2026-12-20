package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"quick2api/internal/netproxy"
)

// gatewayTokenResponse is the enterprise gateway token endpoint's answer. It
// is form-encoded OAuth 2.0 (snake_case), unlike AWS sso-oidc's JSON.
type gatewayTokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	TokenType        string `json:"token_type"`
	ExpiresIn        int64  `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
	Message          string `json:"message"`
}

// doGatewayRefresh renews an enterprise gateway account's access token with
// the refresh token grant against its own token endpoint:
//
//	POST <token_endpoint>
//	Content-Type: application/x-www-form-urlencoded
//	grant_type=refresh_token&refresh_token=…&client_id=…&resource=<tenant_url>
func (s *Store) doGatewayRefresh(ctx context.Context, acct Account, proxyURL string, client *http.Client) (Account, error) {
	if strings.TrimSpace(acct.TokenEndpoint) == "" {
		return Account{}, errors.New("gateway account has no token_endpoint")
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", acct.RefreshToken)
	form.Set("client_id", acct.ClientID)
	if acct.ClientSecret != "" {
		form.Set("client_secret", acct.ClientSecret)
	}
	if acct.TenantURL != "" {
		form.Set("resource", acct.TenantURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, acct.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return Account{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return Account{}, netproxy.SanitizeError(err, proxyURL)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Account{}, err
	}
	var parsed gatewayTokenResponse
	_ = json.Unmarshal(raw, &parsed)

	if resp.StatusCode != http.StatusOK {
		msg := parsed.ErrorDescription
		if msg == "" {
			msg = parsed.Message
		}
		if msg == "" {
			msg = parsed.Error
		}
		if msg == "" {
			msg = fmt.Sprintf("http %d", resp.StatusCode)
		}
		return Account{}, &RefreshError{Status: resp.StatusCode, Code: parsed.Error, Msg: msg, Body: sanitizeRefreshBody(raw)}
	}
	if parsed.AccessToken == "" {
		return Account{}, errors.New("gateway token endpoint returned empty access_token")
	}
	expiresIn := parsed.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	out := acct
	out.AccessToken = parsed.AccessToken
	out.AccessTokenExpiry = float64(time.Now().Unix() + expiresIn)
	if parsed.RefreshToken != "" {
		out.RefreshToken = parsed.RefreshToken
	}
	return out, nil
}

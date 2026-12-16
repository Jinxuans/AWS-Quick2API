package auth

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// kukOAuth is an OAuth credential as kuk-888/aws-quick2api keeps it: the
// fields of its flat import rows and, base64url-encoded behind "oauth:", of
// its exported apiKey. kuk writes expiresAt as epoch milliseconds; tools
// producing the same rows write an RFC 3339 time there and the milliseconds
// in expiresAtMs.
type kukOAuth struct {
	Region       string          `json:"region"`
	IssuerURL    string          `json:"issuerUrl"`
	WSHost       string          `json:"wsHost"`
	ClientID     string          `json:"clientId"`
	ClientSecret string          `json:"clientSecret"`
	RefreshToken string          `json:"refreshToken"`
	AccessToken  string          `json:"accessToken"`
	ExpiresAt    json.RawMessage `json:"expiresAt"`
	ExpiresAtMs  float64         `json:"expiresAtMs"`
	AccountID    string          `json:"accountId"`
	Email        string          `json:"email"`
	Name         string          `json:"name"`
}

// kukCredential is one entry of kuk's export or import JSON. An apiKey, when
// present, replaces the entry's own credential fields, as it does in kuk.
type kukCredential struct {
	kukOAuth
	APIKey    string `json:"apiKey"`
	Enabled   *bool  `json:"enabled"`
	Label     string `json:"label"`
	Group     string `json:"group"`
	ProxyURL  string `json:"proxyUrl"`
	UserEmail string `json:"userEmail"`
}

const kukOAuthKeyPrefix = "oauth:"

// decodeAccountEntry decodes one account object written by this gateway or
// by kuk-888/aws-quick2api; JSON null decodes to nil. Only an object without
// tenant_url is tried as kuk's, so this gateway's accounts decode once.
func decodeAccountEntry(raw json.RawMessage) (*Account, error) {
	var a *Account
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	if a == nil || a.TenantURL != "" {
		return a, nil
	}
	var k kukCredential
	if err := json.Unmarshal(raw, &k); err != nil {
		return nil, err
	}
	if k.WSHost == "" && k.APIKey == "" {
		return a, nil
	}
	return k.account()
}

// account converts k: wsHost becomes tenant_url, accountId aws_account_id,
// name display_name, group a tag, label the note, enabled=false disabled.
// kuk's chatAgentId names an agent of kuk's and is dropped.
func (k kukCredential) account() (*Account, error) {
	o := k.kukOAuth
	if key := strings.TrimSpace(k.APIKey); key != "" {
		if !strings.HasPrefix(key, kukOAuthKeyPrefix) {
			return nil, errors.New(`apiKey is not an OAuth credential ("oauth:..."); only OAuth accounts can be imported`)
		}
		blob, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(key[len(kukOAuthKeyPrefix):], "="))
		if err != nil {
			return nil, fmt.Errorf("apiKey: %w", err)
		}
		o = kukOAuth{}
		if err := json.Unmarshal(blob, &o); err != nil {
			return nil, fmt.Errorf("apiKey: %w", err)
		}
	}
	tenant := strings.TrimSpace(o.WSHost)
	if tenant == "" {
		return nil, errors.New("missing wsHost")
	}
	if !strings.Contains(tenant, "://") {
		tenant = "https://" + tenant
	}
	expiryMs, err := o.expiryMillis()
	if err != nil {
		return nil, err
	}
	email := strings.TrimSpace(o.Email)
	if email == "" {
		email = strings.TrimSpace(k.Email)
	}
	if email == "" {
		email = strings.TrimSpace(k.UserEmail)
	}
	tags, err := NormalizeTags([]string{k.Group})
	if err != nil {
		return nil, fmt.Errorf("group: %w", err)
	}
	note := strings.TrimSpace(k.Label)
	if utf8.RuneCountInString(note) > MaxAccountNoteLen {
		return nil, fmt.Errorf("label: at most %d characters", MaxAccountNoteLen)
	}
	return &Account{
		Email:             email,
		DisplayName:       strings.TrimSpace(o.Name),
		Disabled:          k.Enabled != nil && !*k.Enabled,
		ProxyURL:          strings.TrimSpace(k.ProxyURL),
		TenantURL:         tenant,
		IssuerURL:         strings.TrimSpace(o.IssuerURL),
		Region:            strings.TrimSpace(o.Region),
		ClientID:          strings.TrimSpace(o.ClientID),
		ClientSecret:      strings.TrimSpace(o.ClientSecret),
		AccessToken:       strings.TrimSpace(o.AccessToken),
		AccessTokenExpiry: expiryMs / 1000,
		RefreshToken:      strings.TrimSpace(o.RefreshToken),
		AWSAccountID:      strings.TrimSpace(o.AccountID),
		Tags:              tags,
		Note:              note,
	}, nil
}

// expiryMillis is the access token's expiry in epoch milliseconds:
// expiresAtMs, else expiresAt as milliseconds or an RFC 3339 time; 0 when
// neither is set.
func (o kukOAuth) expiryMillis() (float64, error) {
	if o.ExpiresAtMs > 0 {
		return o.ExpiresAtMs, nil
	}
	raw := bytes.TrimSpace(o.ExpiresAt)
	if len(raw) == 0 || string(raw) == "null" {
		return 0, nil
	}
	var ms float64
	if json.Unmarshal(raw, &ms) == nil {
		return ms, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return 0, fmt.Errorf("expiresAt: %w", err)
	}
	if s = strings.TrimSpace(s); s == "" {
		return 0, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return 0, fmt.Errorf("expiresAt: %w", err)
	}
	return float64(t.UnixMilli()), nil
}

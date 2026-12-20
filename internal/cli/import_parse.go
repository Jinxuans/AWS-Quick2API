package cli

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf16"

	"quick2api/internal/auth"
	"quick2api/internal/netguard"
)

var credChunkSuffixRe = regexp.MustCompile(`_chunk_\d+$`)

type chunkedCredMeta struct {
	Chunks int    `json:"__chunks__"`
	SHA256 string `json:"__sha__"`
}

func decodeCredentialBlobText(blob []byte) string {
	if len(blob) >= 2 && len(blob)%2 == 0 && blob[1] == 0 {
		u16 := make([]uint16, len(blob)/2)
		for i := range u16 {
			u16[i] = binary.LittleEndian.Uint16(blob[i*2 : i*2+2])
		}
		return strings.TrimRight(string(utf16.Decode(u16)), "\x00")
	}
	return strings.TrimRight(string(blob), "\x00")
}

// reassembleDesktopCredentials decodes both single-blob and Amazon Quick Desktop's chunked
// Windows Credential Manager entries ({"__chunks__": N, "__sha__": "..."} + _chunk_0..N-1).
func reassembleDesktopCredentials(rawCreds map[string][]byte, proxyURL string) []auth.Account {
	decoded := make(map[string]string, len(rawCreds))
	targets := make([]string, 0, len(rawCreds))
	for target, blob := range rawCreds {
		decoded[target] = decodeCredentialBlobText(blob)
		if !credChunkSuffixRe.MatchString(target) {
			targets = append(targets, target)
		}
	}
	sort.Strings(targets)

	var out []auth.Account
	for _, target := range targets {
		// The desktop app also stores a session snapshot of each profile under
		// session@<target>; importing it would duplicate the account.
		if strings.HasPrefix(target, "session@") {
			continue
		}
		txt := strings.TrimSpace(decoded[target])
		if !strings.HasPrefix(txt, "{") {
			continue
		}

		// Handle chunked manifest: {"__chunks__": N, "__sha__": "<sha256>"}
		var meta chunkedCredMeta
		if err := json.Unmarshal([]byte(txt), &meta); err == nil && meta.Chunks > 0 {
			var sb strings.Builder
			complete := true
			for i := 0; i < meta.Chunks; i++ {
				part, ok := decoded[fmt.Sprintf("%s_chunk_%d", target, i)]
				if !ok {
					complete = false
					break
				}
				sb.WriteString(part)
			}
			if !complete {
				continue
			}
			joined := sb.String()
			if meta.SHA256 != "" {
				sum := sha256.Sum256([]byte(joined))
				if !strings.EqualFold(hex.EncodeToString(sum[:]), meta.SHA256) {
					continue
				}
			}
			txt = strings.TrimSpace(joined)
		}

		if acct, ok := parseDesktopAccountJSON(target, txt, proxyURL); ok {
			out = append(out, acct)
		}
	}
	return out
}

// desktopGatewayBlob is the official Amazon Quick Desktop credential blob for
// an enterprise SSO profile. It stores the tenant and identity endpoints
// under region_urls instead of top-level account fields.
type desktopGatewayBlob struct {
	RefreshToken       string  `json:"refresh_token"`
	RefreshTokenExpiry float64 `json:"refresh_token_expiry"`
	AccessToken        string  `json:"access_token"`
	AccessTokenExpiry  float64 `json:"access_token_expiry"`
	ClientID           string  `json:"client_id"`
	Namespace          string  `json:"namespace"`
	Account            string  `json:"account"`
	Region             string  `json:"region"`
	RegionURLs         map[string]struct {
		TenantURL     string `json:"tenant_url"`
		AuthEndpoint  string `json:"auth_endpoint"`
		TokenEndpoint string `json:"token_endpoint"`
	} `json:"region_urls"`
	DisplayName  string `json:"display_name"`
	Email        string `json:"email"`
	Role         string `json:"role"`
	UserARN      string `json:"user_arn"`
	AccountName  string `json:"account_name"`
	AWSAccountID string `json:"aws_account_id"`
}

// parseDesktopGatewayBlob converts the official desktop enterprise credential
// blob into an auth.Account, returning false when the JSON is not that shape.
func parseDesktopGatewayBlob(txt string) (auth.Account, bool) {
	var blob desktopGatewayBlob
	if err := json.Unmarshal([]byte(txt), &blob); err != nil {
		return auth.Account{}, false
	}
	if len(blob.RegionURLs) == 0 || blob.AccessToken == "" {
		return auth.Account{}, false
	}
	region := strings.TrimSpace(blob.Region)
	entry, ok := blob.RegionURLs[region]
	if !ok {
		// Prefer us-east-1, then the first key in sorted order, so the choice
		// is deterministic when the blob has more than one region.
		keys := make([]string, 0, len(blob.RegionURLs))
		for key := range blob.RegionURLs {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		if _, hasEast := blob.RegionURLs["us-east-1"]; hasEast {
			region = "us-east-1"
		} else {
			region = keys[0]
		}
		entry = blob.RegionURLs[region]
	}
	if region == "" {
		region = strings.TrimSpace(blob.Region)
	}
	accountID := strings.TrimSpace(blob.AWSAccountID)
	if accountID == "" {
		accountID = strings.TrimSpace(blob.Account)
	}
	return auth.Account{
		Email:              strings.TrimSpace(blob.Email),
		DisplayName:        strings.TrimSpace(blob.DisplayName),
		Provider:           auth.ProviderGateway,
		TenantURL:          strings.TrimSpace(entry.TenantURL),
		AuthEndpoint:       strings.TrimSpace(entry.AuthEndpoint),
		TokenEndpoint:      strings.TrimSpace(entry.TokenEndpoint),
		Region:             region,
		Namespace:          strings.TrimSpace(blob.Namespace),
		AccountName:        strings.TrimSpace(blob.AccountName),
		UserARN:            strings.TrimSpace(blob.UserARN),
		ClientID:           strings.TrimSpace(blob.ClientID),
		AccessToken:        blob.AccessToken,
		AccessTokenExpiry:  blob.AccessTokenExpiry,
		RefreshToken:       blob.RefreshToken,
		RefreshTokenExpiry: blob.RefreshTokenExpiry,
		AWSAccountID:       accountID,
	}, true
}

func parseDesktopAccountJSON(target, txt, proxyURL string) (auth.Account, bool) {
	if !strings.HasPrefix(txt, "{") {
		return auth.Account{}, false
	}
	var acct auth.Account
	if err := json.Unmarshal([]byte(txt), &acct); err != nil {
		return auth.Account{}, false
	}
	if acct.TenantURL == "" || acct.AccessToken == "" {
		gatewayAcct, ok := parseDesktopGatewayBlob(txt)
		if !ok {
			return auth.Account{}, false
		}
		acct = gatewayAcct
	}
	if acct.TenantURL == "" || acct.AccessToken == "" {
		return auth.Account{}, false
	}
	// The credential store is writable by any process of the user; only an
	// official endpoint may receive the imported tokens.
	if acct.IsGateway() {
		tenant, err := netguard.EnterpriseTenantURL(acct.TenantURL)
		if err != nil {
			return auth.Account{}, false
		}
		acct.TenantURL = tenant
		if acct.AuthEndpoint == "" || acct.TokenEndpoint == "" {
			return auth.Account{}, false
		}
		authEndpoint, err := netguard.EnterpriseEndpoint("auth_endpoint", acct.AuthEndpoint, "/oauth2/authorize")
		if err != nil {
			return auth.Account{}, false
		}
		tokenEndpoint, err := netguard.EnterpriseEndpoint("token_endpoint", acct.TokenEndpoint, "/oauth2/token")
		if err != nil {
			return auth.Account{}, false
		}
		acct.AuthEndpoint, acct.TokenEndpoint = authEndpoint, tokenEndpoint
	} else {
		tenant, err := netguard.TenantURL(acct.TenantURL)
		if err != nil {
			return auth.Account{}, false
		}
		acct.TenantURL = tenant
		if acct.IssuerURL != "" {
			issuer, err := netguard.IssuerURL(acct.IssuerURL)
			if err != nil {
				return auth.Account{}, false
			}
			acct.IssuerURL = issuer
		}
	}
	if acct.Region != "" && netguard.Region(acct.Region) != nil {
		return auth.Account{}, false
	}
	if acct.ID == "" {
		id := strings.TrimPrefix(target, "quickwork-social-")
		id = strings.TrimPrefix(id, "quickwork-")
		id = strings.TrimPrefix(id, "gateway-")
		acct.ID = strings.TrimSpace(id)
	}
	acct.ProxyURL = proxyURL
	return acct, true
}

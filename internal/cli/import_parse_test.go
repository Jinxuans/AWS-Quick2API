package cli

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"testing"
	"unicode/utf16"

	"quick2api/internal/auth"
)

func encodeUTF16LE(s string) []byte {
	units := utf16.Encode([]rune(s))
	buf := make([]byte, len(units)*2)
	for i, u := range units {
		binary.LittleEndian.PutUint16(buf[i*2:], u)
	}
	return buf
}

func TestReassembleDesktopCredentialsChunkedAndSingle(t *testing.T) {
	payload := `{"tenant_url":"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","issuer_url":"https://identitycenter.amazonaws.com/ssoins-72233407e73f5d00","client_id":"cid-1","client_secret":"csec-1","access_token":"aoa_1","access_token_expiry":1999999999,"refresh_token":"aor_1","email":"hidden@example.com","external_id":"ext-1"}`
	sum := sha256.Sum256([]byte(payload))
	manifest, _ := json.Marshal(map[string]any{
		"__chunks__": 2,
		"__sha__":    hex.EncodeToString(sum[:]),
	})
	mid := len(payload) / 2

	raw := map[string][]byte{
		"quickwork-social-social-abc123":         encodeUTF16LE(string(manifest)),
		"quickwork-social-social-abc123_chunk_0": encodeUTF16LE(payload[:mid]),
		"quickwork-social-social-abc123_chunk_1": encodeUTF16LE(payload[mid:]),
		// Corrupt SHA entry should be skipped.
		"quickwork-social-social-badsha":         encodeUTF16LE(`{"__chunks__":1,"__sha__":"0000"}`),
		"quickwork-social-social-badsha_chunk_0": encodeUTF16LE(payload),
		// Unchunked UTF-8 entry should also be parsed.
		"quickwork-social-single-1": []byte(`{"tenant_url":"https://cell2.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"aoa_2","access_token_expiry":1999999999}`),
	}

	accounts := reassembleDesktopCredentials(raw, "socks5h://127.0.0.1:1080")
	if len(accounts) != 2 {
		t.Fatalf("expected 2 valid accounts (chunked + single), got %d: %+v", len(accounts), accounts)
	}
	foundChunked := false
	for _, a := range accounts {
		if a.ProxyURL != "socks5h://127.0.0.1:1080" {
			t.Fatalf("expected proxy assigned, got %q", a.ProxyURL)
		}
		if a.ID == "social-abc123" && a.AccessToken == "aoa_1" && a.RefreshToken == "aor_1" && a.ExternalID == "ext-1" && a.Email == "hidden@example.com" {
			foundChunked = true
		}
	}
	if !foundChunked {
		t.Fatalf("chunked UTF-16LE desktop credential was not reassembled cleanly: %+v", accounts)
	}
}

func TestReassembleDesktopGatewayCredentials(t *testing.T) {
	blob, _ := json.Marshal(map[string]any{
		"refresh_token":        "QSOA-refresh",
		"refresh_token_expiry": 1805531083.74,
		"access_token":         "QSOA-access",
		"access_token_expiry":  1797758683.74,
		"client_id":            "7ndvf22",
		"namespace":            "default",
		"account":              "239353980151",
		"region":               "us-east-1",
		"region_urls": map[string]any{
			"us-east-1": map[string]any{
				"tenant_url":     "https://d31yh6h2v.us-east-1.enterprise.quick.aws.com",
				"auth_endpoint":  "https://auth-31yh6h2v.us-east-1.enterprise.quick.aws.com/oauth2/authorize",
				"token_endpoint": "https://auth-31yh6h2v.us-east-1.enterprise.quick.aws.com/oauth2/token",
			},
		},
		"display_name":   "Quick User",
		"email":          "quick122002@example.com",
		"role":           "AUTHOR_PRO",
		"user_arn":       "arn:aws:quicksight:us-east-1:239353980151:user/default/quick122002",
		"account_name":   "martin",
		"aws_account_id": "239353980151",
	})
	text := string(blob)
	sum := sha256.Sum256([]byte(text))
	manifest, _ := json.Marshal(map[string]any{"__chunks__": 2, "__sha__": hex.EncodeToString(sum[:])})
	mid := len(text) / 2
	raw := map[string][]byte{
		"quickwork-gateway-enterprise-7fb7465693be":         encodeUTF16LE(string(manifest)),
		"quickwork-gateway-enterprise-7fb7465693be_chunk_0": encodeUTF16LE(text[:mid]),
		"quickwork-gateway-enterprise-7fb7465693be_chunk_1": encodeUTF16LE(text[mid:]),
		// The session snapshot duplicates the profile and must be skipped.
		"session@quickwork-gateway-enterprise-7fb7465693be": []byte(text),
	}
	accounts := reassembleDesktopCredentials(raw, "")
	if len(accounts) != 1 {
		t.Fatalf("expected 1 gateway account, got %d: %+v", len(accounts), accounts)
	}
	a := accounts[0]
	if a.ID != "enterprise-7fb7465693be" || a.Provider != auth.ProviderGateway || !a.IsGateway() ||
		a.TenantURL != "https://d31yh6h2v.us-east-1.enterprise.quick.aws.com" ||
		a.AuthEndpoint != "https://auth-31yh6h2v.us-east-1.enterprise.quick.aws.com/oauth2/authorize" ||
		a.TokenEndpoint != "https://auth-31yh6h2v.us-east-1.enterprise.quick.aws.com/oauth2/token" ||
		a.Region != "us-east-1" || a.Namespace != "default" || a.AccountName != "martin" ||
		a.AWSAccountID != "239353980151" || a.ClientID != "7ndvf22" ||
		a.AccessToken != "QSOA-access" || a.RefreshToken != "QSOA-refresh" ||
		a.Email != "quick122002@example.com" || a.DisplayName != "Quick User" ||
		a.UserARN != "arn:aws:quicksight:us-east-1:239353980151:user/default/quick122002" {
		t.Fatalf("gateway desktop account %+v", a)
	}
}

package cli

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"testing"
	"unicode/utf16"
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

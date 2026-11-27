package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeAccountFiles stores each account of an {"accounts":[...]} literal as
// its own file (01.json, 02.json, ...) in dir, created if missing.
func writeAccountFiles(t *testing.T, dir, envelope string) {
	t.Helper()
	var doc struct {
		Accounts []json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal([]byte(envelope), &doc); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i, raw := range doc.Accounts {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%02d.json", i+1)), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDoctorReportOmitsSecretsAndIdentity(t *testing.T) {
	dir := t.TempDir()
	accounts := filepath.Join(dir, "accounts")
	secrets := []string{
		"aoa_ACCESS-secret-value-1234567890",
		"aor_REFRESH-secret-value-1234567890",
		"client-secret-value-abcdef",
		"alice@example.com",
		"Alice Liddell",
		"proxy-password-xyz",
		"sk-inference-key-123456",
		"admin-console-pass-987654",
		"ssoins-72233407e73f5d00",
	}
	body := `{"accounts":[{"id":"alice@example.com","email":"alice@example.com","display_name":"Alice Liddell",
"proxy_url":"socks5h://bob:proxy-password-xyz@127.0.0.1:1080",
"tenant_url":"https://qbs-cell001.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev",
"issuer_url":"https://identitycenter.amazonaws.com/ssoins-72233407e73f5d00",
"client_id":"cid","client_secret":"client-secret-value-abcdef",
"access_token":"aoa_ACCESS-secret-value-1234567890","access_token_expiry":2000000000,
"refresh_token":"aor_REFRESH-secret-value-1234567890"}]}`
	writeAccountFiles(t, accounts, body)
	cfgPath := filepath.Join(dir, "config.yaml")
	cfg := "accounts_dir: " + filepath.ToSlash(accounts) + "\napi_keys: [sk-inference-key-123456]\nadmin_password: admin-console-pass-987654\n"
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := runDoctor([]string{"-config", cfgPath}, &out); err != nil {
		t.Fatalf("doctor: %v", err)
	}
	text := out.String()
	for _, secret := range secrets {
		if strings.Contains(text, secret) {
			t.Errorf("report leaks %q:\n%s", secret, text)
		}
	}
	var report struct {
		Config struct {
			APIKeys       int    `json:"api_keys"`
			AdminPassword string `json:"admin_password"`
		} `json:"config"`
		Accounts []struct {
			ID          string `json:"id"`
			Tenant      string `json:"tenant"`
			Proxy       string `json:"proxy"`
			AccessToken struct {
				Present bool `json:"present"`
			} `json:"access_token"`
			IdentityKnown bool `json:"identity_known"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("report is not JSON: %v\n%s", err, text)
	}
	if report.Config.APIKeys != 1 || report.Config.AdminPassword != "configured" {
		t.Errorf("config summary = %+v", report.Config)
	}
	if len(report.Accounts) != 1 {
		t.Fatalf("accounts = %d, want 1", len(report.Accounts))
	}
	got := report.Accounts[0]
	if got.ID != "[email]" || !got.AccessToken.Present || !got.IdentityKnown {
		t.Errorf("account summary = %+v", got)
	}
	if got.Tenant != "https://qbs-….dp.appintegrations.us-east-1.prod.plato.ai.aws.dev" {
		t.Errorf("tenant summary = %q", got.Tenant)
	}
}

func TestScrubTextRedactsTokenShapes(t *testing.T) {
	in := "401: Bearer abcdefghijklmnop token eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTYifQ.c2ln for bob@corp.example sent via http://u:p@proxy:8080 secret-123"
	got := scrubText(in, []string{"secret-123"})
	for _, leak := range []string{"abcdefghijklmnop", "eyJhbGci", "bob@corp.example", "u:p@", "secret-123"} {
		if strings.Contains(got, leak) {
			t.Errorf("scrubText kept %q: %s", leak, got)
		}
	}
}

package auth

import (
	"encoding/base64"
	"slices"
	"strings"
	"testing"
	"time"
)

const kukHost = "qbs-cell1.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev"

// Rows of kuk's import shape, here with expiresAt as an RFC 3339 time and no
// expiresAtMs, as another exporter writes them.
func TestParseAccountsJSONReadsKukRows(t *testing.T) {
	list, err := ParseAccountsJSONBytes([]byte(`[{"accessToken":"at","accountId":"123","chatAgentId":"",` +
		`"clientId":"cid","clientSecret":"cs","email":"a@x.com","expiresAt":"2026-12-16T06:46:07.000Z",` +
		`"issuerUrl":"https://identitycenter.amazonaws.com/ssoins-1","refreshToken":"rt","region":"us-east-1",` +
		`"tokenType":"Bearer","wsHost":"` + kukHost + `"}]`))
	if err != nil || len(list) != 1 {
		t.Fatalf("got %+v, %v", list, err)
	}
	a := list[0]
	wantExp := float64(time.Date(2026, 12, 16, 6, 46, 7, 0, time.UTC).Unix())
	if a.ID != "" || a.TenantURL != "https://"+kukHost || a.ClientID != "cid" || a.ClientSecret != "cs" ||
		a.RefreshToken != "rt" || a.AccessToken != "at" || a.AccessTokenExpiry != wantExp ||
		a.AWSAccountID != "123" || a.Email != "a@x.com" || a.IssuerURL != "https://identitycenter.amazonaws.com/ssoins-1" ||
		a.Region != "us-east-1" || a.Disabled {
		t.Fatalf("got %+v", a)
	}
}

// kuk's own export wraps each credential in an opaque "oauth:" apiKey.
func TestParseAccountsJSONReadsKukExport(t *testing.T) {
	cred := `{"region":"us-east-1","issuerUrl":"","wsHost":"` + kukHost + `","clientId":"cid","clientSecret":"cs",` +
		`"refreshToken":"rt","accessToken":"at","expiresAt":1797403567000,"accountId":"123","email":"b@x.com","name":"Bee"}`
	key := "oauth:" + base64.RawURLEncoding.EncodeToString([]byte(cred))
	list, err := ParseAccountsJSONBytes([]byte(`{"ok":true,"version":1,"credentials":[{"apiKey":"` + key +
		`","enabled":false,"label":"batch A","group":"g1","proxyUrl":"socks5h://127.0.0.1:1","chatAgentId":"agent-1"}]}`))
	if err != nil || len(list) != 1 {
		t.Fatalf("got %+v, %v", list, err)
	}
	a := list[0]
	if a.TenantURL != "https://"+kukHost || a.ClientID != "cid" || a.RefreshToken != "rt" || a.AccessToken != "at" ||
		a.AccessTokenExpiry != 1797403567 || a.Email != "b@x.com" || a.DisplayName != "Bee" || a.AWSAccountID != "123" ||
		!a.Disabled || !slices.Equal(a.Tags, []string{"g1"}) || a.Note != "batch A" || a.ProxyURL != "socks5h://127.0.0.1:1" {
		t.Fatalf("got %+v", a)
	}

	_, err = ParseAccountsJSONBytes([]byte(`{"credentials":[{"apiKey":"sk-plain"}]}`))
	if err == nil || !strings.Contains(err.Error(), "not an OAuth credential") {
		t.Fatalf("non-OAuth apiKey: %v", err)
	}
}

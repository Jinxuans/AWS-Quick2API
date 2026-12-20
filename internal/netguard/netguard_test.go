package netguard

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTenantURL(t *testing.T) {
	accept := map[string]string{
		"https://qbs-cell001.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev":   "https://qbs-cell001.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev",
		" https://QBS-Cell001.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev/": "https://qbs-cell001.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev",
		"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev:443":      "https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev",
		"https://quick.aws.com":           "https://quick.aws.com",
		"https://acme.quick.aws.com":      "https://acme.quick.aws.com",
		"https://x.quicksuite.aws.dev":    "https://x.quicksuite.aws.dev",
		"https://x.desktop.quick.aws.dev": "https://x.desktop.quick.aws.dev",
	}
	for in, want := range accept {
		got, err := TenantURL(in)
		if err != nil || got != want {
			t.Errorf("TenantURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	reject := []string{
		"",
		"https://evil.com",
		"https://x.plato.ai.aws.dev.evil.com",
		"https://plato.ai.aws.dev",
		"https://evilquick.aws.com",
		"http://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev",
		"https://user:pw@cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev",
		"https://evil.com@cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev",
		"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev:8443",
		"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev/path",
		"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev?x=1",
		"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev#frag",
		"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev.",
		"https://127.0.0.1:1",
		"https://[::1]",
		"https://ce ll.quick.aws.com",
	}
	for _, in := range reject {
		if got, err := TenantURL(in); err == nil {
			t.Errorf("TenantURL(%q) = %q, want error", in, got)
		}
	}
	if _, err := TenantURL("https://evil.com"); err == nil || err.Error() != `tenant_url host "evil.com" is not an Amazon Quick endpoint` {
		t.Errorf("unexpected error text: %v", err)
	}
}

func TestIssuerURL(t *testing.T) {
	accept := map[string]string{
		"https://identitycenter.amazonaws.com/ssoins-72233407e73f5d00":  "https://identitycenter.amazonaws.com/ssoins-72233407e73f5d00",
		"https://identitycenter.amazonaws.com/ssoins-72233407e73f5d00/": "https://identitycenter.amazonaws.com/ssoins-72233407e73f5d00",
		"https://d-9067a1b2c3.awsapps.com/start":                        "https://d-9067a1b2c3.awsapps.com/start",
		"https://oidc.us-east-1.amazonaws.com":                          "https://oidc.us-east-1.amazonaws.com",
	}
	for in, want := range accept {
		got, err := IssuerURL(in)
		if err != nil || got != want {
			t.Errorf("IssuerURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	reject := []string{
		"https://evil.com/ssoins-x",
		"https://identitycenter.amazonaws.com.evil.com/ssoins-x",
		"http://identitycenter.amazonaws.com/ssoins-x",
		"https://a:b@identitycenter.amazonaws.com/ssoins-x",
		"https://identitycenter.amazonaws.com:444/ssoins-x",
		"https://identitycenter.amazonaws.com/ssoins-x?redirect=evil",
		"https://oidc.evil.amazonaws.com",
		"https://oidc.us-east-1.evil.com",
		"https://awsapps.com/start",
	}
	for _, in := range reject {
		if got, err := IssuerURL(in); err == nil {
			t.Errorf("IssuerURL(%q) = %q, want error", in, got)
		}
	}
}

func TestEnterpriseEndpoints(t *testing.T) {
	tenant, err := EnterpriseTenantURL("https://D31YH6H2V.us-east-1.enterprise.quick.aws.com/")
	if err != nil || tenant != "https://d31yh6h2v.us-east-1.enterprise.quick.aws.com" {
		t.Fatalf("EnterpriseTenantURL = %q, %v", tenant, err)
	}
	for _, raw := range []string{
		"https://d31yh6h2v.us-east-1.enterprise.quick.aws.dev",
		"https://x.desktop.enterprise.quick.aws.dev",
	} {
		if _, err := EnterpriseTenantURL(raw); err != nil {
			t.Errorf("EnterpriseTenantURL(%q) = %v", raw, err)
		}
	}
	for _, raw := range []string{
		"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev",
		"https://quick.aws.com",
		"https://acme.quick.aws.com",
		"http://d31yh6h2v.us-east-1.enterprise.quick.aws.com",
		"https://d31yh6h2v.us-east-1.enterprise.quick.aws.com/path",
		"https://d31yh6h2v.us-east-1.enterprise.quick.aws.com:8443",
		"https://d31yh6h2v.us-east-1.enterprise.quick.aws.com.evil.com",
	} {
		if got, err := EnterpriseTenantURL(raw); err == nil {
			t.Errorf("EnterpriseTenantURL(%q) = %q, want error", raw, got)
		}
	}
	authEndpoint, err := EnterpriseEndpoint("authEndpoint", "https://auth-31yh6h2v.us-east-1.enterprise.quick.aws.com/oauth2/authorize", "/oauth2/authorize")
	if err != nil || authEndpoint != "https://auth-31yh6h2v.us-east-1.enterprise.quick.aws.com/oauth2/authorize" {
		t.Fatalf("EnterpriseEndpoint = %q, %v", authEndpoint, err)
	}
	if _, err := EnterpriseEndpoint("tokenEndpoint", "https://auth-31yh6h2v.us-east-1.enterprise.quick.aws.com/oauth2/authorize", "/oauth2/token"); err == nil {
		t.Fatal("wrong path accepted for tokenEndpoint")
	}
	if _, err := EnterpriseEndpoint("tokenEndpoint", "https://evil.example.com/oauth2/token", "/oauth2/token"); err == nil {
		t.Fatal("non-enterprise token endpoint accepted")
	}
	host, err := EnterpriseGatewayHost("d31yh6h2v.000.us-east-1.enterprise.quick.aws.com")
	if err != nil || host != "d31yh6h2v.000.us-east-1.enterprise.quick.aws.com" {
		t.Fatalf("EnterpriseGatewayHost = %q, %v", host, err)
	}
	if _, err := EnterpriseGatewayHost("wss://d31yh6h2v.000.us-east-1.enterprise.quick.aws.com/ws"); err == nil {
		t.Fatal("gateway host with a path accepted")
	}
	if _, err := EnterpriseGatewayHost("127.0.0.1:443"); err == nil {
		t.Fatal("loopback gateway host accepted")
	}
}

func TestRegion(t *testing.T) {
	for _, r := range []string{"us-east-1", "eu-west-2", "ap-northeast-1", "us-gov-west-1", "ap-southeast-5"} {
		if err := Region(r); err != nil {
			t.Errorf("Region(%q) = %v", r, err)
		}
	}
	for _, r := range []string{"", "us-east-1.evil.com#", "US-EAST-1", "us-east", "us-east-1/", "evil.com/x-y-1", "us-east-1 "} {
		if err := Region(r); err == nil {
			t.Errorf("Region(%q) accepted", r)
		}
	}
}

func TestIsPublicAddr(t *testing.T) {
	cases := map[string]bool{
		"8.8.8.8":                true,
		"2606:4700:4700::1111":   true,
		"64:ff9b::808:808":       true,
		"127.0.0.1":              false,
		"::1":                    false,
		"10.1.2.3":               false,
		"172.16.0.1":             false,
		"192.168.1.1":            false,
		"169.254.169.254":        false,
		"fe80::1":                false,
		"fd00::1":                false,
		"100.64.0.1":             false,
		"0.0.0.0":                false,
		"0.1.2.3":                false,
		"::":                     false,
		"224.0.0.1":              false,
		"ff02::1":                false,
		"255.255.255.255":        false,
		"::ffff:127.0.0.1":       false,
		"::ffff:169.254.169.254": false,
		"::127.0.0.1":            false,
		"64:ff9b::7f00:1":        false,
	}
	for s, want := range cases {
		if got := isPublicAddr(netip.MustParseAddr(s)); got != want {
			t.Errorf("isPublicAddr(%s) = %v, want %v", s, got, want)
		}
	}
}

func TestPublicHTTPClientRefusesInternalTargets(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
	}))
	defer srv.Close()

	client := PublicHTTPClient(5 * time.Second)
	for _, target := range []string{srv.URL, "http://169.254.169.254/latest/meta-data/"} {
		resp, err := client.Get(target)
		if err == nil {
			resp.Body.Close()
			t.Fatalf("GET %s succeeded, want refusal", target)
		}
		if !strings.Contains(err.Error(), "not a public address") {
			t.Fatalf("GET %s: unexpected error %v", target, err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("loopback server was reached %d times", n)
	}
}

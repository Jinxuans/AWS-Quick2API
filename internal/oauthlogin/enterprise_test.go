package oauthlogin

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/clientversion"
)

func TestEnterprisePasteFlowSignsInThroughAIDPDiscovery(t *testing.T) {
	var (
		mu             sync.Mutex
		tokenForm      url.Values
		tokenMethod    string
		tokenMediaType string
		userAuth       string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oauth2/token":
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse token form: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			tokenForm = r.PostForm
			tokenMethod = r.Method
			tokenMediaType = r.Header.Get("Content-Type")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "QSOA-access",
				"refresh_token": "QSOA-refresh",
				"expires_in":    3600,
				"token_type":    "Bearer",
				"scope":         "default offline_access",
			})
		case "/identityservice/users/currentUser":
			mu.Lock()
			userAuth = r.Header.Get("Authorization")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccountName":  "martin",
				"AwsAccountId": "239353980151",
				"Edition":      "ENTERPRISE",
				"Region":       "us-east-1",
				"User": map[string]any{
					"Arn":       "arn:aws:quicksight:us-east-1:239353980151:user/default/quick122002",
					"Email":     "quick122002@example.com",
					"UserName":  "quick122002",
					"firstName": "Quick",
					"lastName":  "User",
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	var got Result
	flow := startFlow(t, Options{
		Enterprise:           true,
		Region:               "us-east-1",
		AllowCustomEndpoints: true,
		TenantBase:           func(string) string { return srv.URL },
		Complete: func(_ context.Context, r Result) (string, error) {
			got = r
			return r.Email, nil
		},
	})

	u, err := url.Parse(flow.URL())
	if err != nil || u.Scheme != "https" || u.Host != "us-east-1.quicksight.aws.amazon.com" ||
		u.Path != "/sn/start/app-integrations/quickwork-enterprise-login" {
		t.Fatalf("enterprise sign-in link %q", flow.URL())
	}
	parts := strings.Split(u.Query().Get("qwSurface"), ":")
	if len(parts) != 4 || parts[0] != "desktop" || len(parts[1]) != 43 || parts[3] != clientversion.Version {
		t.Fatalf("qwSurface %q", u.Query().Get("qwSurface"))
	}
	nonce, port := parts[1], parts[2]
	if !flow.Enterprise() || flow.RedirectURI() != "http://localhost:"+port {
		t.Fatalf("enterprise=%v redirect_uri=%q port=%s", flow.Enterprise(), flow.RedirectURI(), port)
	}

	discovery := "http://localhost:" + port + "/callback?" + url.Values{
		"nonce":         {nonce},
		"clientId":      {"7ndvf22"},
		"tenantUrl":     {srv.URL},
		"authEndpoint":  {srv.URL + "/oauth2/authorize"},
		"tokenEndpoint": {srv.URL + "/oauth2/token"},
		"account":       {"239353980151"},
		"namespace":     {"default"},
		"region":        {"us-east-1"},
	}.Encode()

	wrongNonce := strings.Replace(discovery, "nonce="+url.QueryEscape(nonce), "nonce=wrong", 1)
	if _, err := flow.Paste(wrongNonce); !IsRejected(err) {
		t.Fatalf("another login's discovery callback: got %v, want a refusal", err)
	}
	next, err := flow.Paste(discovery)
	if err != nil {
		t.Fatalf("discovery paste: %v", err)
	}
	authURL, err := url.Parse(next)
	if err != nil || authURL.Scheme+"://"+authURL.Host+authURL.Path != srv.URL+"/oauth2/authorize" {
		t.Fatalf("enterprise authorize link %q", next)
	}
	q := authURL.Query()
	if q.Get("response_type") != "code" || q.Get("client_id") != "7ndvf22" ||
		q.Get("redirect_uri") != flow.RedirectURI() || q.Get("code_challenge_method") != "S256" ||
		q.Get("resource") != srv.URL || q.Get("scope") != "" ||
		q.Get("code_challenge") == "" || q.Get("state") == "" {
		t.Fatalf("enterprise authorize query %v", q)
	}
	if flow.Phase() != PhaseAuthorize {
		t.Fatalf("phase %s", flow.Phase())
	}
	if _, err := flow.Paste(next); !IsRejected(err) || !strings.Contains(err.Error(), "enterprise sign-in page") {
		t.Fatalf("pasting the enterprise authorize page: got %v", err)
	}
	if _, err := flow.Paste(flow.RedirectURI() + "/?code=the-code&state=wrong"); !IsRejected(err) {
		t.Fatalf("another login's consent state: got %v, want a refusal", err)
	}
	if flow.Phase() != PhaseAuthorize {
		t.Fatalf("a refusal ended the login: phase %s", flow.Phase())
	}
	final := flow.RedirectURI() + "/?code=the-code&state=" + url.QueryEscape(q.Get("state"))
	if next, err := flow.Paste(final); err != nil || next != "" {
		t.Fatalf("consent paste: %q %v", next, err)
	}
	<-flow.Done()
	if flow.Phase() != PhaseDone || flow.Err() != nil {
		t.Fatalf("phase %s err %v", flow.Phase(), flow.Err())
	}

	mu.Lock()
	form, method, mediaType, authHeader := tokenForm, tokenMethod, tokenMediaType, userAuth
	mu.Unlock()
	if method != http.MethodPost || !strings.HasPrefix(mediaType, "application/x-www-form-urlencoded") {
		t.Fatalf("token request method=%q content-type=%q", method, mediaType)
	}
	if form.Get("grant_type") != "authorization_code" || form.Get("code") != "the-code" ||
		form.Get("redirect_uri") != flow.RedirectURI() || form.Get("client_id") != "7ndvf22" ||
		form.Get("resource") != srv.URL || form.Get("code_verifier") == "" {
		t.Fatalf("token form %v", form)
	}
	sum := sha256.Sum256([]byte(form.Get("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(sum[:]) != q.Get("code_challenge") {
		t.Fatal("token request verifier does not match the authorize code_challenge")
	}
	if authHeader != "Bearer QSOA-access" {
		t.Fatalf("currentUser Authorization = %q", authHeader)
	}

	if got.Provider != auth.ProviderGateway || got.TenantURL != srv.URL ||
		got.AuthEndpoint != srv.URL+"/oauth2/authorize" || got.TokenEndpoint != srv.URL+"/oauth2/token" ||
		got.Region != "us-east-1" || got.Namespace != "default" ||
		got.AccountName != "martin" || got.Edition != "ENTERPRISE" ||
		got.UserARN != "arn:aws:quicksight:us-east-1:239353980151:user/default/quick122002" ||
		got.Email != "quick122002@example.com" || got.DisplayName != "Quick User" ||
		got.AWSAccountID != "239353980151" ||
		got.Tokens.AccessToken != "QSOA-access" || got.Tokens.RefreshToken != "QSOA-refresh" ||
		got.Tokens.ExpiresIn != 3600 || got.Client.ClientID != "7ndvf22" || got.Client.ClientSecret != "" {
		t.Fatalf("enterprise result %+v", got)
	}

	acct := got.Account("enterprise-1", "direct", time.Unix(1000, 0))
	if acct.Provider != auth.ProviderGateway || !acct.IsGateway() || acct.Edition != "ENTERPRISE" ||
		acct.TenantURL != srv.URL || acct.AuthEndpoint != srv.URL+"/oauth2/authorize" ||
		acct.TokenEndpoint != srv.URL+"/oauth2/token" || acct.Namespace != "default" ||
		acct.AccountName != "martin" || acct.UserARN == "" ||
		acct.ClientID != "7ndvf22" || acct.ClientSecret != "" ||
		acct.AccessToken != "QSOA-access" || acct.RefreshToken != "QSOA-refresh" ||
		acct.AccessTokenExpiry != 4600 || acct.AWSAccountID != "239353980151" {
		t.Fatalf("enterprise account %+v", acct)
	}
}

func TestEnterpriseDiscoveryValidatesRegionAndEndpoints(t *testing.T) {
	q := url.Values{
		"clientId":      {"7ndvf22"},
		"tenantUrl":     {"https://d31yh6h2v.us-east-1.enterprise.quick.aws.com"},
		"authEndpoint":  {"https://auth-31yh6h2v.us-east-1.enterprise.quick.aws.com/oauth2/authorize"},
		"tokenEndpoint": {"https://auth-31yh6h2v.us-east-1.enterprise.quick.aws.com/oauth2/token"},
		"account":       {"239353980151"},
		"region":        {"eu-west-1"},
	}
	if _, err := parseEnterpriseDiscovery(q, false, "us-east-1"); err == nil || !strings.Contains(err.Error(), "region") {
		t.Fatalf("region mismatch: got %v", err)
	}
	// Production validation rejects endpoints outside the enterprise zones.
	evil := url.Values{
		"clientId":      {"7ndvf22"},
		"tenantUrl":     {"https://evil.example.com"},
		"authEndpoint":  {"https://evil.example.com/oauth2/authorize"},
		"tokenEndpoint": {"https://evil.example.com/oauth2/token"},
		"account":       {"239353980151"},
		"region":        {"us-east-1"},
	}
	if _, err := parseEnterpriseDiscovery(evil, false, "us-east-1"); err == nil {
		t.Fatal("non-enterprise tenantUrl accepted")
	}
	good := url.Values{}
	for k, v := range q {
		good[k] = v
	}
	good.Set("region", "us-east-1")
	ed, err := parseEnterpriseDiscovery(good, false, "us-east-1")
	if err != nil || ed.tenant != "https://d31yh6h2v.us-east-1.enterprise.quick.aws.com" || ed.namespace != "default" {
		t.Fatalf("valid enterprise discovery: %+v %v", ed, err)
	}
}

package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	gatewayTestTenant = "https://d31yh6h2v.us-east-1.enterprise.quick.aws.com"
	gatewayTestAuth   = "https://auth-31yh6h2v.us-east-1.enterprise.quick.aws.com/oauth2/authorize"
)

func newGatewayTestStore(t *testing.T, handler http.HandlerFunc) (*Store, string) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	acct := `{"id":"gateway-1","provider":"gateway","tenant_url":"` + gatewayTestTenant + `",` +
		`"auth_endpoint":"` + gatewayTestAuth + `","token_endpoint":"` + srv.URL + `/oauth2/token",` +
		`"region":"us-east-1","client_id":"7ndvf22","access_token":"QSOA-old","access_token_expiry":1000,` +
		`"refresh_token":"QSOA-refresh-old","aws_account_id":"239353980151"}`
	if err := os.WriteFile(filepath.Join(dir, "01.json"), []byte(acct), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(dir, 10*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	return store, dir
}

func TestGatewayRefreshUsesEnterpriseTokenEndpoint(t *testing.T) {
	var (
		mu          sync.Mutex
		method      string
		mediaType   string
		form        url.Values
		calls       int
		resourceSet bool
	)
	store, _ := newGatewayTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/oauth2/token" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = r.ParseForm()
		mu.Lock()
		calls++
		method, mediaType, form = r.Method, r.Header.Get("Content-Type"), r.PostForm
		resourceSet = r.PostForm.Has("resource")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "QSOA-new",
			"refresh_token": "QSOA-refresh-rotated",
			"token_type":    "Bearer",
			"expires_in":    1800,
		})
	})

	acct, err := store.EnsureFresh(context.Background(), "gateway-1", true)
	if err != nil {
		t.Fatalf("gateway refresh: %v", err)
	}
	if acct.AccessToken != "QSOA-new" || acct.RefreshToken != "QSOA-refresh-rotated" ||
		acct.AccessTokenExpiry <= float64(time.Now().Unix()) || !acct.IsGateway() ||
		acct.Provider != ProviderGateway || acct.TenantURL != gatewayTestTenant {
		t.Fatalf("refreshed account %+v", acct)
	}
	mu.Lock()
	gotMethod, gotType, gotForm, gotResource, gotCalls := method, mediaType, form, resourceSet, calls
	mu.Unlock()
	if gotCalls != 1 || gotMethod != http.MethodPost || !strings.HasPrefix(gotType, "application/x-www-form-urlencoded") {
		t.Fatalf("token request calls=%d method=%q content-type=%q", gotCalls, gotMethod, gotType)
	}
	if gotForm.Get("grant_type") != "refresh_token" || gotForm.Get("refresh_token") != "QSOA-refresh-old" ||
		gotForm.Get("client_id") != "7ndvf22" || gotForm.Get("resource") != gatewayTestTenant || !gotResource {
		t.Fatalf("refresh form %v", gotForm)
	}
	if gotForm.Has("client_secret") {
		t.Fatalf("gateway refresh sent a client_secret: %v", gotForm)
	}
	st := store.Statuses()
	if len(st) != 1 || st[0].Provider != ProviderGateway || st[0].HasRefreshToken != true {
		t.Fatalf("gateway status %+v", st)
	}
	// A fresh token is reused without another token-endpoint call.
	if _, err := store.EnsureFresh(context.Background(), "gateway-1", false); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("token endpoint calls = %d, want 1", calls)
	}
}

func TestGatewayRefreshRefusalMarksAccountRevoked(t *testing.T) {
	store, _ := newGatewayTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"refresh token expired"}`))
	})
	if _, err := store.EnsureFresh(context.Background(), "gateway-1", true); err == nil {
		t.Fatal("a refused gateway refresh must fail")
	}
	st := store.Statuses()
	if len(st) != 1 || st[0].AuthState != AuthRevoked {
		t.Fatalf("status %+v, want auth_state %q", st, AuthRevoked)
	}
	if _, err := store.EnsureFresh(context.Background(), "gateway-1", true); err == nil || !strings.Contains(err.Error(), "out of the pool") {
		t.Fatalf("revoked gateway account still refreshable: %v", err)
	}
}

package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const refreshTestTenant = "https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev"

// newRefreshStore returns a store with one account, acc-1, whose access token
// is valid for a long time, talking to an OIDC server run by handler.
func newRefreshStore(t *testing.T, handler http.HandlerFunc) (*Store, string) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	writeAccountFiles(t, dir, `{"accounts":[{"id":"acc-1","tenant_url":"`+refreshTestTenant+`",`+
		`"client_id":"cid","client_secret":"csec","access_token":"aoa_old","access_token_expiry":2000000000,"refresh_token":"aor_old"}]}`)
	store, err := NewStore(dir, 10*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	store.oidcBaseURL = srv.URL
	return store, dir
}

func oidcTokens(w http.ResponseWriter, access string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": access, "refreshToken": "aor_rotated", "expiresIn": 3600})
}

func oidcRefusal(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// Requests that fail on one stale token and ask for a refresh together cost
// one OIDC call; each gets the renewed token.
func TestRefreshRejectedRefreshesOncePerRejectedToken(t *testing.T) {
	var calls atomic.Int32
	store, _ := newRefreshStore(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		time.Sleep(40 * time.Millisecond)
		oidcTokens(w, "aoa_new")
	})

	var wg sync.WaitGroup
	tokens := make(chan string, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			acct, err := store.RefreshRejected(context.Background(), "acc-1", "aoa_old")
			if err != nil {
				tokens <- "error: " + err.Error()
				return
			}
			tokens <- acct.AccessToken
		}()
	}
	wg.Wait()
	close(tokens)
	for tok := range tokens {
		if tok != "aoa_new" {
			t.Fatalf("a concurrent caller got %q, want the one renewed token", tok)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("OIDC calls = %d, want 1 for 8 requests rejected on the same token", got)
	}

	// The renewed token is rejected in turn: that one is refreshed again.
	if _, err := store.RefreshRejected(context.Background(), "acc-1", "aoa_new"); err != nil {
		t.Fatal(err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("OIDC calls = %d, want a second refresh once the new token is the rejected one", got)
	}
}

func TestRefreshErrorState(t *testing.T) {
	cases := []struct {
		name string
		err  RefreshError
		want string
	}{
		{"revoked grant", RefreshError{Status: 400, Code: "invalid_grant", Msg: "Invalid refresh token provided"}, AuthRevoked},
		{"unauthorized client", RefreshError{Status: 400, Code: "unauthorized_client", Msg: "x"}, AuthRevoked},
		{"message only", RefreshError{Status: 401, Msg: "Invalid refresh token"}, AuthRevoked},
		{"suspended", RefreshError{Status: 403, Msg: "User is not authorized to perform: sso-oauth:CreateToken"}, AuthSuspended},
		{"on hold", RefreshError{Status: 403, Msg: "Account on hold"}, AuthSuspended},
		{"forbidden without a reason", RefreshError{Status: 403, Msg: "forbidden"}, ""},
		{"throttled", RefreshError{Status: 429, Code: "slow_down", Msg: "slow down"}, ""},
		{"throttled with a revoked code", RefreshError{Status: 429, Code: "invalid_grant", Msg: "x"}, ""},
		{"server error", RefreshError{Status: 500, Code: "invalid_grant", Msg: "x"}, ""},
		{"bad request", RefreshError{Status: 400, Code: "invalid_request", Msg: "missing field"}, ""},
	}
	for _, c := range cases {
		if got := c.err.State(); got != c.want {
			t.Errorf("%s: State() = %q, want %q", c.name, got, c.want)
		}
	}
}

// A refresh token the service refuses for good takes the account out of the
// pool at once, asks the service no more, survives a restart, and an admin
// re-enabling the account puts it back.
func TestRevokedRefreshTokenLeavesThePool(t *testing.T) {
	var calls atomic.Int32
	store, dir := newRefreshStore(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		oidcRefusal(w, http.StatusBadRequest, `{"error":"invalid_grant","error_description":"Invalid refresh token provided"}`)
	})

	if _, err := store.RefreshRejected(context.Background(), "acc-1", "aoa_old"); err == nil {
		t.Fatal("a refused refresh must fail")
	}
	st := store.Statuses()
	if len(st) != 1 || st[0].AuthState != AuthRevoked {
		t.Fatalf("status = %+v, want auth_state %q", st, AuthRevoked)
	}
	if _, err := store.PickAccount(context.Background()); err == nil {
		t.Fatal("a revoked account must not be picked")
	}
	if _, err := store.EnsureFresh(context.Background(), "acc-1", true); err == nil {
		t.Fatal("a revoked account must not refresh")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("OIDC calls = %d, want 1: later calls must not ask again", got)
	}
	if due := store.QuotaDue(time.Now(), time.Minute, 1); len(due) != 0 {
		t.Fatalf("QuotaDue = %v, want a revoked account left out", due)
	}
	if _, ok := store.NextAvailable(); ok {
		t.Fatal("NextAvailable must not wait for a revoked account")
	}

	reopened, err := NewStore(dir, 10*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	if acct, _ := reopened.GetAccount("acc-1"); acct.AuthState != AuthRevoked {
		t.Fatalf("persisted auth_state = %q, want %q", acct.AuthState, AuthRevoked)
	}

	changed, status, err := store.SetAccountDisabled("acc-1", false)
	if err != nil || !changed || status.AuthState != "" {
		t.Fatalf("re-enable = changed %v, %+v, %v; want the auth state cleared", changed, status, err)
	}
	if _, err := store.PickAccount(context.Background()); err != nil {
		t.Fatalf("a re-enabled account must be pickable: %v", err)
	}
}

func TestSuspendedAccountIsMarked(t *testing.T) {
	store, _ := newRefreshStore(t, func(w http.ResponseWriter, r *http.Request) {
		oidcRefusal(w, http.StatusForbidden, `{"message":"User is not authorized to perform: sso-oauth:CreateToken"}`)
	})
	if _, err := store.RefreshRejected(context.Background(), "acc-1", "aoa_old"); err == nil {
		t.Fatal("a refused refresh must fail")
	}
	if got := store.Statuses()[0].AuthState; got != AuthSuspended {
		t.Fatalf("auth_state = %q, want %q", got, AuthSuspended)
	}
}

// A refusal that does not prove the credentials dead leaves the account in
// the pool.
func TestTransientRefreshFailureKeepsTheAccount(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway} {
		store, _ := newRefreshStore(t, func(w http.ResponseWriter, r *http.Request) {
			oidcRefusal(w, status, `{"error":"slow_down","error_description":"try later"}`)
		})
		if _, err := store.RefreshRejected(context.Background(), "acc-1", "aoa_old"); err == nil {
			t.Fatalf("status %d: a refused refresh must fail", status)
		}
		if got := store.Statuses()[0].AuthState; got != "" {
			t.Fatalf("status %d: auth_state = %q, want none", status, got)
		}
	}
}

// Credentials imported while a refresh of the old ones is in flight survive
// the old refresh's result, whether it succeeds or is refused.
func TestRefreshDoesNotOverwriteReplacedCredentials(t *testing.T) {
	for _, tc := range []struct {
		name    string
		respond func(w http.ResponseWriter)
	}{
		{"success", func(w http.ResponseWriter) { oidcTokens(w, "aoa_from_old_login") }},
		{"revoked", func(w http.ResponseWriter) {
			oidcRefusal(w, http.StatusBadRequest, `{"error":"invalid_grant","error_description":"Invalid refresh token provided"}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var store *Store
			var dir string
			store, dir = newRefreshStore(t, func(w http.ResponseWriter, r *http.Request) {
				_, _, err := UpsertAccounts(dir, []Account{{
					ID: "acc-1", TenantURL: refreshTestTenant, ClientID: "cid", ClientSecret: "csec",
					AccessToken: "aoa_new_login", AccessTokenExpiry: 2100000000, RefreshToken: "aor_new_login",
				}})
				if err != nil {
					t.Error(err)
				}
				if _, err := store.Reload(); err != nil {
					t.Error(err)
				}
				tc.respond(w)
			})
			if _, err := store.RefreshRejected(context.Background(), "acc-1", "aoa_old"); err != nil && tc.name == "success" {
				t.Fatal(err)
			}
			acct, _ := store.GetAccount("acc-1")
			if acct.AccessToken != "aoa_new_login" || acct.RefreshToken != "aor_new_login" || acct.AuthState != "" {
				t.Fatalf("account = access %q refresh %q auth %q; the new login must stay untouched",
					acct.AccessToken, acct.RefreshToken, acct.AuthState)
			}
		})
	}
}

// A token Quick keeps refusing after a refresh cools the account down longer
// each time; a clean turn starts over. Rejections in the same burst count once.
func TestAuthRejectionsEscalateTheCooldown(t *testing.T) {
	store, _ := newRefreshStore(t, func(w http.ResponseWriter, r *http.Request) {})
	if got := store.NoteAuthRejected("acc-1"); got != 2*time.Minute {
		t.Fatalf("first rejection cooldown = %v, want 2m", got)
	}
	if got := store.NoteAuthRejected("acc-1"); got != 2*time.Minute {
		t.Fatalf("a rejection in the same burst = %v, want it counted once (2m)", got)
	}
	store.runtime["acc-1"].authAt = time.Now().Add(-time.Minute)
	if got := store.NoteAuthRejected("acc-1"); got != 10*time.Minute {
		t.Fatalf("second rejection cooldown = %v, want 10m", got)
	}
	store.runtime["acc-1"].authAt = time.Now().Add(-time.Minute)
	store.NoteAuthRejected("acc-1")
	store.runtime["acc-1"].authAt = time.Now().Add(-time.Minute)
	if got := store.NoteAuthRejected("acc-1"); got != 30*time.Minute {
		t.Fatalf("later rejection cooldown = %v, want the 30m cap", got)
	}
	if st := store.Statuses()[0]; st.CooldownKind != CooldownAuthFailed || st.CooldownRemainingSec < 25*60 {
		t.Fatalf("status = %+v, want an auth_failed cooldown of about 30m", st)
	}
	store.NoteSuccess("acc-1")
	store.ResetCooldown("acc-1")
	if got := store.NoteAuthRejected("acc-1"); got != 2*time.Minute {
		t.Fatalf("rejection after a clean turn = %v, want the streak restarted (2m)", got)
	}
}

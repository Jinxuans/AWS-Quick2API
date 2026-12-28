package server

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"quick2api/internal/auth"
)

// A request that rotated through accounts which all failed to set up a
// session reports that failure. An account cooling down for an unrelated
// reason leaves nothing to pick afterwards, but it is not why the request
// failed: answering 429 told clients an outage was a rate limit, and with a
// Retry-After for the unrelated account's cooldown.
func TestRotationFailureIsNotReportedAsCooldown(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusBadGateway} {
		stub := newGatewayStub(t)
		srv := newAccountsServer(t, stub.srv.URL, "a1", "a2", "a3")
		srv.store.MarkCooldownWithKind("a3", auth.CooldownMonthlyQuota, 6*time.Hour, "monthly quota exhausted")
		stub.userInfoFailures, stub.userInfoStatus = 1000, status

		w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
		if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"code":"upstream_error"`) {
			t.Errorf("user-info %d: got %d %s, want 502 upstream_error", status, w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), "(request id: ") || strings.Contains(w.Body.String(), "user-info failed") {
			t.Errorf("user-info %d: the client must get a neutral message with the request id: %s", status, w.Body.String())
		}
		if got := w.Header().Get("Retry-After"); got != "" {
			t.Errorf("user-info %d: Retry-After %q belongs to the cooling account, not to this failure", status, got)
		}
	}
}

// Without any failed attempt, every account cooling down stays a 429.
func TestEveryAccountCoolingStaysARateLimit(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
	srv.store.MarkCooldownWithKind("a1", auth.CooldownMonthlyQuota, 6*time.Hour, "monthly quota exhausted")
	srv.store.MarkCooldownWithKind("a2", auth.CooldownRateLimited, time.Minute, "throttled")
	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("got %d %s, want 429", w.Code, w.Body.String())
	}
	// The client must not learn the provider or the pool's cooldown state.
	body := strings.ToLower(w.Body.String())
	for _, word := range []string{"quick", "aws", "amazon", "cooldown", "account"} {
		if strings.Contains(body, word) {
			t.Fatalf("all-cooling-down response names %q: %s", word, w.Body.String())
		}
	}
	if !strings.Contains(w.Body.String(), "(request id: ") {
		t.Fatalf("all-cooling-down response lacks the request id: %s", w.Body.String())
	}
}

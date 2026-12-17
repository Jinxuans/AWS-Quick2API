package server

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func keyRequest(t *testing.T, srv *Server, path, addr, key string, anthropic bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = addr
	if anthropic {
		req.Header.Set("x-api-key", key)
	} else if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

// An address that keeps guessing keys is locked out, even when it finally
// presents the right one; other addresses are not.
func TestKeyAuthThrottleLocksGuessingAddress(t *testing.T) {
	srv := newTestServer(t)
	const guesser, other = "203.0.113.7:5000", "198.51.100.3:5000"
	for i := range keyAuthMaxFailures {
		if w := keyRequest(t, srv, "/v1/models", guesser, "sk-wrong-"+strconv.Itoa(i), false); w.Code != http.StatusUnauthorized {
			t.Fatalf("guess %d: %d %s", i, w.Code, w.Body.String())
		}
	}
	w := keyRequest(t, srv, "/v1/models", guesser, "sk-test-secret", false)
	if w.Code != http.StatusTooManyRequests || errorCode(w.Body.String()) != "too_many_auth_failures" {
		t.Fatalf("locked address with the right key: %d %s", w.Code, w.Body.String())
	}
	if secs, err := strconv.Atoi(w.Header().Get("Retry-After")); err != nil || secs < 1 || secs > int(keyAuthWindow/time.Second) {
		t.Fatalf("Retry-After = %q", w.Header().Get("Retry-After"))
	}
	// The Anthropic route answers in its own shape.
	a := keyRequest(t, srv, "/v1/messages/count_tokens", guesser, "sk-test-secret", true)
	if a.Code != http.StatusTooManyRequests || !strings.Contains(a.Body.String(), `"rate_limit_error"`) {
		t.Fatalf("anthropic lockout: %d %s", a.Code, a.Body.String())
	}
	if w := keyRequest(t, srv, "/v1/models", other, "sk-test-secret", false); w.Code != http.StatusOK {
		t.Fatalf("other address: %d %s", w.Code, w.Body.String())
	}
}

// Valid keys never count toward the limit.
func TestKeyAuthThrottleIgnoresGoodRequests(t *testing.T) {
	srv := newTestServer(t)
	const addr = "203.0.113.8:5000"
	for i := range keyAuthMaxFailures * 2 {
		if w := keyRequest(t, srv, "/v1/models", addr, "sk-test-secret", false); w.Code != http.StatusOK {
			t.Fatalf("request %d: %d", i, w.Code)
		}
	}
	for range keyAuthMaxFailures - 1 {
		keyRequest(t, srv, "/v1/models", addr, "", false)
	}
	if w := keyRequest(t, srv, "/v1/models", addr, "sk-test-secret", false); w.Code != http.StatusOK {
		t.Fatalf("below the limit: %d", w.Code)
	}
}

// The lock and the window expire.
func TestKeyAuthThrottleExpires(t *testing.T) {
	th := newKeyAuthThrottle()
	now := time.Unix(1_700_000_000, 0)
	for range keyAuthMaxFailures {
		th.fail("a", now)
	}
	if locked, _ := th.blocked("a", now.Add(keyAuthWindow-time.Second)); !locked {
		t.Fatal("not locked inside the window")
	}
	if locked, _ := th.blocked("a", now.Add(keyAuthWindow+time.Second)); locked {
		t.Fatal("still locked after the window")
	}
	// Failures too far apart to share a window never lock: ten per window,
	// so the count restarts before it reaches the limit.
	for i := range keyAuthMaxFailures * 2 {
		th.fail("b", now.Add(time.Duration(i)*keyAuthWindow/10))
	}
	if locked, _ := th.blocked("b", now.Add(5*keyAuthWindow)); locked {
		t.Fatal("slow failures locked the address")
	}
}

// The table stays bounded under a sweep from many addresses.
func TestKeyAuthThrottleBounded(t *testing.T) {
	th := newKeyAuthThrottle()
	now := time.Unix(1_700_000_000, 0)
	for i := range keyAuthMaxTracked + 500 {
		th.fail(strconv.Itoa(i), now)
	}
	if n := len(th.addrs); n > keyAuthMaxTracked {
		t.Fatalf("%d addresses tracked", n)
	}
}

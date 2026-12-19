package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
	"quick2api/internal/config"
	"quick2api/internal/convlog"
	"quick2api/internal/quick"
)

// sameErrorStreak is the pure tracker behind max_account_rotations and
// same_error_stop_count (docs/internal/gateway-ban-hardening-plan.md task 1):
// it decides, from one account's failing code, whether that failure must not
// be charged to the account (repeat) and whether the request should stop
// rotating altogether (stop).
func TestSameErrorStreak(t *testing.T) {
	t.Run("limit disabled never stops and never counts a repeat", func(t *testing.T) {
		tracked := ""
		seen := map[string]bool{}
		for i, acct := range []string{"a1", "a2", "a3"} {
			repeat, stop := sameErrorStreak(&tracked, seen, "service_error", acct, 0)
			if repeat || stop {
				t.Fatalf("account %d: repeat=%v stop=%v, want both false with limit=0", i, repeat, stop)
			}
		}
	})

	t.Run("exempt code never starts a streak", func(t *testing.T) {
		for _, code := range []string{"connect_failed", "connect_timeout", "auth_error", "stream_idle_timeout",
			"request_timeout", "soft_refusal", "tools_rejected", "stream_closed", "delivery_failure"} {
			tracked := ""
			seen := map[string]bool{}
			for _, acct := range []string{"a1", "a2", "a3"} {
				if repeat, stop := sameErrorStreak(&tracked, seen, code, acct, 2); repeat || stop {
					t.Fatalf("code %q: repeat=%v stop=%v on exempt code, want both false", code, repeat, stop)
				}
			}
		}
	})

	t.Run("same code on distinct accounts reaches the limit", func(t *testing.T) {
		tracked := ""
		seen := map[string]bool{}
		accounts := []string{"a1", "a2", "a3", "a4"}
		for i, acct := range accounts {
			repeat, stop := sameErrorStreak(&tracked, seen, "service_error", acct, 3)
			wantRepeat := i >= 1 // the 2nd distinct account onward
			wantStop := i >= 2   // the 3rd distinct account onward
			if repeat != wantRepeat || stop != wantStop {
				t.Fatalf("account %d (%s): repeat=%v stop=%v, want repeat=%v stop=%v", i, acct, repeat, stop, wantRepeat, wantStop)
			}
		}
	})

	t.Run("a different code resets the streak", func(t *testing.T) {
		tracked := ""
		seen := map[string]bool{}
		sameErrorStreak(&tracked, seen, "service_error", "a1", 2)
		if repeat, stop := sameErrorStreak(&tracked, seen, "service_error", "a2", 2); !stop {
			t.Fatalf("expected the streak to reach the limit of 2, repeat=%v stop=%v", repeat, stop)
		}
		// A third account with a different code starts a fresh streak.
		if repeat, stop := sameErrorStreak(&tracked, seen, "service_overloaded", "a3", 2); repeat || stop {
			t.Fatalf("a different code must not continue the old streak: repeat=%v stop=%v", repeat, stop)
		}
	})

	t.Run("the same account retried is not a new distinct account", func(t *testing.T) {
		tracked := ""
		seen := map[string]bool{}
		sameErrorStreak(&tracked, seen, "service_error", "a1", 2)
		if repeat, stop := sameErrorStreak(&tracked, seen, "service_error", "a1", 2); repeat || stop {
			t.Fatalf("the same account retried is not a new distinct account: repeat=%v stop=%v", repeat, stop)
		}
	})
}

// mayWaitForConnection must refuse to queue for a connection once this same
// attempt's own same-error fast stop (sameErrorAbort) has fired, even when
// an earlier, unrelated attempt in the same request set hitLimit: queueing
// resets the request's tried/rotation state and would otherwise carry a
// request that already earned a same_error stop on past it.
//
// This is a pure-logic test of the exact condition fixed in serveCompletion
// (internal/server/pipeline.go): constructing the equivalent end-to-end
// scenario (a connection-limit failure, then the identical repeating error
// on fresh accounts once a connection frees up) needs precise control over
// account cooldown timing and the connection-wait poll, which the existing
// test gateway stub has no deterministic way to drive; this function is the
// whole of the decision the fix changes, so testing it directly covers the
// behavior without that flakiness.
func TestMayWaitForConnectionRespectsSameErrorStop(t *testing.T) {
	for _, tc := range []struct {
		name                                                             string
		hitLimit, wasRotatable, refusedAgain, sameErrorAbort, capReached bool
		want                                                             bool
	}{
		{"no connection limit yet", false, true, false, false, false, false},
		{"ordinary wait, nothing else going on", true, true, false, false, false, true},
		{"same-error stop on this attempt wins over an earlier hitLimit", true, true, false, true, false, false},
		{"a non-rotatable error never waits", true, false, false, false, false, false},
		{"tools refused twice never waits", true, true, true, false, false, false},
		{"same-error stop together with a non-rotatable error", true, false, false, true, false, false},
		{"rotation cap reached wins over an earlier hitLimit", true, true, false, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mayWaitForConnection(tc.hitLimit, tc.wasRotatable, tc.refusedAgain, tc.sameErrorAbort, tc.capReached); got != tc.want {
				t.Fatalf("mayWaitForConnection(%v,%v,%v,%v,%v) = %v, want %v",
					tc.hitLimit, tc.wasRotatable, tc.refusedAgain, tc.sameErrorAbort, tc.capReached, got, tc.want)
			}
		})
	}
}

// With max_account_rotations capping distinct accounts below the pool size,
// a request that fails identically everywhere stops well short of the pool
// instead of rotating through every account (the behavior that let one
// request rotate through 200+ accounts in production).
func TestMaxAccountRotationsCapsDistinctAccounts(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2", "a3", "a4", "a5", "a6")
	cfg := *srv.conf()
	cfg.MaxAccountRotations = 2
	cfg.SameErrorStopCount = 0 // isolate the cap from the same-error check
	srv.cfg.Store(&cfg)
	stub.userInfoFailures, stub.userInfoStatus = 1000, http.StatusBadGateway

	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"code":"upstream_error"`) {
		t.Fatalf("got %d %s, want 502 upstream_error", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	calls := stub.userInfoCalls
	stub.mu.Unlock()
	if calls != 2 {
		t.Fatalf("expected exactly max_account_rotations (2) accounts tried, got %d user-info calls", calls)
	}
}

// max_account_rotations = 0 keeps the previous behavior: every account in
// the pool gets a turn (plus the one bonus retry a fully exhausted pool
// always got) before the request fails.
func TestMaxAccountRotationsZeroKeepsFullPool(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2", "a3", "a4", "a5")
	cfg := *srv.conf()
	cfg.MaxAccountRotations = 0
	cfg.SameErrorStopCount = 0
	srv.cfg.Store(&cfg)
	stub.userInfoFailures, stub.userInfoStatus = 1000, http.StatusBadGateway

	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("got %d %s, want 502", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	calls := stub.userInfoCalls
	stub.mu.Unlock()
	// 5 accounts rotated through, plus the one bonus retry once the whole
	// pool (not an artificial cap) is exhausted.
	if calls != 6 {
		t.Fatalf("expected the unlimited pool (5 accounts + 1 bonus retry = 6), got %d user-info calls", calls)
	}
}

// Once the identical request-level error has been reported by
// same_error_stop_count different accounts in a row, the request stops
// rotating and answers with that error instead of exhausting a much larger
// pool.
func TestSameErrorStopHaltsSessionSetupRotation(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2", "a3", "a4", "a5", "a6")
	cfg := *srv.conf()
	cfg.MaxAccountRotations = 0 // the pool (6) is well above the same-error limit
	cfg.SameErrorStopCount = 3
	srv.cfg.Store(&cfg)
	stub.userInfoFailures, stub.userInfoStatus = 1000, http.StatusBadGateway

	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"code":"upstream_error"`) {
		t.Fatalf("got %d %s, want 502 upstream_error", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	calls := stub.userInfoCalls
	stub.mu.Unlock()
	if calls != 3 {
		t.Fatalf("expected the same service_error on 3 accounts to stop rotation, got %d user-info calls", calls)
	}
}

// connect_failed is exempt from the same-error fast stop: another account's
// connection can succeed where this one's did not, so a low
// same_error_stop_count must not cut its rotation short. All accounts here
// point at an address nothing listens on, so every attempt fails the same
// way with no gateway stub involved.
func TestSameErrorExemptConnectFailureKeepsRotating(t *testing.T) {
	entries := make([]string, 0, 4)
	for _, id := range []string{"u1", "u2", "u3", "u4"} {
		entries = append(entries, `{"id":"`+id+`","tenant_url":"http://127.0.0.1:1","access_token":"token-`+id+`","access_token_expiry":2000000000}`)
	}
	dir := newAccountsDir(t, `{"accounts":[`+strings.Join(entries, ",")+`]}`)
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := quick.NewManager(store, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	cfg := config.Default()
	cfg.APIKeys = []string{"sk-test"}
	cfg.AccountsDir = dir
	cfg.MaxAccountRotations = 0
	cfg.SameErrorStopCount = 2 // deliberately lower than the pool size
	srv := New(cfg, store, manager)

	logDir := t.TempDir()
	requestLog, err := convlog.Open(logDir, 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer requestLog.Close()
	srv.SetConversationLog(requestLog)

	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"code":"upstream_error"`) {
		t.Fatalf("got %d %s, want 502 upstream_error", w.Code, w.Body.String())
	}
	requestLog.Flush()
	var sessions []string
	_ = filepath.WalkDir(filepath.Join(logDir, "sessions"), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && entry.Name() != "index.jsonl" {
			sessions = append(sessions, path)
		}
		return nil
	})
	if len(sessions) != 1 {
		t.Fatalf("expected one session file, got %v", sessions)
	}
	lines := readLogLines(t, sessions[0])
	attempts := linesOfType(lines, "attempt")
	// connect_failed must keep rotating past same_error_stop_count (2): all
	// 4 accounts, plus the one bonus retry once the whole pool is exhausted.
	if len(attempts) != 5 {
		t.Fatalf("expected 5 attempts (4 accounts + 1 bonus retry), got %d: %v", len(attempts), attempts)
	}
}

// Mid-stream service_error takes the same-account stale_conn retry first;
// that first account must still count toward the distinct-account same-error
// streak, so same_error_stop_count=3 stops after three distinct accounts
// (four dials: the first account is retried once on a fresh session), not
// four distinct accounts.
func TestSameErrorStopCountsFirstMidStreamServiceError(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2", "a3", "a4", "a5", "a6")
	cfg := *srv.conf()
	cfg.MaxAccountRotations = 0
	cfg.SameErrorStopCount = 3
	srv.cfg.Store(&cfg)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{"type": "error", "code": "service_error", "message": "boom"})
	}

	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"code":"service_error"`) {
		t.Fatalf("got %d %s, want 502 service_error", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	dials := stub.dials
	tokens := append([]string(nil), stub.tokens...)
	stub.mu.Unlock()
	seen := map[string]bool{}
	for _, tok := range tokens {
		seen[tok] = true
	}
	if len(seen) != 3 || dials != 4 {
		t.Fatalf("expected first stale_conn service_error to count, stopping after 3 distinct accounts (4 dials); got %d distinct / %d dials tokens=%v", len(seen), dials, tokens)
	}
}

// max_account_rotations caps distinct accounts: a same-account stale_conn
// retry must stay on the same account rather than silently consuming another
// distinct account against the cap.
func TestMaxAccountRotationsStaleRetryStaysOnSameAccount(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2", "a3", "a4")
	cfg := *srv.conf()
	cfg.MaxAccountRotations = 1
	cfg.SameErrorStopCount = 0
	srv.cfg.Store(&cfg)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{"type": "error", "code": "service_error", "message": "boom"})
	}

	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"code":"service_error"`) {
		t.Fatalf("got %d %s, want 502 service_error", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	tokens := append([]string(nil), stub.tokens...)
	stub.mu.Unlock()
	if len(tokens) != 2 {
		t.Fatalf("expected the initial attempt plus one same-account stale retry, got %d dials: %v", len(tokens), tokens)
	}
	if tokens[0] != tokens[1] {
		t.Fatalf("stale retry moved to another account under max_account_rotations=1: %v", tokens)
	}
}

// The same request-level error repeating mid-stream on different accounts
// also trips the same-error fast stop, not just a session-setup failure.
func TestSameErrorStopHaltsMidStreamRotation(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2", "a3", "a4", "a5", "a6")
	cfg := *srv.conf()
	cfg.MaxAccountRotations = 0
	cfg.SameErrorStopCount = 3
	srv.cfg.Store(&cfg)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{"type": "error", "code": "service_overloaded", "message": "overloaded"})
	}

	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"code":"service_overloaded"`) {
		t.Fatalf("got %d %s, want 502 service_overloaded", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	dials := stub.dials
	stub.mu.Unlock()
	if dials != 3 {
		t.Fatalf("expected the mid-stream service_overloaded to stop after 3 accounts, got %d dials", dials)
	}
}

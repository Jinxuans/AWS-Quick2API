package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
	"quick2api/internal/config"
	"quick2api/internal/convlog"
	"quick2api/internal/quick"
)

// attachRotationLog installs a conversation log for a request-rotation test
// and returns a reader for its rotation_summary diagnostic.
func attachRotationLog(t *testing.T, srv *Server) (string, *convlog.Logger) {
	t.Helper()
	logDir := t.TempDir()
	logger, err := convlog.Open(logDir, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(logger.Close)
	srv.SetConversationLog(logger)
	return logDir, logger
}

func rotationSummaryFor(t *testing.T, logDir string, logger *convlog.Logger, reqID string) (stop string, accounts float64) {
	t.Helper()
	logger.Flush()
	var sessions []string
	_ = filepath.WalkDir(filepath.Join(logDir, "sessions"), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && entry.Name() != "index.jsonl" {
			sessions = append(sessions, path)
		}
		return nil
	})
	if len(sessions) == 0 {
		t.Fatal("expected at least one session log")
	}
	found := false
	for _, session := range sessions {
		for _, line := range linesOfType(readLogLines(t, session), "diag") {
			if line["event"] != "rotation_summary" {
				continue
			}
			if reqID != "" {
				if got, _ := line["req"].(string); got != reqID {
					continue
				}
			}
			detail, _ := line["detail"].(map[string]any)
			stop, _ = detail["stop_reason"].(string)
			accounts, _ = detail["distinct_accounts"].(float64)
			found = true
			if reqID != "" {
				return stop, accounts
			}
		}
		if found {
			return stop, accounts
		}
	}
	t.Fatalf("no rotation_summary diagnostic recorded for req=%q", reqID)
	return "", 0
}

func rotationSummaryStop(t *testing.T, logDir string, logger *convlog.Logger) (stop string, accounts float64) {
	t.Helper()
	return rotationSummaryFor(t, logDir, logger, "")
}

// accountFailures reads an account's persisted decaying failure count after
// flushing the store's dirty runtime state.
func accountFailures(t *testing.T, srv *Server, id string) float64 {
	t.Helper()
	if _, err := srv.store.FlushState(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(srv.conf().AccountsDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(srv.conf().AccountsDir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var file struct {
			ID      string `json:"id"`
			Runtime struct {
				Failures float64 `json:"failures"`
			} `json:"runtime"`
		}
		if err := json.Unmarshal(data, &file); err != nil {
			continue
		}
		if file.ID == id {
			return file.Runtime.Failures
		}
	}
	t.Fatalf("account %s file not found in %s", id, srv.conf().AccountsDir)
	return 0
}

func rotationStopCount(srv *Server, reason string) int64 {
	srv.prom.mu.Lock()
	defer srv.prom.mu.Unlock()
	return srv.prom.rotationStops[reason]
}

// newRefreshableAccountsServer is newAccountsServer with credentials that
// can enter the refresh path, so SetReadOnly makes RefreshRejected fail.
func newRefreshableAccountsServer(t *testing.T, tenantURL string, ids ...string) *Server {
	t.Helper()
	entries := make([]string, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, `{"id":"`+id+`","tenant_url":"`+tenantURL+`","client_id":"cid","client_secret":"csec",`+
			`"access_token":"token-`+id+`","access_token_expiry":2000000000,"refresh_token":"refresh-`+id+`"}`)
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
	cfg.AdminAPIKeys = []string{"sk-test-admin"}
	cfg.AccountsDir = dir
	srv := New(cfg, store, manager)
	srv.keepAlive = 0
	return srv
}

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
		name                                                 string
		hitLimit, wasRotatable, refusedAgain, sameErrorAbort bool
		want                                                 bool
	}{
		{"no connection limit yet", false, true, false, false, false},
		{"ordinary wait, nothing else going on", true, true, false, false, true},
		{"same-error stop on this attempt wins over an earlier hitLimit", true, true, false, true, false},
		{"a non-rotatable error never waits", true, false, false, false, false},
		{"tools refused twice never waits", true, true, true, false, false},
		{"same-error stop together with a non-rotatable error", true, false, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mayWaitForConnection(tc.hitLimit, tc.wasRotatable, tc.refusedAgain, tc.sameErrorAbort); got != tc.want {
				t.Fatalf("mayWaitForConnection(%v,%v,%v,%v) = %v, want %v",
					tc.hitLimit, tc.wasRotatable, tc.refusedAgain, tc.sameErrorAbort, got, tc.want)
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
	if got := rotationStopCount(srv, "no_account"); got != 1 {
		t.Fatalf("rotation_stops{no_account} = %d, want 1", got)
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

// Mid-stream service_error is attributed with the shared stop-reason rules:
// the rotation cap stops it at the configured distinct-account count with
// rotation_cap, an uncapped pool exhaustion is no_account, and repeated
// cross-account system errors are not charged as later accounts' faults.
func TestMidStreamRotationCapStopsAndAttributes(t *testing.T) {
	cases := []struct {
		name          string
		maxRotations  int
		sameErrorStop int
		wantDistinct  int
		wantDials     int
		wantStop      string
	}{
		{"cap 1", 1, 0, 1, 2, "rotation_cap"},
		{"cap 2", 2, 0, 2, 3, "rotation_cap"},
		{"same error limit above cap", 2, 5, 2, 3, "rotation_cap"},
		{"cap equals pool size exhausted", 4, 0, 4, 5, "no_account"},
		{"uncapped pool exhausted", 0, 0, 4, 5, "no_account"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := newGatewayStub(t)
			srv := newAccountsServer(t, stub.srv.URL, "a1", "a2", "a3", "a4")
			cfg := *srv.conf()
			cfg.MaxAccountRotations = tc.maxRotations
			cfg.SameErrorStopCount = tc.sameErrorStop
			srv.cfg.Store(&cfg)
			logDir, logger := attachRotationLog(t, srv)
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
			for _, token := range tokens {
				seen[token] = true
			}
			if len(seen) != tc.wantDistinct {
				t.Fatalf("distinct accounts = %d, want %d (tokens=%v)", len(seen), tc.wantDistinct, tokens)
			}
			if dials != tc.wantDials {
				t.Fatalf("dials = %d, want %d (tokens=%v)", dials, tc.wantDials, tokens)
			}
			stop, accounts := rotationSummaryStop(t, logDir, logger)
			if stop != tc.wantStop {
				t.Fatalf("rotation_summary stop_reason = %q, want %q", stop, tc.wantStop)
			}
			if int(accounts) != tc.wantDistinct {
				t.Fatalf("rotation_summary distinct_accounts = %v, want %d", accounts, tc.wantDistinct)
			}
			if got := rotationStopCount(srv, tc.wantStop); got != 1 {
				t.Fatalf("rotation_stops{%s} = %d, want 1", tc.wantStop, got)
			}
			if got := rotationStopCount(srv, "other"); got != 0 {
				t.Fatalf("rotation_stops{other} = %d, want 0", got)
			}
			// The first account is charged for its own failures; later
			// distinct accounts hit by the same system error are not.
			firstID := strings.TrimPrefix(tokens[0], "token-")
			if got := accountFailures(t, srv, firstID); got <= 0 {
				t.Fatalf("first account %s failures = %v, want > 0", firstID, got)
			}
			for i := 1; i <= 4; i++ {
				id := "a" + strconv.Itoa(i)
				if id == firstID {
					continue
				}
				if got := accountFailures(t, srv, id); got != 0 {
					t.Fatalf("later or unattempted account %s failures = %v, want 0", id, got)
				}
			}
		})
	}
}

// A mid-stream usage_blocked stopped by the rotation cap keeps pumpTurn's
// 429 rate_limit_exceeded answer instead of turning into a 502.
func TestMidStreamUsageBlockedAtCapReturns429(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
	cfg := *srv.conf()
	cfg.MaxAccountRotations = 1
	cfg.SameErrorStopCount = 0
	srv.cfg.Store(&cfg)
	logDir, logger := attachRotationLog(t, srv)
	const notice = "You've reached your usage limit. Check your profile for details."
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, notice) }

	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), `"code":"rate_limit_exceeded"`) {
		t.Fatalf("got %d %s, want 429 rate_limit_exceeded", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	tokens := append([]string(nil), stub.tokens...)
	stub.mu.Unlock()
	if len(tokens) != 1 {
		t.Fatalf("capped usage_blocked dialed %v, want one account only", tokens)
	}
	if stop, _ := rotationSummaryStop(t, logDir, logger); stop != "rotation_cap" {
		t.Fatalf("rotation_summary stop_reason = %q, want rotation_cap", stop)
	}
	if rotationStopCount(srv, "rotation_cap") != 1 || rotationStopCount(srv, "other") != 0 {
		t.Fatalf("rotation stops = rotation_cap:%d other:%d", rotationStopCount(srv, "rotation_cap"), rotationStopCount(srv, "other"))
	}
}

// A failed token refresh mid-stream honors max_account_rotations: once the
// last allowed distinct account's refresh fails, the request terminates with
// that failure instead of rotating to a new account.
func TestAuthRefreshFailureStopsAtRotationCap(t *testing.T) {
	for _, max := range []int{1, 2} {
		t.Run("max="+strconv.Itoa(max), func(t *testing.T) {
			stub := newGatewayStub(t)
			srv := newRefreshableAccountsServer(t, stub.srv.URL, "a1", "a2", "a3", "a4")
			cfg := *srv.conf()
			cfg.MaxAccountRotations = max
			cfg.SameErrorStopCount = 0
			srv.cfg.Store(&cfg)
			logDir, logger := attachRotationLog(t, srv)
			stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
				_ = emitGatewayFrame(ws, map[string]any{"type": "error", "code": "auth_error", "message": "ExpiredToken"})
			}
			// Read-only makes RefreshRejected fail deterministically without
			// touching a real OIDC endpoint.
			if _, err := srv.store.SetReadOnly(); err != nil {
				t.Fatal(err)
			}

			w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
			if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"code":"upstream_error"`) {
				t.Fatalf("got %d %s, want 502 upstream_error", w.Code, w.Body.String())
			}
			stub.mu.Lock()
			dials := stub.dials
			tokens := append([]string(nil), stub.tokens...)
			stub.mu.Unlock()
			seen := map[string]bool{}
			for _, token := range tokens {
				seen[token] = true
			}
			if len(seen) != max || dials != max {
				t.Fatalf("distinct accounts=%d dials=%d tokens=%v, want max %d", len(seen), dials, tokens, max)
			}
			stop, accounts := rotationSummaryStop(t, logDir, logger)
			if stop != "rotation_cap" || int(accounts) != max {
				t.Fatalf("rotation_summary stop=%q accounts=%v, want rotation_cap/%d", stop, accounts, max)
			}
			if rotationStopCount(srv, "rotation_cap") != 1 || rotationStopCount(srv, "other") != 0 {
				t.Fatalf("rotation stops = rotation_cap:%d other:%d", rotationStopCount(srv, "rotation_cap"), rotationStopCount(srv, "other"))
			}
		})
	}
}

// Reaching max_account_rotations still allows a connection-limit wait; once
// a connection is free the retry stays on the already-attempted account, and
// if the wait runs out the request answers 429 without trying a new account.
func TestSetupConnectionLimitWaitsAtRotationCap(t *testing.T) {
	for _, tc := range []struct {
		name           string
		connectionWait time.Duration
		wantStatus     int
		wantStop       string
	}{
		{"connection released retries same account", 2 * time.Second, http.StatusOK, "ok"},
		{"wait timeout answers 429 without another account", 400 * time.Millisecond, http.StatusTooManyRequests, "rotation_cap"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newGatewayStub(t)
			srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
			cfg := *srv.conf()
			cfg.MaxAccountRotations = 1
			cfg.SameErrorStopCount = 0
			srv.cfg.Store(&cfg)
			srv.connectionWait = tc.connectionWait
			logDir, logger := attachRotationLog(t, srv)
			if _, _, err := srv.store.SetAccountDisabled("a2", true); err != nil {
				t.Fatal(err)
			}
			srv.manager.SetMaxConnectionsPerAccount(2)
			holderStarted := make(chan struct{})
			holderRelease := make(chan struct{})
			stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
				text, _ := payload["text"].(string)
				if strings.Contains(text, "hold") {
					close(holderStarted)
					<-holderRelease
					complete(ws, "held")
					return
				}
				complete(ws, "ok")
			}
			holderResult := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				holderResult <- postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hold"}]}`)
			}()
			select {
			case <-holderStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("holder request never acquired a connection")
			}
			stub.mu.Lock()
			stub.rejectDials = 1
			stub.mu.Unlock()
			waiting := make(chan struct{})
			var waitFired atomic.Bool
			srv.onConnectionWait = func() {
				if waitFired.CompareAndSwap(false, true) {
					close(waiting)
				}
			}
			targetResult := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				targetResult <- postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"target"}]}`)
			}()
			select {
			case <-waiting:
			case <-time.After(5 * time.Second):
				t.Fatal("request never queued for a connection")
			}
			// Make a second account available while the request waits: the
			// capped retry must still stay on the attempted account.
			if _, _, err := srv.store.SetAccountDisabled("a2", false); err != nil {
				t.Fatal(err)
			}
			var holderClosed atomic.Bool
			releaseHolder := func() {
				if holderClosed.CompareAndSwap(false, true) {
					close(holderRelease)
				}
			}
			defer releaseHolder()
			if tc.wantStatus == http.StatusOK {
				releaseHolder()
			}

			var w *httptest.ResponseRecorder
			select {
			case w = <-targetResult:
			case <-time.After(10 * time.Second):
				t.Fatal("target request did not finish")
			}
			if w.Code != tc.wantStatus {
				t.Fatalf("target status = %d %s, want %d", w.Code, w.Body.String(), tc.wantStatus)
			}
			stub.mu.Lock()
			tokens := append([]string(nil), stub.tokens...)
			stub.mu.Unlock()
			for _, token := range tokens {
				if token != "token-a1" {
					t.Fatalf("capped connection wait used %v, want only token-a1", tokens)
				}
			}
			stop, accounts := rotationSummaryFor(t, logDir, logger, w.Header().Get("X-Request-Id"))
			if stop != tc.wantStop || int(accounts) != 1 {
				t.Fatalf("rotation_summary stop=%q accounts=%v, want %s/1", stop, accounts, tc.wantStop)
			}
			releaseHolder()
			select {
			case <-holderResult:
			case <-time.After(5 * time.Second):
				t.Fatal("holder request did not finish")
			}
		})
	}
}

// A pinned same-account retry whose account became saturated falls back to
// another free account only while the rotation cap allows it; at the cap it
// must not reach the free other account.
func TestPinnedStaleRetrySaturatedAccountFallback(t *testing.T) {
	for _, tc := range []struct {
		name         string
		maxRotations int
		wantStatus   int
		wantStop     string
		wantFallback bool
	}{
		{"below cap falls back", 0, http.StatusOK, "ok", true},
		{"at cap does not exceed", 1, http.StatusTooManyRequests, "rotation_cap", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newGatewayStub(t)
			srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
			cfg := *srv.conf()
			cfg.MaxAccountRotations = tc.maxRotations
			cfg.SameErrorStopCount = 0
			srv.cfg.Store(&cfg)
			if tc.maxRotations > 0 {
				srv.connectionWait = 400 * time.Millisecond
			}
			logDir, logger := attachRotationLog(t, srv)
			if _, _, err := srv.store.SetAccountDisabled("a2", true); err != nil {
				t.Fatal(err)
			}
			srv.manager.SetMaxConnectionsPerAccount(3)

			targetInUser := make(chan struct{})
			proceed := make(chan struct{})
			holderStarted := make(chan struct{}, 2)
			holderRelease := make(chan struct{})
			var targetTurns atomic.Int32
			stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
				text, _ := payload["text"].(string)
				if strings.Contains(text, "hold") {
					holderStarted <- struct{}{}
					<-holderRelease
					complete(ws, "held")
					return
				}
				if targetTurns.Add(1) == 1 {
					close(targetInUser)
					<-proceed
					_ = emitGatewayFrame(ws, map[string]any{"type": "error", "code": "service_error", "message": "boom"})
					return
				}
				complete(ws, "ok")
			}

			targetResult := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				targetResult <- postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"target"}]}`)
			}()
			select {
			case <-targetInUser:
			case <-time.After(5 * time.Second):
				t.Fatal("target request never reached the upstream turn")
			}
			holderResults := make(chan *httptest.ResponseRecorder, 2)
			for range 2 {
				go func() {
					holderResults <- postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hold"}]}`)
				}()
			}
			for range 2 {
				select {
				case <-holderStarted:
				case <-time.After(5 * time.Second):
					t.Fatal("holder request never acquired a connection")
				}
			}
			// The two holders plus the target occupy a1; capping the account
			// at two leaves it saturated even after the target closes.
			srv.manager.SetMaxConnectionsPerAccount(2)
			if _, _, err := srv.store.SetAccountDisabled("a2", false); err != nil {
				t.Fatal(err)
			}
			close(proceed)
			var holderClosed atomic.Bool
			releaseHolders := func() {
				if holderClosed.CompareAndSwap(false, true) {
					close(holderRelease)
				}
			}
			defer releaseHolders()

			var w *httptest.ResponseRecorder
			select {
			case w = <-targetResult:
			case <-time.After(10 * time.Second):
				t.Fatal("target request did not finish")
			}
			if w.Code != tc.wantStatus {
				t.Fatalf("target status = %d %s, want %d", w.Code, w.Body.String(), tc.wantStatus)
			}
			stub.mu.Lock()
			tokens := append([]string(nil), stub.tokens...)
			stub.mu.Unlock()
			sawA2 := false
			for _, token := range tokens {
				if token == "token-a2" {
					sawA2 = true
				}
			}
			if sawA2 != tc.wantFallback {
				t.Fatalf("saw token-a2 = %v, want %v (tokens=%v)", sawA2, tc.wantFallback, tokens)
			}
			stop, _ := rotationSummaryFor(t, logDir, logger, w.Header().Get("X-Request-Id"))
			if stop != tc.wantStop {
				t.Fatalf("rotation_summary stop_reason = %q, want %q", stop, tc.wantStop)
			}
			releaseHolders()
			for range 2 {
				select {
				case <-holderResults:
				case <-time.After(5 * time.Second):
					t.Fatal("holder request did not finish")
				}
			}
		})
	}
}

// A bonus retry after exhausting the whole pool must stay within the
// accounts this request already attempted, even when the pool grew (or
// another account became available) meanwhile.
func TestBonusRetryStaysWithinAttemptedAccounts(t *testing.T) {
	t.Run("does not draw a newly added account", func(t *testing.T) {
		stub := newGatewayStub(t)
		srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
		cfg := *srv.conf()
		cfg.MaxAccountRotations = 2
		cfg.SameErrorStopCount = 0
		srv.cfg.Store(&cfg)
		logDir, logger := attachRotationLog(t, srv)
		stub.userInfoFailures, stub.userInfoStatus = 2, http.StatusBadGateway
		stub.onUserInfo = func(call int) {
			if call != 2 {
				return
			}
			if _, _, err := auth.UpsertAccounts(srv.conf().AccountsDir, []auth.Account{{
				ID: "a3", TenantURL: stub.srv.URL, AccessToken: "token-a3", AccessTokenExpiry: 2000000000,
			}}); err != nil {
				t.Errorf("upsert a3: %v", err)
			}
			if _, err := srv.store.Reload(); err != nil {
				t.Errorf("reload: %v", err)
			}
			for _, id := range []string{"a1", "a2"} {
				if _, _, err := srv.store.SetAccountDisabled(id, true); err != nil {
					t.Errorf("disable %s: %v", id, err)
				}
			}
		}
		stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "ok") }

		w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
		if w.Code != http.StatusBadGateway {
			t.Fatalf("got %d %s, want 502", w.Code, w.Body.String())
		}
		stub.mu.Lock()
		calls := stub.userInfoCalls
		stub.mu.Unlock()
		if calls != 2 {
			t.Fatalf("user-info calls = %d, want 2 (only a1 and a2 attempted, never a3)", calls)
		}
		stop, accounts := rotationSummaryStop(t, logDir, logger)
		if stop != "rotation_cap" || int(accounts) != 2 {
			t.Fatalf("rotation_summary stop=%q accounts=%v, want rotation_cap/2", stop, accounts)
		}
	})

	t.Run("bonus retry retries the attempted account", func(t *testing.T) {
		stub := newGatewayStub(t)
		srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
		cfg := *srv.conf()
		cfg.MaxAccountRotations = 2
		cfg.SameErrorStopCount = 0
		srv.cfg.Store(&cfg)
		stub.userInfoFailures, stub.userInfoStatus = 2, http.StatusBadGateway
		stub.onUserInfo = func(call int) {
			if call != 2 {
				return
			}
			if _, _, err := auth.UpsertAccounts(srv.conf().AccountsDir, []auth.Account{{
				ID: "a3", TenantURL: stub.srv.URL, AccessToken: "token-a3", AccessTokenExpiry: 2000000000,
			}}); err != nil {
				t.Errorf("upsert a3: %v", err)
			}
			if _, err := srv.store.Reload(); err != nil {
				t.Errorf("reload: %v", err)
			}
		}
		stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "ok") }

		w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
		if w.Code != http.StatusOK {
			t.Fatalf("got %d %s, want 200", w.Code, w.Body.String())
		}
		stub.mu.Lock()
		calls := stub.userInfoCalls
		tokens := append([]string(nil), stub.tokens...)
		stub.mu.Unlock()
		if calls != 3 {
			t.Fatalf("user-info calls = %d, want 3 (a1, a2, then bonus retry on an attempted account)", calls)
		}
		if len(tokens) != 1 || (tokens[0] != "token-a1" && tokens[0] != "token-a2") {
			t.Fatalf("bonus retry dialed %v, want only an attempted account (not token-a3)", tokens)
		}
	})
}

// Raw Quick transient codes classifyErrorFrame leaves as their own code stay
// exempt from same_error_stop_count, while system-level raw codes remain
// tracked. Case and surrounding whitespace do not split a streak.
func TestSameErrorClassificationNormalization(t *testing.T) {
	for _, code := range []string{"timeout", "stream_interrupted", "buffered_stream_exhausted", "permissionwritefailure"} {
		if !sameErrorExempt(code) {
			t.Fatalf("raw Quick code %q must be exempt", code)
		}
		tracked := ""
		seen := map[string]bool{}
		for _, acct := range []string{"a1", "a2", "a3"} {
			if repeat, stop := sameErrorStreak(&tracked, seen, code, acct, 2); repeat || stop {
				t.Fatalf("raw code %q: repeat=%v stop=%v, want both false", code, repeat, stop)
			}
		}
	}
	for _, code := range []string{"service_error", "service_overloaded", "internalserverexception", "serviceunavailableexception"} {
		if sameErrorExempt(code) {
			t.Fatalf("system-level code %q must not be exempt", code)
		}
	}
	tracked := ""
	seen := map[string]bool{}
	if repeat, stop := sameErrorStreak(&tracked, seen, " Service_Error ", "a1", 2); repeat || stop {
		t.Fatalf("first Service_Error repeat=%v stop=%v", repeat, stop)
	}
	if repeat, stop := sameErrorStreak(&tracked, seen, "service_error", "a2", 2); !repeat || !stop {
		t.Fatalf("case variant must continue the streak: repeat=%v stop=%v", repeat, stop)
	}

	// Cross-account fault suppression works even when same_error_stop_count
	// is disabled (0), while the same account retried keeps charging.
	faultCode := ""
	faultSeen := map[string]bool{}
	if accountFaultRepeat(&faultCode, faultSeen, "Service_Error", "a1") {
		t.Fatal("first account must be charged")
	}
	if accountFaultRepeat(&faultCode, faultSeen, "service_error", "a1") {
		t.Fatal("same account retried is not a cross-account repeat")
	}
	if !accountFaultRepeat(&faultCode, faultSeen, "service_error", "a2") {
		t.Fatal("second distinct account must not be charged again")
	}
}

func TestRotationStopReasonPriority(t *testing.T) {
	base := rotationStopInput{
		sameError: true, noAccount: true, capReached: true, untriedAvail: true, rotatableFail: true, clientGone: true, code: "service_error",
	}
	if got := rotationStopReason(base); got != "same_error" {
		t.Fatalf("stop = %q, want same_error", got)
	}
	base.sameError = false
	if got := rotationStopReason(base); got != "rotation_cap" {
		t.Fatalf("cap with untried available account stop = %q, want rotation_cap", got)
	}
	base.untriedAvail = false
	if got := rotationStopReason(base); got != "no_account" {
		t.Fatalf("exhausted pool stop = %q, want no_account", got)
	}
	base.noAccount = false
	base.capReached = false
	if got := rotationStopReason(base); got != "client_gone" {
		t.Fatalf("stop = %q, want client_gone", got)
	}
	base.clientGone = false
	if got := rotationStopReason(base); got != "service_error" {
		t.Fatalf("stop = %q, want service_error", got)
	}
}

// Raw Quick codes that a fresh session or account may resolve must not trip
// same_error_stop_count even when the configured limit is below the pool size.
func TestSameErrorStopRawQuickCodesNotFastStopped(t *testing.T) {
	for _, code := range []string{"timeout", "stream_interrupted", "buffered_stream_exhausted", "permissionwritefailure"} {
		t.Run(code, func(t *testing.T) {
			stub := newGatewayStub(t)
			srv := newAccountsServer(t, stub.srv.URL, "a1", "a2", "a3")
			cfg := *srv.conf()
			cfg.MaxAccountRotations = 0
			cfg.SameErrorStopCount = 2
			srv.cfg.Store(&cfg)
			stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
				_ = emitGatewayFrame(ws, map[string]any{"type": "error", "code": code, "message": "transient"})
			}
			w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
			if w.Code != http.StatusBadGateway {
				t.Fatalf("got %d %s, want 502", w.Code, w.Body.String())
			}
			if got := rotationStopCount(srv, "same_error"); got != 0 {
				t.Fatalf("raw code %q triggered same_error stop %d times", code, got)
			}
		})
	}
}

// Case variants of the same system error across accounts share one streak
// and reach same_error_stop_count.
func TestSameErrorStopCaseInsensitiveAcrossAccounts(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2", "a3")
	cfg := *srv.conf()
	cfg.MaxAccountRotations = 0
	cfg.SameErrorStopCount = 2
	srv.cfg.Store(&cfg)
	logDir, logger := attachRotationLog(t, srv)
	var turns atomic.Int32
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		code := "Service_Error"
		if turns.Add(1) >= 3 {
			code = "service_error"
		}
		_ = emitGatewayFrame(ws, map[string]any{"type": "error", "code": code, "message": "boom"})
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
	for _, token := range tokens {
		seen[token] = true
	}
	if len(seen) != 2 || dials != 3 {
		t.Fatalf("distinct accounts=%d dials=%d tokens=%v, want 2 distinct and 3 dials (one stale retry)", len(seen), dials, tokens)
	}
	if got := rotationStopCount(srv, "same_error"); got != 1 {
		t.Fatalf("rotation_stops{same_error} = %d, want 1", got)
	}
	if stop, _ := rotationSummaryStop(t, logDir, logger); stop != "same_error" {
		t.Fatalf("rotation_summary stop_reason = %q, want same_error", stop)
	}
}

func turnEndErrorFor(t *testing.T, logDir string, logger *convlog.Logger, reqID string) (code, msg string) {
	t.Helper()
	logger.Flush()
	var sessions []string
	_ = filepath.WalkDir(filepath.Join(logDir, "sessions"), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && entry.Name() != "index.jsonl" {
			sessions = append(sessions, path)
		}
		return nil
	})
	for _, session := range sessions {
		for _, line := range linesOfType(readLogLines(t, session), "turn_end") {
			if got, _ := line["req"].(string); reqID != "" && got != reqID {
				continue
			}
			if failure, ok := line["error"].(map[string]any); ok {
				code, _ = failure["code"].(string)
				msg, _ = failure["msg"].(string)
				return code, msg
			}
		}
	}
	t.Fatalf("no turn_end error recorded for req=%q", reqID)
	return "", ""
}

// Client mistakes and guardrail stops are terminal answers, not rotating
// system errors: same_error_stop_count=1 must not attribute them to
// same_error.
func TestTerminalClientAndGuardrailErrorsNotSameError(t *testing.T) {
	cases := []struct {
		name         string
		rawCode      string
		wantStatus   int
		wantBodyCode string
		wantStop     string
	}{
		{"context overflow", "context_overflow", http.StatusBadRequest, "context_length_exceeded", "context_length_exceeded"},
		{"content filter", "content_filtered", http.StatusBadRequest, "content_filter", "content_filter"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := newGatewayStub(t)
			srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
			cfg := *srv.conf()
			cfg.MaxAccountRotations = 1
			cfg.SameErrorStopCount = 1
			srv.cfg.Store(&cfg)
			logDir, logger := attachRotationLog(t, srv)
			stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
				_ = emitGatewayFrame(ws, map[string]any{"type": "error", "code": tc.rawCode, "message": "terminal"})
			}
			w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
			if w.Code != tc.wantStatus || !strings.Contains(w.Body.String(), `"code":"`+tc.wantBodyCode+`"`) {
				t.Fatalf("got %d %s, want %d %s", w.Code, w.Body.String(), tc.wantStatus, tc.wantBodyCode)
			}
			stop, _ := rotationSummaryStop(t, logDir, logger)
			if stop != tc.wantStop {
				t.Fatalf("rotation_summary stop_reason = %q, want %q", stop, tc.wantStop)
			}
			if got := rotationStopCount(srv, "same_error"); got != 0 {
				t.Fatalf("rotation_stops{same_error} = %d, want 0", got)
			}
		})
	}
}

// A rotateBlocked terminal system error is still tracked: with
// same_error_stop_count=1 it stops as same_error even though it came from
// pumpTurn's terminal path rather than a rotate directive.
func TestTerminalRotateBlockedServiceErrorStillSameError(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
	cfg := *srv.conf()
	cfg.MaxAccountRotations = 1
	cfg.SameErrorStopCount = 1
	srv.cfg.Store(&cfg)
	logDir, logger := attachRotationLog(t, srv)
	var turns atomic.Int32
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		if turns.Add(1) == 1 {
			// Exempt transient retried on the same account once.
			_ = emitGatewayFrame(ws, map[string]any{"type": "error", "code": "timeout", "message": "slow"})
			return
		}
		_ = emitGatewayFrame(ws, map[string]any{"type": "error", "code": "service_error", "message": "boom"})
	}
	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"code":"service_error"`) {
		t.Fatalf("got %d %s, want 502 service_error", w.Code, w.Body.String())
	}
	stop, _ := rotationSummaryStop(t, logDir, logger)
	if stop != "same_error" {
		t.Fatalf("rotation_summary stop_reason = %q, want same_error", stop)
	}
	if got := rotationStopCount(srv, "same_error"); got != 1 {
		t.Fatalf("rotation_stops{same_error} = %d, want 1", got)
	}
}

// When the cap restricts picks to an attempted account that became
// unavailable while another untried account is still available, the stop
// reason is rotation_cap, not no_account.
func TestCapLimitedAllCoolingDownIsRotationCap(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
	cfg := *srv.conf()
	cfg.MaxAccountRotations = 1
	cfg.SameErrorStopCount = 0
	srv.cfg.Store(&cfg)
	srv.connectionWait = 400 * time.Millisecond
	logDir, logger := attachRotationLog(t, srv)
	if _, _, err := srv.store.SetAccountDisabled("a2", true); err != nil {
		t.Fatal(err)
	}
	srv.manager.SetMaxConnectionsPerAccount(2)
	holderStarted := make(chan struct{})
	holderRelease := make(chan struct{})
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		text, _ := payload["text"].(string)
		if strings.Contains(text, "hold") {
			close(holderStarted)
			<-holderRelease
			complete(ws, "held")
			return
		}
		complete(ws, "ok")
	}
	holderResult := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		holderResult <- postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hold"}]}`)
	}()
	select {
	case <-holderStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("holder request never acquired a connection")
	}
	stub.mu.Lock()
	stub.rejectDials = 1
	stub.mu.Unlock()
	waiting := make(chan struct{})
	var waitFired atomic.Bool
	srv.onConnectionWait = func() {
		if !waitFired.CompareAndSwap(false, true) {
			return
		}
		// The attempted account becomes unavailable while another untried
		// account is available.
		if _, _, err := srv.store.SetAccountDisabled("a1", true); err != nil {
			t.Errorf("disable a1: %v", err)
		}
		if _, _, err := srv.store.SetAccountDisabled("a2", false); err != nil {
			t.Errorf("enable a2: %v", err)
		}
		close(waiting)
	}
	targetResult := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		targetResult <- postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"target"}]}`)
	}()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("request never queued for a connection")
	}
	var w *httptest.ResponseRecorder
	select {
	case w = <-targetResult:
	case <-time.After(10 * time.Second):
		t.Fatal("target request did not finish")
	}
	close(holderRelease)
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), `"code":"rate_limit_exceeded"`) {
		t.Fatalf("got %d %s, want 429 rate_limit_exceeded", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	tokens := append([]string(nil), stub.tokens...)
	stub.mu.Unlock()
	for _, token := range tokens {
		if token != "token-a1" {
			t.Fatalf("capped request reached %v, want only token-a1", tokens)
		}
	}
	stop, accounts := rotationSummaryFor(t, logDir, logger, w.Header().Get("X-Request-Id"))
	if stop != "rotation_cap" || int(accounts) != 1 {
		t.Fatalf("rotation_summary stop=%q accounts=%v, want rotation_cap/1", stop, accounts)
	}
	select {
	case <-holderResult:
	case <-time.After(5 * time.Second):
		t.Fatal("holder request did not finish")
	}
}

// The setup failure's raw text comes from the final failure, not an earlier
// account's error kept in lastRotateErr.
func TestSetupFailureRawUsesLastAttemptError(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2", "a3")
	cfg := *srv.conf()
	cfg.MaxAccountRotations = 2
	cfg.SameErrorStopCount = 0
	srv.cfg.Store(&cfg)
	logDir, logger := attachRotationLog(t, srv)
	stub.userInfoFailures = 1000
	stub.onUserInfo = func(call int) {
		status := http.StatusBadGateway
		if call >= 2 {
			status = http.StatusServiceUnavailable
		}
		stub.mu.Lock()
		stub.userInfoStatus = status
		stub.mu.Unlock()
	}
	w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), `"code":"upstream_error"`) {
		t.Fatalf("got %d %s, want 502 upstream_error", w.Code, w.Body.String())
	}
	stub.mu.Lock()
	calls := stub.userInfoCalls
	stub.mu.Unlock()
	if calls != 2 {
		t.Fatalf("user-info calls = %d, want 2", calls)
	}
	code, msg := turnEndErrorFor(t, logDir, logger, w.Header().Get("X-Request-Id"))
	if code != "upstream_error" || !strings.Contains(msg, "(503)") || strings.Contains(msg, "(502)") {
		t.Fatalf("turn_end error = code %q msg %q, want final 503 failure only", code, msg)
	}
}

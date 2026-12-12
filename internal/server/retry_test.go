package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
	"quick2api/internal/config"
	"quick2api/internal/quick"
)

// newAccountsServer serves the stub gateway through one account per id.
func newAccountsServer(t *testing.T, tenantURL string, ids ...string) *Server {
	t.Helper()
	entries := make([]string, 0, len(ids))
	for _, id := range ids {
		entries = append(entries, `{"id":"`+id+`","tenant_url":"`+tenantURL+`","access_token":"token-`+id+`","access_token_expiry":2000000000}`)
	}
	dir := newAccountsDir(t, `{"accounts":[`+strings.Join(entries, ",")+`]}`)
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := quick.NewManager(store, "QUICK_WORK_DESKTOP_WINDOWS", true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	cfg := config.Default()
	cfg.APIKeys = []string{"sk-test"}
	cfg.AdminAPIKeys = []string{"sk-test-admin"}
	cfg.SSEKeepAliveSec = -1
	cfg.AccountsDir = dir
	return New(cfg, store, manager)
}

func postAPI(srv *Server, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer sk-test")
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, req)
	return recorder
}

func complete(ws *websocket.Conn, text string) {
	_ = emitGatewayFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": text}})
}

func deliveryFailure(ws *websocket.Conn) {
	_ = emitGatewayFrame(ws, map[string]any{"type": "error", "code": "InternalFailure", "message": "Failed to deliver message to agent"})
}

// A keep-alive comment commits the stream's headers but shows the client no
// content, so a transient upstream failure after it must still be retried.
// The retry must not close the account's other pooled conversations.
func TestStreamRetriesAfterKeepAliveAndKeepsSiblingSessions(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	srv.conf().SSEKeepAliveSec = 1
	var bTurns atomic.Int32
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		switch payload["text"] {
		case "a1":
			complete(ws, "A one")
		case "a2":
			complete(ws, "A two")
		case "b":
			if bTurns.Add(1) == 1 {
				time.Sleep(1300 * time.Millisecond) // past the first keep-alive tick
				deliveryFailure(ws)
				return
			}
			_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "hello"}})
			complete(ws, "hello")
		}
	}

	if first := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"a1"}]}`); first.Code != http.StatusOK {
		t.Fatalf("conversation A failed: %d %s", first.Code, first.Body.String())
	}
	stream := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","stream":true,"messages":[{"role":"user","content":"b"}]}`)
	body := stream.Body.String()
	if stream.Code != http.StatusOK || !strings.HasPrefix(body, ": keep-alive") {
		t.Fatalf("expected a stream that began with a keep-alive: %d %q", stream.Code, body)
	}
	if strings.Contains(body, `"error"`) || strings.Count(body, "data: [DONE]") != 1 || !strings.Contains(body, `"content":"hello"`) {
		t.Fatalf("the retried attempt must complete the stream cleanly:\n%s", body)
	}
	if bTurns.Load() != 2 {
		t.Fatalf("expected one retry of the failed turn, got %d turns", bTurns.Load())
	}

	second := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[
		{"role":"user","content":"a1"},{"role":"assistant","content":"A one"},{"role":"user","content":"a2"}]}`)
	if second.Code != http.StatusOK || !strings.Contains(second.Body.String(), "A two") {
		t.Fatalf("conversation A's second turn failed: %d %s", second.Code, second.Body.String())
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.dials != 3 {
		t.Fatalf("expected dials for A, B and B's retry only, A's session reused; got %d dials", stub.dials)
	}
}

// A rate limit while opening a session cools the account down and moves the
// request to another account; later requests skip the cooled account.
func TestSetupRateLimitRotatesAndCoolsDownAccount(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "ok") }
	stub.userInfoFailures = 1
	stub.userInfoStatus = http.StatusTooManyRequests

	if first := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"one"}]}`); first.Code != http.StatusOK {
		t.Fatalf("the request must succeed on the second account: %d %s", first.Code, first.Body.String())
	}
	var limited, healthy []string
	for _, status := range srv.store.Statuses() {
		if status.CooldownRemainingSec > 0 {
			limited = append(limited, status.ID)
		} else {
			healthy = append(healthy, status.ID)
		}
	}
	if len(limited) != 1 || len(healthy) != 1 {
		t.Fatalf("exactly the rate-limited account must cool down: limited=%v healthy=%v", limited, healthy)
	}

	// A new conversation lands on the healthy account without another failure.
	stub.mu.Lock()
	dials := stub.dials
	stub.mu.Unlock()
	if next := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"two"}]}`); next.Code != http.StatusOK {
		t.Fatalf("the healthy account must serve the next request: %d %s", next.Code, next.Body.String())
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.dials != dials+1 {
		t.Fatalf("expected one dial for the next request, got %d", stub.dials-dials)
	}
}

// Quick can send a quota notice through the same reply frames as assistant text.
func TestUsageNoticeAppliesCooldown(t *testing.T) {
	const notice = "You've reached your usage limit. Check your profile for details."
	for _, tc := range []struct {
		name   string
		stream bool
		staged bool
		ids    []string
	}{
		{name: "snapshot rotates", ids: []string{"a1", "a2"}},
		{name: "split notice rotates before stream output", stream: true, ids: []string{"a1", "a2"}},
		{name: "only account exhausted", ids: []string{"a1"}},
		{name: "staging acknowledgement reports quota", staged: true, ids: []string{"a1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newGatewayStub(t)
			srv := newAccountsServer(t, stub.srv.URL, tc.ids...)
			var turns atomic.Int32
			stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
				if turns.Add(1) != 1 {
					complete(ws, "healthy reply")
					return
				}
				if tc.stream {
					for _, delta := range []string{notice[:18], notice[18:]} {
						_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": delta}})
					}
					_ = emitGatewayFrame(ws, map[string]any{"type": "text_complete", "payload": map[string]any{"text": notice}})
				}
				complete(ws, notice)
			}

			text := "one"
			if tc.staged {
				text = strings.Repeat("a", quick.MaxInnerUserMessageBytes)
			}
			body := `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"` + text + `"}]}`
			if tc.stream {
				body = strings.Replace(body, `{`, `{"stream":true,`, 1)
			}
			first := postAPI(srv, "/v1/chat/completions", body)
			if len(tc.ids) > 1 {
				if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "healthy reply") || strings.Contains(first.Body.String(), "You've reached") {
					t.Fatalf("expected only the healthy account's reply, got %d %s", first.Code, first.Body.String())
				}
			} else if first.Code != http.StatusTooManyRequests || !strings.Contains(first.Body.String(), `"code":"rate_limit_exceeded"`) {
				t.Fatalf("expected a quota error, got %d %s", first.Code, first.Body.String())
			}
			// Selection is a weighted draw, so either account may take the first turn.
			var cooled []string
			for _, status := range srv.store.Statuses() {
				if status.CooldownKind == auth.CooldownSessionQuota && status.CooldownRemainingSec > 0 {
					cooled = append(cooled, status.ID)
				}
			}
			if len(cooled) != 1 {
				t.Fatalf("expected exactly the exhausted account to cool down, cooled=%v", cooled)
			}

			next := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"two"}]}`)
			if len(tc.ids) == 1 {
				if next.Code != http.StatusTooManyRequests || turns.Load() != 1 {
					t.Fatalf("expected no new turn on the exhausted account, got %d after %d turns", next.Code, turns.Load())
				}
			} else if next.Code != http.StatusOK || !strings.Contains(next.Body.String(), "healthy reply") || turns.Load() != 3 {
				t.Fatalf("expected the next request to succeed on the healthy account, got %d %s after %d turns", next.Code, next.Body.String(), turns.Load())
			}
		})
	}
}

func TestStickyConversationSkipsCoolingAccount(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "ok") }
	if first := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"one"}]}`); first.Code != http.StatusOK {
		t.Fatalf("could not seed a sticky session: %d %s", first.Code, first.Body.String())
	}
	// Selection is a weighted draw: cool whichever account holds the pooled session.
	seeded := ""
	for _, id := range []string{"a1", "a2"} {
		if free, capacity := srv.manager.ConnectionLoad(id); free < capacity {
			seeded = id
		}
	}
	if seeded == "" {
		t.Fatal("no account holds the seeded session")
	}
	srv.store.MarkCooldownWithKind(seeded, auth.CooldownMonthlyQuota, time.Hour, "monthly quota exhausted")

	next := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[
		{"role":"user","content":"one"},{"role":"assistant","content":"ok"},{"role":"user","content":"two"}]}`)
	if next.Code != http.StatusOK {
		t.Fatalf("expected the conversation to continue on a healthy account: %d %s", next.Code, next.Body.String())
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.dials != 2 {
		t.Fatalf("expected a new connection rather than reusing the cooled account's session, got %d dials", stub.dials)
	}
}

// With every account cooling down, the client learns when the earliest one
// frees up instead of retrying blindly.
func TestAllAccountsCoolingReturnsRetryAfter(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "ok") }
	srv.store.MarkCooldownWithKind("a1", auth.CooldownMonthlyQuota, 72*time.Hour, "monthly quota exhausted")
	srv.store.MarkCooldownWithKind("a2", auth.CooldownRateLimited, 90*time.Second, "throttled")

	for _, stream := range []bool{false, true} {
		body := `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"one"}]}`
		if stream {
			body = strings.Replace(body, `{`, `{"stream":true,`, 1)
		}
		w := postAPI(srv, "/v1/chat/completions", body)
		if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), `"code":"rate_limit_exceeded"`) {
			t.Fatalf("stream=%v: expected a 429 rate limit error, got %d %s", stream, w.Code, w.Body.String())
		}
		// A pool-wide 429 is not a client mistake: it keeps the api_error type
		// it reported before context overflows started naming one.
		if !strings.Contains(w.Body.String(), `"type":"api_error"`) {
			t.Fatalf("stream=%v: a 429 must stay api_error, got %s", stream, w.Body.String())
		}
		secs, err := strconv.Atoi(w.Header().Get("Retry-After"))
		if err != nil || secs < 85 || secs > 90 {
			t.Fatalf("stream=%v: expected Retry-After to count down a2's 90s cooldown, got %q", stream, w.Header().Get("Retry-After"))
		}
	}
}

// The Anthropic route reports the same wait in its own error shape, streaming
// or not, so a Claude Code client backs off instead of retrying blindly.
func TestAnthropicAllAccountsCoolingReturnsRetryAfter(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2")
	srv.store.MarkCooldownWithKind("a1", auth.CooldownMonthlyQuota, 72*time.Hour, "monthly quota exhausted")
	srv.store.MarkCooldownWithKind("a2", auth.CooldownRateLimited, 90*time.Second, "throttled")

	for _, stream := range []bool{false, true} {
		body := `{"model":"quick-opus-5.5","max_tokens":64,"messages":[{"role":"user","content":"one"}]}`
		if stream {
			body = strings.Replace(body, `{`, `{"stream":true,`, 1)
		}
		w := postAPI(srv, "/v1/messages", body)
		if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), `"type":"rate_limit_error"`) {
			t.Fatalf("stream=%v: expected a 429 rate limit error, got %d %s", stream, w.Code, w.Body.String())
		}
		secs, err := strconv.Atoi(w.Header().Get("Retry-After"))
		if err != nil || secs < 85 || secs > 90 {
			t.Fatalf("stream=%v: expected Retry-After to count down a2's 90s cooldown, got %q", stream, w.Header().Get("Retry-After"))
		}
	}
}

// With every connection of the only account busy, a new request waits for one
// to free up instead of failing with 429.
func TestRequestQueuesForFreeConnection(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	srv.manager.SetMaxConnectionsPerAccount(1)
	busy, release := make(chan struct{}), make(chan struct{})
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		if text, _ := payload["text"].(string); strings.Contains(text, "slow") {
			close(busy)
			<-release
		}
		complete(ws, "ok")
	}

	results := make(chan *httptest.ResponseRecorder, 2)
	go func() {
		results <- postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"slow"}]}`)
	}()
	<-busy
	go func() {
		results <- postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"quick"}]}`)
	}()
	select {
	case early := <-results:
		t.Fatalf("the second request must wait for the busy connection, got %d %s", early.Code, early.Body.String())
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	for range 2 {
		select {
		case response := <-results:
			if response.Code != http.StatusOK {
				t.Fatalf("both requests must succeed: %d %s", response.Code, response.Body.String())
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a request never finished")
		}
	}
}

// When the last retry fails before reaching Quick after keep-alives already
// committed the stream, the error must arrive as a stream event, not a JSON
// body written into the event stream.
func TestAnthropicStreamFailsAsEventAfterKeepAlive(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	srv.conf().SSEKeepAliveSec = 1
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		time.Sleep(1300 * time.Millisecond)
		// The retry cannot even open a session.
		stub.mu.Lock()
		stub.userInfoFailures = 1
		stub.userInfoStatus = http.StatusServiceUnavailable
		stub.mu.Unlock()
		deliveryFailure(ws)
	}

	response := postAPI(srv, "/v1/messages", `{"model":"quick-opus-5.5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	body := response.Body.String()
	if response.Code != http.StatusOK || !strings.HasPrefix(response.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected the committed event stream, got %d %q", response.Code, response.Header().Get("Content-Type"))
	}
	for _, block := range strings.Split(strings.TrimSpace(body), "\n\n") {
		if !strings.HasPrefix(block, ": ") && !strings.HasPrefix(block, "event: ") {
			t.Fatalf("non-SSE output in the stream: %q\nfull body:\n%s", block, body)
		}
	}
	if !strings.HasPrefix(body, ": keep-alive") || !strings.Contains(body, "event: error\n") || !strings.Contains(body, `"type":"api_error"`) {
		t.Fatalf("expected keep-alive then an error event:\n%s", body)
	}
}

// Quick refusing a request's tools is tried on one more account, in case the
// account was the cause. Refused again, the request fails at once as the
// caller's, a 400 that names the tools, instead of going through every
// account (one request tried 136 in production).
func TestRefusedToolsTryOneMoreAccount(t *testing.T) {
	body := `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}],
		"tools":[{"type":"function","function":{"name":"read_file","description":"Read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]}`
	for _, tc := range []struct {
		name    string
		refused int
		want    int
	}{
		{"refused twice", 1000, http.StatusBadRequest},
		{"refused once", 1, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newGatewayStub(t)
			srv := newAccountsServer(t, stub.srv.URL, "a1", "a2", "a3")
			stub.mu.Lock()
			stub.refusePuts = tc.refused
			stub.mu.Unlock()
			stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
				gatewayFrame(ws, "message_complete", map[string]any{"text": "Hello."})
			}
			w := postAPI(srv, "/v1/chat/completions", body)
			stub.mu.Lock()
			accounts := map[string]bool{}
			for _, token := range stub.putTokens {
				accounts[token] = true
			}
			stub.mu.Unlock()
			if w.Code != tc.want || len(accounts) != 2 {
				t.Fatalf("got %d after registering on %d accounts, want %d after 2: %s", w.Code, len(accounts), tc.want, w.Body.String())
			}
			if tc.want == http.StatusBadRequest && (!strings.Contains(w.Body.String(), `"code":"invalid_request"`) ||
				!strings.Contains(w.Body.String(), "tool definitions") || strings.Contains(w.Body.String(), "schema is invalid")) {
				t.Fatalf("expected a neutral 400 invalid_request naming the tools: %s", w.Body.String())
			}
		})
	}
}

// A setup that outlived the request reports the request's timeout; only a
// stream that went quiet is stream_idle_timeout.
func TestStartErrorTimeoutCodes(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{fmt.Errorf("qbs-event putOutpost response cut off: %w", context.DeadlineExceeded), "request_timeout"},
		{&quick.UpstreamError{Kind: "error", Code: "stream_idle_timeout", Msg: "stalled"}, "stream_idle_timeout"},
		{&quick.UpstreamError{Kind: "error", Code: "connect_failed", Msg: "cut off", Retryable: true}, "upstream_error"},
	}
	for _, c := range cases {
		if _, code := classifyStartError(c.err); code != c.want {
			t.Errorf("classifyStartError(%v) = %q, want %q", c.err, code, c.want)
		}
	}
}

// An oversized body gets its 413 in the protocol's shape, and the client can
// read it: the server drains the rest of the body before answering.
func TestOversizedBodyGetsReadable413(t *testing.T) {
	srv := newTestServer(t)
	srv.conf().MaxBodyMB = 1
	ts := httptest.NewServer(srv)
	defer ts.Close()
	body := `{"model":"quick-opus-5.5","max_tokens":10,"messages":[{"role":"user","content":"` + strings.Repeat("a", 4<<20) + `"}]}`
	for path, want := range map[string]string{"/v1/messages": `"request_too_large"`, "/v1/chat/completions": `"request_too_large"`} {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer sk-test-secret")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: the client did not get a response: %v", path, err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(got), want) {
			t.Fatalf("%s: %d %s, want 413 %s", path, resp.StatusCode, got, want)
		}
	}
}

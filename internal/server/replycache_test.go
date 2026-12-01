package server

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// newReplyCacheServer is a one-account server with the reply cache on and an
// upstream that answers every message with reply and counts the messages.
func newReplyCacheServer(t *testing.T, probeSec int) (*Server, *gatewayStub, *atomic.Int32) {
	t.Helper()
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	cfg := *srv.conf()
	cfg.ReplyCacheSec = 3600
	cfg.ReplyCacheProbeSec = probeSec
	srv.cfg.Store(&cfg)
	srv.applyReplyCache(cfg)
	var upstream atomic.Int32
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		upstream.Add(1)
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "Hello there"}})
		complete(ws, "Hello there")
	}
	return srv, stub, &upstream
}

func chatBody(content string, extra string) string {
	return `{"model":"quick-opus-5.5",` + extra + `"messages":[{"role":"user","content":"` + content + `"}]}`
}

func TestReplyCacheAnswersARepeatWithoutQuick(t *testing.T) {
	srv, stub, upstream := newReplyCacheServer(t, -1)
	for i := range 3 {
		got := postAPI(srv, "/v1/chat/completions", chatBody("hi", ""))
		if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "Hello there") {
			t.Fatalf("request %d: %d %s", i, got.Code, got.Body.String())
		}
	}
	if n := upstream.Load(); n != 1 {
		t.Fatalf("%d messages reached Quick, want 1: the repeats are answered from the cache", n)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.dials != 1 {
		t.Fatalf("%d dials, want 1", stub.dials)
	}
}

func TestReplyCacheIsOffByDefault(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	var upstream atomic.Int32
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		upstream.Add(1)
		complete(ws, "Hello there")
	}
	for range 2 {
		postAPI(srv, "/v1/chat/completions", chatBody("hi", ""))
	}
	if n := upstream.Load(); n != 2 {
		t.Fatalf("%d messages reached Quick, want 2 with the cache off", n)
	}
}

func TestReplyCacheStreamsAHit(t *testing.T) {
	srv, _, upstream := newReplyCacheServer(t, -1)
	postAPI(srv, "/v1/chat/completions", chatBody("hi", ""))
	got := postAPI(srv, "/v1/chat/completions", chatBody("hi", `"stream":true,`))
	body := got.Body.String()
	if got.Code != http.StatusOK || strings.Count(body, "data: [DONE]") != 1 {
		t.Fatalf("a cached reply must stream and end cleanly: %d\n%s", got.Code, body)
	}
	var text strings.Builder
	for _, piece := range []string{"Hello", " there"} {
		if strings.Contains(body, piece) {
			text.WriteString(piece)
		}
	}
	if text.String() != "Hello there" {
		t.Fatalf("stream lost the reply: %q", body)
	}
	if upstream.Load() != 1 {
		t.Fatal("the streamed hit must not reach Quick")
	}
}

// What the clock or chance decides is never cached, nor is anything that
// carries tools.
func TestReplyCacheSkipsWhatItCannotRepeat(t *testing.T) {
	srv, _, upstream := newReplyCacheServer(t, -1)
	for _, content := range []string{"what time is it now", "今天几号"} {
		postAPI(srv, "/v1/chat/completions", chatBody(content, ""))
		postAPI(srv, "/v1/chat/completions", chatBody(content, ""))
	}
	withTool := `{"model":"quick-opus-5.5","tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"hi"}]}`
	postAPI(srv, "/v1/chat/completions", withTool)
	postAPI(srv, "/v1/chat/completions", withTool)
	if n := upstream.Load(); n != 6 {
		t.Fatalf("%d messages reached Quick, want all 6", n)
	}
	if srv.replies.Len() != 0 {
		t.Fatalf("%d entries cached, want none", srv.replies.Len())
	}
}

// A request that differs in what shapes the reply is another entry.
func TestReplyCacheKeysOnTheModelAndSystemPrompt(t *testing.T) {
	srv, _, upstream := newReplyCacheServer(t, -1)
	postAPI(srv, "/v1/chat/completions", chatBody("hi", ""))
	postAPI(srv, "/v1/chat/completions", `{"model":"quick-sonnet-5.5","messages":[{"role":"user","content":"hi"}]}`)
	postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"system","content":"Be terse."},{"role":"user","content":"hi"}]}`)
	if n := upstream.Load(); n != 3 {
		t.Fatalf("%d messages reached Quick, want 3 distinct requests", n)
	}
}

// With no account that could serve it, a cached request goes on to the real
// path and fails there instead of being answered as if all were well.
func TestReplyCacheDoesNotHideAnOutage(t *testing.T) {
	srv, _, upstream := newReplyCacheServer(t, -1)
	postAPI(srv, "/v1/chat/completions", chatBody("hi", ""))
	srv.store.MarkCooldown("a1", time.Minute, "test outage")
	got := postAPI(srv, "/v1/chat/completions", chatBody("hi", ""))
	if got.Code == http.StatusOK {
		t.Fatalf("a cached reply answered while every account was cooling down: %s", got.Body.String())
	}
	if upstream.Load() != 1 {
		t.Fatal("nothing should have reached Quick during the outage")
	}
}

// An entry older than the probe interval goes to Quick again; its reply
// confirms the entry and later repeats hit again.
func TestReplyCacheProbesAnOldEntry(t *testing.T) {
	srv, _, upstream := newReplyCacheServer(t, 1)
	postAPI(srv, "/v1/chat/completions", chatBody("hi", ""))
	postAPI(srv, "/v1/chat/completions", chatBody("hi", ""))
	if n := upstream.Load(); n != 1 {
		t.Fatalf("%d messages reached Quick before the probe is due, want 1", n)
	}
	time.Sleep(1200 * time.Millisecond)
	postAPI(srv, "/v1/chat/completions", chatBody("hi", ""))
	if n := upstream.Load(); n != 2 {
		t.Fatalf("%d messages reached Quick, want the probe to go through", n)
	}
	postAPI(srv, "/v1/chat/completions", chatBody("hi", ""))
	if n := upstream.Load(); n != 2 {
		t.Fatalf("%d messages reached Quick, want the confirmed entry to hit again", n)
	}
}

// The conversation goes on after a hit: the client sends the history, and the
// turn imports it into a session like any turn whose session left the pool.
func TestReplyCacheConversationContinuesAfterAHit(t *testing.T) {
	srv, _, upstream := newReplyCacheServer(t, -1)
	postAPI(srv, "/v1/chat/completions", chatBody("hi", ""))
	postAPI(srv, "/v1/chat/completions", chatBody("hi", ""))
	next := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[
		{"role":"user","content":"hi"},{"role":"assistant","content":"Hello there"},{"role":"user","content":"and you?"}]}`)
	if next.Code != http.StatusOK || !strings.Contains(next.Body.String(), "Hello there") {
		t.Fatalf("the follow-up failed: %d %s", next.Code, next.Body.String())
	}
	if n := upstream.Load(); n != 2 {
		t.Fatalf("%d messages reached Quick, want the first and the follow-up", n)
	}
}

func TestReplyCacheConfigIsHotReloadable(t *testing.T) {
	srv, _, _ := newReplyCacheServer(t, -1)
	postAPI(srv, "/v1/chat/completions", chatBody("hi", ""))
	if srv.replies.Len() != 1 {
		t.Fatal("want one cached request")
	}
	next := *srv.conf()
	next.ReplyCacheSec = 0
	srv.applyConfig(next)
	if srv.replies.Enabled() || srv.replies.Len() != 0 {
		t.Fatal("switching reply_cache_sec off must drop the cache")
	}
}

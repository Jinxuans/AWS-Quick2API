package server

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/config"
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

// A 1x1 PNG, the smallest picture the upload path accepts.
const tinyPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

// A question that is cached as plain text must never be answered from the
// cache once a file or picture comes with it: the reply was written without
// seeing the attachment. Neither is a request with an attachment ever cached.
func TestReplyCacheNeverServesOrKeepsARequestWithAnAttachment(t *testing.T) {
	const q = "what is in it?"
	file := `data:text/plain;base64,aGVsbG8=`
	image := `data:image/png;base64,` + tinyPNG
	cases := []struct {
		name, path, plain, withFile, withImage string
	}{
		{
			"openai chat", "/v1/chat/completions",
			`{"model":"quick-opus-5.5","messages":[{"role":"user","content":"` + q + `"}]}`,
			`{"model":"quick-opus-5.5","messages":[{"role":"user","content":[{"type":"text","text":"` + q + `"},{"type":"file","file":{"filename":"a.txt","file_data":"` + file + `"}}]}]}`,
			`{"model":"quick-opus-5.5","messages":[{"role":"user","content":[{"type":"text","text":"` + q + `"},{"type":"image_url","image_url":{"url":"` + image + `"}}]}]}`,
		},
		{
			"anthropic", "/v1/messages",
			`{"model":"quick-opus-5.5","max_tokens":64,"messages":[{"role":"user","content":"` + q + `"}]}`,
			`{"model":"quick-opus-5.5","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"` + q + `"},{"type":"document","source":{"type":"base64","media_type":"text/plain","data":"aGVsbG8="}}]}]}`,
			`{"model":"quick-opus-5.5","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"` + q + `"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + tinyPNG + `"}}]}]}`,
		},
		{
			"responses", "/v1/responses",
			`{"model":"quick-opus-5.5","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + q + `"}]}]}`,
			`{"model":"quick-opus-5.5","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + q + `"},{"type":"input_file","filename":"a.txt","file_data":"` + file + `"}]}]}`,
			`{"model":"quick-opus-5.5","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + q + `"},{"type":"input_image","image_url":"` + image + `"}]}]}`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, _, upstream := newReplyCacheServer(t, -1)
			post := func(what, body string, want int32) {
				t.Helper()
				got := postAPI(srv, c.path, body)
				if got.Code != http.StatusOK {
					t.Fatalf("%s: %d %s", what, got.Code, got.Body.String())
				}
				if n := upstream.Load(); n != want {
					t.Fatalf("%s: %d messages reached Quick, want %d", what, n, want)
				}
			}
			post("plain, first", c.plain, 1)
			post("plain, repeated: a hit", c.plain, 1)
			post("the same question with a file", c.withFile, 2)
			post("the file again", c.withFile, 3)
			post("the same question with a picture", c.withImage, 4)
			post("the picture again", c.withImage, 5)
			if n := srv.replies.Len(); n != 1 {
				t.Fatalf("%d entries cached, want only the plain question", n)
			}
		})
	}
}

// A document whose text the client sends inline is part of the request text,
// so it is part of the key: another document is another request.
func TestReplyCacheKeysOnInlinedDocumentText(t *testing.T) {
	srv, _, upstream := newReplyCacheServer(t, -1)
	doc := func(text string) string {
		return `{"model":"quick-opus-5.5","max_tokens":64,"messages":[{"role":"user","content":[` +
			`{"type":"document","source":{"type":"text","media_type":"text/plain","data":"` + text + `"}},` +
			`{"type":"text","text":"summarize"}]}]}`
	}
	for _, text := range []string{"alpha", "alpha", "beta", "beta"} {
		if got := postAPI(srv, "/v1/messages", doc(text)); got.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", text, got.Code, got.Body.String())
		}
	}
	if n := upstream.Load(); n != 2 {
		t.Fatalf("%d messages reached Quick, want one per distinct document", n)
	}
	if srv.replies.Len() != 2 {
		t.Fatalf("%d entries cached, want 2", srv.replies.Len())
	}
}

// A request that points at something to fetch has an answer that follows
// the page, so it is never cached.
func TestReplyCacheSkipsRequestsThatPointAtAURL(t *testing.T) {
	srv, _, upstream := newReplyCacheServer(t, -1)
	for _, content := range []string{"summarize https://example.com/a", "summarize www.example.com/a"} {
		postAPI(srv, "/v1/chat/completions", chatBody(content, ""))
		postAPI(srv, "/v1/chat/completions", chatBody(content, ""))
	}
	if n := upstream.Load(); n != 4 {
		t.Fatalf("%d messages reached Quick, want all 4", n)
	}
	if srv.replies.Len() != 0 {
		t.Fatalf("%d entries cached, want none", srv.replies.Len())
	}
}

// A hit is a request like any other as far as the operator can see: it is in
// the console's request list marked as cached, counted in the totals without
// tokens, absent from the upstream health window, and its request log entry
// reads as a success that opened no session, with the reply that was served.
func TestReplyCacheHitIsRecordedForTheOperator(t *testing.T) {
	stub, srv, requestLog, _ := newContentServer(t, config.ContentAll)
	cfg := *srv.conf()
	cfg.ReplyCacheSec = 3600
	cfg.ReplyCacheProbeSec = -1
	srv.cfg.Store(&cfg)
	srv.applyReplyCache(cfg)
	var upstream atomic.Int32
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		upstream.Add(1)
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "Hello there"}})
		complete(ws, "Hello there")
	}

	miss := postAPI(srv, "/v1/chat/completions", chatBody("hi", ""))
	hit := postAPI(srv, "/v1/chat/completions", chatBody("hi", ""))
	if miss.Code != http.StatusOK || hit.Code != http.StatusOK || upstream.Load() != 1 {
		t.Fatalf("miss %d, hit %d, %d messages upstream", miss.Code, hit.Code, upstream.Load())
	}
	healthBefore := srv.health.Report().Requests

	snap := srv.metrics.Snapshot()
	if snap.Totals.Requests != 2 || snap.Totals.Success != 2 || snap.Totals.Errors != 0 || snap.Totals.ReplyCacheHits != 1 {
		t.Fatalf("totals %+v, want 2 requests, 2 successes and 1 reply cache hit", snap.Totals)
	}
	if len(snap.Recent) != 2 {
		t.Fatalf("%d recent requests, want 2", len(snap.Recent))
	}
	cached, upstreamRec := snap.Recent[0], snap.Recent[1]
	if !cached.Cached || cached.Status != "ok" || cached.HTTPStatus != http.StatusOK || cached.ID != hit.Header().Get("X-Request-Id") {
		t.Fatalf("the hit is recorded as %+v", cached)
	}
	if cached.TotalTokens != 0 || cached.InputTokens != 0 || cached.OutputTokens != 0 || cached.AccountID != "" {
		t.Fatalf("a hit used no tokens and no account, recorded %+v", cached)
	}
	if cached.SessionID == "" {
		t.Fatal("the hit must link to its request log session")
	}
	if upstreamRec.Cached {
		t.Fatalf("the request that went upstream is not a hit: %+v", upstreamRec)
	}
	if healthBefore != 1 {
		t.Fatalf("the upstream health window holds %d requests, want only the one that went to Quick", healthBefore)
	}

	requestLog.Flush()
	_, detail, _ := getDetail(t, srv, hit.Header().Get("X-Request-Id"))
	ends := eventsOfType(detail.Events, "turn_end")
	if len(ends) != 1 || ends[0]["status"] != "ok" || ends[0]["http"] != float64(200) || ends[0]["close"] != "reply_cache" || ends[0]["error"] != nil {
		t.Fatalf("turn_end = %v, want a success that closed with reply_cache and no error", ends)
	}
	if ends[0]["usage"] != nil {
		t.Fatalf("no model ran, the log must not hold a usage: %v", ends[0]["usage"])
	}
	replies := 0
	for _, m := range eventsOfType(detail.Events, "message") {
		if m["role"] == "assistant" {
			replies++
		}
	}
	if replies != 1 {
		t.Fatalf("%d assistant messages in the log of the hit, want the served reply", replies)
	}
}

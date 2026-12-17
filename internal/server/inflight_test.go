package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/convlog"
	"quick2api/internal/models"
	"quick2api/internal/prompt"
	"quick2api/internal/telemetry"
)

const inflightAdminKey = "sk-test-admin"

func getInflight(t *testing.T, srv *Server) (inflightPage, *httptest.ResponseRecorder) {
	t.Helper()
	w := serveWith(srv, http.MethodGet, "/admin/requests/inflight", bearer(inflightAdminKey))
	var page inflightPage
	if w.Code != http.StatusOK {
		t.Fatalf("inflight: %d %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatalf("inflight body %q: %v", w.Body.String(), err)
	}
	return page, w
}

// waitInflight polls the endpoint until ok accepts the page.
func waitInflight(t *testing.T, srv *Server, what string, ok func(inflightPage) bool) inflightPage {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		page, _ := getInflight(t, srv)
		if ok(page) {
			return page
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; last page: %+v", what, page)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Requests that have not finished are listed oldest first with the label the
// history would give them, and are gone once they end.
func TestInflightListsRunningRequestsOldestFirst(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	requestLog, err := convlog.Open(t.TempDir(), 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer requestLog.Close()
	srv.SetConversationLog(requestLog)

	release := make(chan struct{})
	var releaseOnce sync.Once
	letGo := func() { releaseOnce.Do(func() { close(release) }) }
	defer letGo()
	reached := make(chan struct{}, 8)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		reached <- struct{}{}
		<-release
		complete(ws, "done")
	}

	var wg sync.WaitGroup
	start := func(body string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if w := postAPI(srv, "/v1/chat/completions", body); w.Code != http.StatusOK {
				t.Errorf("request failed: %d %s", w.Code, w.Body.String())
			}
		}()
	}

	if page, w := getInflight(t, srv); page.Total != 0 || page.InFlight == nil || !strings.Contains(w.Body.String(), `"in_flight":[]`) {
		t.Fatalf("an idle gateway lists an empty array, never null: %s", w.Body.String())
	}

	start(`{"model":"claude-opus-4-5-20251101","stream":true,"messages":[{"role":"user","content":"first"}]}`)
	first := waitInflight(t, srv, "the first request", func(p inflightPage) bool { return p.Total == 1 })
	<-reached
	time.Sleep(25 * time.Millisecond)
	start(`{"model":"claude-haiku-4-5","messages":[{"role":"user","content":"second"}]}`)
	page := waitInflight(t, srv, "both requests", func(p inflightPage) bool { return p.Total == 2 })

	if len(page.InFlight) != 2 || page.InFlight[0].ID != first.InFlight[0].ID {
		t.Fatalf("the longest running request comes first: %+v (first was %s)", page.InFlight, first.InFlight[0].ID)
	}
	a, b := page.InFlight[0], page.InFlight[1]
	if a.Model != "quick-smart" || !a.Stream || b.Model != "quick-fast" || b.Stream {
		t.Fatalf("model and stream must be the history's: %+v / %+v", a, b)
	}
	if a.StartedAt <= 0 || a.StartedAt > b.StartedAt || a.ElapsedMs < b.ElapsedMs || a.ElapsedMs < 25 {
		t.Fatalf("started_at/elapsed_ms: %+v / %+v", a, b)
	}
	if page.ServerTime < time.Now().Add(-time.Minute).UnixMilli() || page.ServerTime > time.Now().UnixMilli() {
		t.Fatalf("server_time is unix milliseconds: %d", page.ServerTime)
	}
	for _, v := range page.InFlight {
		detail, err := requestLog.Lookup(v.ID)
		if err != nil || v.SessionID == "" || v.SessionID != detail.SID {
			t.Fatalf("session_id must be the log's session for %s: %q vs %+v (%v)", v.ID, v.SessionID, detail, err)
		}
	}
	if a.SessionID == b.SessionID {
		t.Fatalf("two conversations must have two sessions: %+v", page.InFlight)
	}
	// The first request's attempt picked its account.
	waitInflight(t, srv, "the account of the first request", func(p inflightPage) bool {
		return len(p.InFlight) > 0 && p.InFlight[0].AccountID == "a1"
	})
	_, w := getInflight(t, srv)
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control: %q", got)
	}
	for _, leak := range []string{"claude-opus-4-5-20251101", "claude-haiku-4-5", "first", "second", "sk-test"} {
		if strings.Contains(w.Body.String(), leak) {
			t.Fatalf("the payload must not carry %q: %s", leak, w.Body.String())
		}
	}

	letGo()
	wg.Wait()
	waitInflight(t, srv, "an empty list after the requests ended", func(p inflightPage) bool { return p.Total == 0 })
}

// Every exit path, a panic included, takes the request off the list.
func TestInflightEntryIsRemovedWhenTheHandlerPanics(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "ok") }

	var request prompt.ChatCompletionRequest
	if err := json.Unmarshal([]byte(`{"model":"quick-opus-5.5","stream":true,"messages":[{"role":"user","content":"hi"}]}`), &request); err != nil {
		t.Fatal(err)
	}
	converted, err := prompt.Build(request)
	if err != nil {
		t.Fatal(err)
	}
	target, ok := models.Resolve(request.Model, "")
	if !ok {
		t.Fatal("model must resolve")
	}
	var listed inflightPage
	opts := completionOptions{
		protocol: "openai_chat", idPrefix: "chatcmpl-", modelEcho: request.Model, stream: true, target: target, request: converted,
		newSink: func(out *sseWriter, id string, created int64, model string) turnSink {
			listed = srv.inflight.snapshot(time.Now(), maxInflightListed)
			panic("sink exploded")
		},
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic must reach the caller")
			}
		}()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		srv.serveCompletion(httptest.NewRecorder(), req, opts)
	}()
	if listed.Total != 1 || listed.InFlight[0].Model != "quick-smart" {
		t.Fatalf("the request must be listed while it runs: %+v", listed)
	}
	if page, _ := getInflight(t, srv); page.Total != 0 {
		t.Fatalf("the panicking request must be gone: %+v", page)
	}
}

func TestInflightEndpointAuthAndMethods(t *testing.T) {
	srv := newTestServer(t)
	for _, setup := range []func(*http.Request){nil, bearer("wrong"), bearer("sk-test-secret")} {
		want := serveWith(srv, http.MethodGet, "/admin/metrics", setup)
		got := serveWith(srv, http.MethodGet, "/admin/requests/inflight", setup)
		if got.Code != http.StatusUnauthorized || got.Code != want.Code || got.Body.String() != want.Body.String() {
			t.Fatalf("without an admin key: %d %s (metrics: %d %s)", got.Code, got.Body.String(), want.Code, want.Body.String())
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		w := serveWith(srv, method, "/admin/requests/inflight", bearer(inflightAdminKey))
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != http.StatusMethodNotAllowed || body.Error.Code != "method_not_allowed" {
			t.Errorf("%s: %d %s", method, w.Code, w.Body.String())
		}
	}
}

// At most 200 requests are listed, the oldest first, and total counts them all.
func TestInflightListIsCappedAndTotalIsNot(t *testing.T) {
	srv := newTestServer(t)
	now := time.Now()
	for i := range maxInflightListed + 5 {
		srv.inflight.add(&inflightEntry{
			id:      "req-" + string(rune('A'+i/26)) + string(rune('a'+i%26)),
			started: now.Add(-time.Duration(i) * time.Second), // the higher the index, the older
			model:   "quick-smart",
		})
	}
	page, _ := getInflight(t, srv)
	if page.Total != maxInflightListed+5 || len(page.InFlight) != maxInflightListed {
		t.Fatalf("total %d, listed %d", page.Total, len(page.InFlight))
	}
	for i := 1; i < len(page.InFlight); i++ {
		if page.InFlight[i-1].StartedAt > page.InFlight[i].StartedAt {
			t.Fatalf("not oldest first at %d: %d > %d", i, page.InFlight[i-1].StartedAt, page.InFlight[i].StartedAt)
		}
	}
	if page.InFlight[0].ElapsedMs < int64(maxInflightListed+3)*1000 {
		t.Fatalf("the oldest entry must lead: %+v", page.InFlight[0])
	}
}

// An entry replaced by a request with the same id is not removed by the first
// one's cleanup.
func TestInflightRemoveLeavesAReplacement(t *testing.T) {
	var g inflightRegistry
	first := &inflightEntry{id: "x", started: time.Now()}
	second := &inflightEntry{id: "x", started: time.Now()}
	g.add(first)
	g.add(second)
	g.remove(first)
	if page := g.snapshot(time.Now(), 10); page.Total != 1 {
		t.Fatalf("the replacement must stay: %+v", page)
	}
	g.remove(second)
	if page := g.snapshot(time.Now(), 10); page.Total != 0 || page.InFlight == nil {
		t.Fatalf("empty registry: %+v", page)
	}
}

func getDetailInSession(t *testing.T, srv *Server, id, session string) (int, requestDetail, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/admin/requests/detail?id="+id+"&session="+session, nil)
	req.Header.Set("Authorization", "Bearer "+srv.conf().AdminAPIKeys[0])
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, req)
	var detail requestDetail
	var raw map[string]any
	_ = json.Unmarshal(recorder.Body.Bytes(), &detail)
	_ = json.Unmarshal(recorder.Body.Bytes(), &raw)
	return recorder.Code, detail, raw
}

// After a restart the request index is empty: a request opens through the
// session its history row names, and only then.
func TestRequestDetailFindsARequestThroughItsSession(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	dir := t.TempDir()
	requestLog, err := convlog.Open(dir, 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetConversationLog(requestLog)
	answerOK(stub)
	response := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`)
	if response.Code != http.StatusOK {
		t.Fatalf("request failed: %d %s", response.Code, response.Body.String())
	}
	id := response.Header().Get("X-Request-Id")
	before, err := requestLog.Lookup(id)
	if err != nil {
		t.Fatal(err)
	}
	requestLog.Close()

	// The restart: a fresh logger on the same directory, an empty request index.
	restarted, err := convlog.Open(dir, 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	srv.SetConversationLog(restarted)

	code, _, raw := getDetail(t, srv, id)
	notFound := raw["error"].(map[string]any)
	if code != http.StatusNotFound || notFound["code"] != "request_not_found" {
		t.Fatalf("without a session the request is not found: %d %v", code, raw)
	}
	code, detail, raw := getDetailInSession(t, srv, id, before.SID)
	if code != http.StatusOK || detail.Req != id || detail.SID != before.SID || len(detail.Events) != len(before.Events) ||
		len(detail.Turns) != 1 || detail.Turns[0].Status != "ok" {
		t.Fatalf("through the session: %d %v", code, raw)
	}
	if _, ok := raw["file"].(string); !ok {
		t.Fatalf("the response shape is unchanged: %v", raw)
	}

	// Still the same 404 for a session that does not hold it.
	code, _, unknown := getDetailInSession(t, srv, id, "s_0000000000000000")
	if code != http.StatusNotFound || unknown["error"].(map[string]any)["message"] != notFound["message"] ||
		unknown["error"].(map[string]any)["code"] != "request_not_found" {
		t.Fatalf("an unknown session: %d %v", code, unknown)
	}
	code, _, other := getDetailInSession(t, srv, "chatcmpl-unknown", before.SID)
	if code != http.StatusNotFound || other["error"].(map[string]any)["code"] != "request_not_found" {
		t.Fatalf("an unknown request in a known session: %d %v", code, other)
	}

	// A session that is not a session id never reaches the file system.
	for _, bad := range []string{"a.b", "..%2F..%2Fx", "a%2Fb", "a%5Cb", "has%20space", strings.Repeat("a", 65)} {
		code, _, raw := getDetailInSession(t, srv, id, bad)
		if code != http.StatusBadRequest || raw["error"].(map[string]any)["code"] != "invalid_session" {
			t.Errorf("session %q: %d %v", bad, code, raw)
		}
	}
}

// Interrupted requests are rows of the history like any other, and the status
// filter finds them.
func TestAdminRequestsFiltersInterrupted(t *testing.T) {
	srv, h, _ := newHistoryServer(t)
	seedHistory(h, 6, func(i int, rec *telemetry.RequestRecord) {
		if i%3 == 1 {
			rec.Status, rec.HTTPStatus, rec.InputTokens, rec.OutputTokens = "interrupted", 0, 0, 0
		}
	})
	code, body, raw := getRequests(t, srv, url.Values{"status": {"interrupted"}})
	if code != http.StatusOK || len(body.Entries) != 2 || body.Entries[0].ID != "req-004" || body.Entries[1].ID != "req-001" {
		t.Fatalf("status=interrupted: %d %s", code, raw)
	}
	for _, entry := range body.Entries {
		if entry.Status != "interrupted" || entry.HTTPStatus != 0 {
			t.Fatalf("entry: %+v", entry)
		}
	}
	if _, body, _ := getRequests(t, srv, url.Values{"status": {"ok"}}); len(body.Entries) != 4 {
		t.Fatalf("an interrupted request is not ok: %d entries", len(body.Entries))
	}
}

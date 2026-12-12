package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"quick2api/internal/config"
	"quick2api/internal/convlog"
)

type searchBody struct {
	Q            string `json:"q"`
	Mode         string `json:"mode"`
	ContentDays  int    `json:"content_days"`
	Truncated    string `json:"truncated"`
	ScannedFiles int    `json:"scanned_files"`
	TotalFiles   int    `json:"total_files"`
	Hits         []struct {
		Req     string `json:"req"`
		SID     string `json:"sid"`
		Role    string `json:"role"`
		Reply   bool   `json:"reply"`
		Message int    `json:"message"`
		Match   string `json:"match"`
		Before  string `json:"before"`
		After   string `json:"after"`
		Detail  bool   `json:"detail"`
	} `json:"hits"`
}

func searchGet(t *testing.T, srv *Server, cookie *http.Cookie, query string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/admin/requests/search?"+query, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

func seedConversation(t *testing.T, l *convlog.Logger) {
	t.Helper()
	turn := l.Begin("", "req-1", convlog.Session{Protocol: "anthropic"}, convlog.TurnStart{})
	turn.Message(convlog.Message{Role: "user", Blocks: []convlog.Block{{Type: "text"}}})
	turn.Content(convlog.ContentMessage{Role: "user", Blocks: []convlog.ContentBlock{{Type: "text", Text: "Why does the Scheduler drop jobs?", Bytes: 33}}})
	turn.Message(convlog.Message{Role: "assistant", Blocks: []convlog.Block{{Type: "text"}}})
	turn.Content(convlog.ContentMessage{Role: "assistant", Reply: true, Blocks: []convlog.ContentBlock{{Type: "text", Text: "The scheduler drops a job when its queue is full.", Bytes: 49}}})
	turn.End("k1", convlog.TurnEnd{Status: "ok"})
}

func TestAdminRequestSearchFindsText(t *testing.T) {
	_, srv, requestLog, _ := newContentServer(t, config.ContentAll)
	seedConversation(t, requestLog)
	cookie := adminCookie(t, srv)

	w := searchGet(t, srv, cookie, "q=SCHEDULER")
	if w.Code != http.StatusOK {
		t.Fatalf("search: %d %s", w.Code, w.Body.String())
	}
	var body searchBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Q != "SCHEDULER" || body.Mode != config.ContentAll || body.ContentDays != 3 || body.Truncated != "" || len(body.Hits) != 2 {
		t.Fatalf("body = %+v", body)
	}
	for _, h := range body.Hits {
		if h.Req != "req-1" || !h.Detail || !strings.EqualFold(h.Match, "scheduler") {
			t.Fatalf("hit = %+v", h)
		}
	}

	reply := searchGet(t, srv, cookie, "q=scheduler&scope=reply")
	var onlyReply searchBody
	_ = json.Unmarshal(reply.Body.Bytes(), &onlyReply)
	if len(onlyReply.Hits) != 1 || !onlyReply.Hits[0].Reply || onlyReply.Hits[0].Message != 1 {
		t.Fatalf("reply scope: %+v", onlyReply.Hits)
	}

	none := searchGet(t, srv, cookie, "q=nothing-like-this")
	var empty searchBody
	_ = json.Unmarshal(none.Body.Bytes(), &empty)
	if none.Code != http.StatusOK || len(empty.Hits) != 0 || string(none.Body.Bytes()) == "" || !strings.Contains(none.Body.String(), `"hits":[]`) {
		t.Fatalf("no match must be an empty list, not null: %d %s", none.Code, none.Body.String())
	}
}

func TestAdminRequestSearchValidatesInput(t *testing.T) {
	_, srv, requestLog, _ := newContentServer(t, config.ContentAll)
	seedConversation(t, requestLog)
	cookie := adminCookie(t, srv)

	cases := []struct{ query, code string }{
		{"", "missing_query"},
		{"q=%20%20", "missing_query"},
		{"q=" + url.QueryEscape(strings.Repeat("x", convlog.MaxSearchQueryRunes+1)), "invalid_query"},
		{"q=a&scope=everything", "invalid_scope"},
		{"q=a&since=yesterday", "invalid_since"},
		{"q=a&since=-5", "invalid_since"},
		{"q=a&limit=0", "invalid_limit"},
		{"q=a&limit=many", "invalid_limit"},
	}
	for _, c := range cases {
		w := searchGet(t, srv, cookie, c.query)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"code":"`+c.code+`"`) {
			t.Errorf("?%.40s: %d %s, want 400 %s", c.query, w.Code, w.Body.String(), c.code)
		}
	}
	if w := searchGet(t, srv, cookie, "q=job&limit=1"); !strings.Contains(w.Body.String(), `"truncated":"hits"`) {
		t.Errorf("a hit limit of 1 over 2 matches must say so: %s", w.Body.String())
	}
	future := searchGet(t, srv, cookie, "q=job&since="+url.QueryEscape(itoa(int(time.Now().Add(time.Hour).Unix()))))
	if !strings.Contains(future.Body.String(), `"hits":[]`) {
		t.Errorf("a since in the future finds nothing: %s", future.Body.String())
	}
}

func TestAdminRequestSearchNeedsContentAndAdmin(t *testing.T) {
	_, off, offLog, _ := newContentServer(t, config.ContentOff)
	seedConversation(t, offLog)
	if w := searchGet(t, off, adminCookie(t, off), "q=job"); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "request_log_content_disabled") {
		t.Fatalf("content logging off: %d %s", w.Code, w.Body.String())
	}

	_, srv, requestLog, _ := newContentServer(t, config.ContentErrors)
	seedConversation(t, requestLog)
	if w := searchGet(t, srv, nil, "q=job"); w.Code != http.StatusUnauthorized {
		t.Fatalf("no credentials: %d, want 401", w.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "/admin/requests/search?q=job", nil)
	req.Header.Set("Authorization", "Bearer "+srv.conf().APIKeys[0])
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("an inference key must not search conversations: %d", w.Code)
	}
	if w := searchGet(t, srv, adminCookie(t, srv), "q=job"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"mode":"errors"`) {
		t.Fatalf("errors mode still searches what it recorded, and says its mode: %d %s", w.Code, w.Body.String())
	}
	post := httptest.NewRequest(http.MethodPost, "/admin/requests/search?q=job", nil)
	post.AddCookie(adminCookie(t, srv))
	post.Header.Set("X-Requested-With", "quick2api-ui")
	withConsoleOrigin(post)
	wp := httptest.NewRecorder()
	srv.ServeHTTP(wp, post)
	if wp.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d, want 405", wp.Code)
	}
}

func TestAdminRequestSearchLimitsConcurrentScans(t *testing.T) {
	_, srv, requestLog, _ := newContentServer(t, config.ContentAll)
	seedConversation(t, requestLog)
	cookie := adminCookie(t, srv)
	for range maxConcurrentSearches {
		searchSlots <- struct{}{}
	}
	t.Cleanup(func() {
		for range maxConcurrentSearches {
			<-searchSlots
		}
	})
	w := searchGet(t, srv, cookie, "q=job")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), "search_busy") {
		t.Fatalf("a busy server: %d %s", w.Code, w.Body.String())
	}
}

package convlog

import (
	"context"
	"strings"
	"testing"
	"time"
)

func textMsg(role string, reply bool, text string) ContentMessage {
	return ContentMessage{Role: role, Reply: reply, Blocks: []ContentBlock{{Type: "text", Text: text, Bytes: len(text)}}}
}

// logTurn writes one request with the given messages and ends it.
func logTurn(l *Logger, parent, req, key string, msgs ...ContentMessage) {
	turn := l.Begin(parent, req, Session{Protocol: "anthropic"}, TurnStart{SystemSHA: "sys"})
	turn.System(ContentSystem{SHA: "sys", Text: "SECRET-SYSTEM-PROMPT"})
	for _, m := range msgs {
		turn.Message(Message{Role: m.Role, Blocks: []Block{{Type: "text"}}})
		turn.Content(m)
	}
	turn.End(key, TurnEnd{Status: "ok"})
}

func newSearchLogger(t *testing.T) (*Logger, string) {
	t.Helper()
	root := t.TempDir()
	l, err := Open(root, 14*24*time.Hour, WithContentRetention(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	return l, root
}

func TestSearchContentFindsTextIgnoringCase(t *testing.T) {
	l, _ := newSearchLogger(t)
	logTurn(l, "", "r1", "k1",
		textMsg("user", false, "Please fix the Login bug in auth.go"),
		textMsg("assistant", true, "Found it: the LOGIN handler skips the check."))
	logTurn(l, "k1", "r2", "k2", textMsg("user", false, "thanks, now the logout path"))

	res, err := l.SearchContent(context.Background(), SearchQuery{Q: "login"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 2 || res.Truncated != "" {
		t.Fatalf("hits = %d truncated=%q, want 2 hits and a complete search: %+v", len(res.Hits), res.Truncated, res.Hits)
	}
	byReply := map[bool]SearchHit{}
	for _, h := range res.Hits {
		byReply[h.Reply] = h
	}
	in, out := byReply[false], byReply[true]
	if in.Req != "r1" || in.Role != "user" || in.Match != "Login" || in.Message != 0 || in.Count != 1 {
		t.Fatalf("input hit = %+v", in)
	}
	if out.Req != "r1" || out.Role != "assistant" || out.Match != "LOGIN" || out.Message != 1 {
		t.Fatalf("reply hit = %+v", out)
	}
	if in.SID == "" || in.SID != out.SID || !strings.HasPrefix(in.SID, "s_") {
		t.Fatalf("session id = %q / %q", in.SID, out.SID)
	}
	if !in.Detail {
		t.Fatal("the request's metadata is logged, so its detail must be openable")
	}
	if !strings.Contains(in.Before, "fix the ") || !strings.HasPrefix(in.After, " bug") {
		t.Fatalf("snippet = %q | %q | %q", in.Before, in.Match, in.After)
	}
}

func TestSearchContentScopeAndSystemPrompt(t *testing.T) {
	l, _ := newSearchLogger(t)
	logTurn(l, "", "r1", "k1",
		textMsg("user", false, "needle in the question"),
		textMsg("assistant", true, "needle in the answer"))

	input, _ := l.SearchContent(context.Background(), SearchQuery{Q: "needle", Scope: ScopeInput})
	reply, _ := l.SearchContent(context.Background(), SearchQuery{Q: "needle", Scope: ScopeReply})
	if len(input.Hits) != 1 || input.Hits[0].Reply || len(reply.Hits) != 1 || !reply.Hits[0].Reply {
		t.Fatalf("scope input=%+v reply=%+v", input.Hits, reply.Hits)
	}
	// The system prompt repeats in every session; it is not searched.
	if got, _ := l.SearchContent(context.Background(), SearchQuery{Q: "secret-system"}); len(got.Hits) != 0 {
		t.Fatalf("system prompt matched: %+v", got.Hits)
	}
}

func TestSearchContentCountsMatchesAndSearchesToolBlocks(t *testing.T) {
	l, _ := newSearchLogger(t)
	turn := l.Begin("", "r1", Session{}, TurnStart{})
	turn.Content(ContentMessage{Role: "assistant", Reply: true, Blocks: []ContentBlock{
		{Type: "text", Text: "nothing here"},
		{Type: "tool_use", Name: "Bash", Text: `{"command":"grep -r TODO . && grep -r todo ."}`},
	}})
	turn.End("", TurnEnd{Status: "ok"})

	res, _ := l.SearchContent(context.Background(), SearchQuery{Q: "todo"})
	if len(res.Hits) != 1 {
		t.Fatalf("hits = %+v", res.Hits)
	}
	h := res.Hits[0]
	if h.Block != 1 || h.BlockType != "tool_use" || h.Name != "Bash" || h.Count != 2 {
		t.Fatalf("tool hit = %+v", h)
	}
}

func TestSearchContentMessagePositionIsPerRequest(t *testing.T) {
	l, _ := newSearchLogger(t)
	logTurn(l, "", "r1", "k1", textMsg("user", false, "alpha"), textMsg("assistant", true, "beta"))
	logTurn(l, "k1", "r2", "k2", textMsg("user", false, "alpha"), textMsg("user", false, "gamma"), textMsg("assistant", true, "alpha again"))

	res, _ := l.SearchContent(context.Background(), SearchQuery{Q: "alpha"})
	pos := map[string][]int{}
	for _, h := range res.Hits {
		pos[h.Req] = append(pos[h.Req], h.Message)
	}
	if len(pos["r1"]) != 1 || pos["r1"][0] != 0 {
		t.Fatalf("r1 positions = %v", pos["r1"])
	}
	got := map[int]bool{}
	for _, p := range pos["r2"] {
		got[p] = true
	}
	if len(pos["r2"]) != 2 || !got[0] || !got[2] {
		t.Fatalf("r2 positions = %v, want messages 0 and 2", pos["r2"])
	}
}

func TestSearchContentLimitKeepsNewestAndSaysSo(t *testing.T) {
	root := t.TempDir()
	clock := time.Now().Add(-time.Hour)
	l, err := open(root, 14*24*time.Hour, func() time.Time { clock = clock.Add(time.Minute); return clock }, WithContentRetention(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	parent := ""
	for i := range 10 {
		key := "k" + string(rune('a'+i))
		logTurn(l, parent, "r"+string(rune('a'+i)), key, textMsg("user", false, "marker "+string(rune('a'+i))))
		parent = key
	}

	res, _ := l.SearchContent(context.Background(), SearchQuery{Q: "marker", Limit: 3})
	if len(res.Hits) != 3 || res.Truncated != TruncatedHits {
		t.Fatalf("hits=%d truncated=%q", len(res.Hits), res.Truncated)
	}
	var reqs []string
	for _, h := range res.Hits {
		reqs = append(reqs, h.Req)
	}
	if strings.Join(reqs, ",") != "rj,ri,rh" {
		t.Fatalf("hits must be the newest first: %v", reqs)
	}
	all, _ := l.SearchContent(context.Background(), SearchQuery{Q: "marker", Limit: 500})
	if len(all.Hits) != 10 || all.Truncated != "" {
		t.Fatalf("limit above the cap: hits=%d truncated=%q", len(all.Hits), all.Truncated)
	}
}

func TestSearchContentSinceSkipsOlderText(t *testing.T) {
	root := t.TempDir()
	base := time.Now().Add(-48 * time.Hour)
	clock := base
	l, err := open(root, 14*24*time.Hour, func() time.Time { return clock }, WithContentRetention(0))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	logTurn(l, "", "old", "k1", textMsg("user", false, "keyword from two days ago"))
	clock = time.Now()
	logTurn(l, "k1", "new", "k2", textMsg("user", false, "keyword from today"))

	res, _ := l.SearchContent(context.Background(), SearchQuery{Q: "keyword", Since: time.Now().Add(-6 * time.Hour)})
	if len(res.Hits) != 1 || res.Hits[0].Req != "new" {
		t.Fatalf("since filter: %+v", res.Hits)
	}
	all, _ := l.SearchContent(context.Background(), SearchQuery{Q: "keyword"})
	if len(all.Hits) != 2 {
		t.Fatalf("without since: %+v", all.Hits)
	}
}

func TestSearchContentStopsOnContextAndReportsIt(t *testing.T) {
	l, _ := newSearchLogger(t)
	logTurn(l, "", "r1", "k1", textMsg("user", false, "findme"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := l.SearchContent(ctx, SearchQuery{Q: "findme"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Truncated != TruncatedTimeout || len(res.Hits) != 0 {
		t.Fatalf("a cancelled search: truncated=%q hits=%d", res.Truncated, len(res.Hits))
	}
}

func TestSearchContentCJKAndSnippetBoundaries(t *testing.T) {
	l, _ := newSearchLogger(t)
	long := strings.Repeat("前文", 80) + "登录失败" + strings.Repeat("后文", 120)
	logTurn(l, "", "r1", "k1", textMsg("user", false, long), textMsg("user", false, "第一行\n第二行，登录\t成功"))

	res, _ := l.SearchContent(context.Background(), SearchQuery{Q: "登录"})
	if len(res.Hits) != 2 {
		t.Fatalf("hits = %+v", res.Hits)
	}
	for _, h := range res.Hits {
		for _, part := range []string{h.Before, h.Match, h.After} {
			if !isValidUTF8(part) {
				t.Fatalf("snippet cut inside a rune: %q", part)
			}
			if strings.ContainsAny(part, "\n\t") {
				t.Fatalf("snippet must be one line: %q", part)
			}
		}
		if h.Match != "登录" {
			t.Fatalf("match = %q", h.Match)
		}
	}
	long1 := res.Hits[len(res.Hits)-1]
	if !strings.HasPrefix(long1.Before, "…") || !strings.HasSuffix(long1.After, "…") {
		t.Fatalf("a long block must be cut with ellipses: %q ... %q", long1.Before, long1.After)
	}
}

func isValidUTF8(s string) bool {
	for _, r := range s {
		if r == '\uFFFD' {
			return false
		}
	}
	return true
}

func TestSearchContentRejectsBadQueriesAndHandlesEmptyLog(t *testing.T) {
	l, _ := newSearchLogger(t)
	if _, err := l.SearchContent(context.Background(), SearchQuery{Q: "   "}); err == nil {
		t.Fatal("an empty query must be refused")
	}
	if _, err := l.SearchContent(context.Background(), SearchQuery{Q: strings.Repeat("x", MaxSearchQueryRunes+1)}); err == nil {
		t.Fatal("an over-long query must be refused")
	}
	res, err := l.SearchContent(context.Background(), SearchQuery{Q: "anything"})
	if err != nil || len(res.Hits) != 0 || res.TotalFiles != 0 || res.Truncated != "" {
		t.Fatalf("empty log: %+v err=%v", res, err)
	}
	var nilLogger *Logger
	if res, err := nilLogger.SearchContent(context.Background(), SearchQuery{Q: "x"}); err != nil || len(res.Hits) != 0 {
		t.Fatalf("a disabled logger must search nothing: %+v %v", res, err)
	}
}

// A hit registers its request, so the console can open its detail even when
// the request is from before the last restart.
func TestSearchContentMakesOldRequestsOpenable(t *testing.T) {
	root := t.TempDir()
	l, err := Open(root, 14*24*time.Hour, WithContentRetention(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	logTurn(l, "", "before-restart", "k1", textMsg("user", false, "remember the milk"))
	l.Close()

	l, err = Open(root, 14*24*time.Hour, WithContentRetention(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := l.Lookup("before-restart"); err != ErrNotFound {
		t.Fatalf("precondition: the request index does not survive a restart, got %v", err)
	}
	res, _ := l.SearchContent(context.Background(), SearchQuery{Q: "milk"})
	if len(res.Hits) != 1 || !res.Hits[0].Detail {
		t.Fatalf("hits = %+v", res.Hits)
	}
	if _, err := l.Lookup("before-restart"); err != nil {
		t.Fatalf("after a hit the detail must open: %v", err)
	}
	if content, err := l.LookupContent("before-restart"); err != nil || len(content.Messages) != 1 {
		t.Fatalf("after a hit the content must open: %v", err)
	}
}

func TestFoldSearch(t *testing.T) {
	cases := []struct {
		text, q string
		count   int
		match   string
	}{
		{"Hello World", "world", 1, "World"},
		{"aaaa", "aa", 2, "aa"}, // matches do not overlap
		{"ÄÖÜ äöü", "äöü", 2, "ÄÖÜ"},
		{"nothing", "x", 0, ""},
		{"", "x", 0, ""},
		{"a", "ab", 0, ""},
	}
	for _, c := range cases {
		start, end, count := foldSearch(c.text, foldRunes(c.q))
		got := ""
		if count > 0 {
			got = c.text[start:end]
		}
		if count != c.count || got != c.match {
			t.Errorf("foldSearch(%q, %q) = %q x%d, want %q x%d", c.text, c.q, got, count, c.match, c.count)
		}
	}
}

// Newest message first, but a message's own blocks stay in reading order.
func TestSearchContentKeepsBlockOrderWithinAMessage(t *testing.T) {
	l, _ := newSearchLogger(t)
	turn := l.Begin("", "r1", Session{}, TurnStart{})
	turn.Content(textMsg("user", false, "first needle"))
	turn.Content(ContentMessage{Role: "assistant", Reply: true, Blocks: []ContentBlock{
		{Type: "text", Text: "reply needle"},
		{Type: "tool_use", Name: "Bash", Text: `{"command":"echo needle"}`},
	}})
	turn.End("", TurnEnd{Status: "ok"})

	res, _ := l.SearchContent(context.Background(), SearchQuery{Q: "needle"})
	var got []string
	for _, h := range res.Hits {
		got = append(got, h.BlockType+":"+string(rune('0'+h.Message))+string(rune('0'+h.Block)))
	}
	// Same-millisecond lines keep the order searchFile produced: the reply
	// message (1) before the question (0), the reply's blocks 0 then 1.
	if strings.Join(got, " ") != "text:10 tool_use:11 text:00" {
		t.Fatalf("hit order = %v", got)
	}
}

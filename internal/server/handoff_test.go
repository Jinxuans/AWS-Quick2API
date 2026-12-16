package server

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quick2api/internal/quick"
)

type sentTail struct {
	kind string
	raw  json.RawMessage
}

// captureTails is a send func that records what went out, as the transport
// would carry it: marshalled.
func captureTails(t *testing.T, into *[]sentTail) func(string, any) {
	t.Helper()
	return func(kind string, v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		*into = append(*into, sentTail{kind, raw})
	}
}

func adoptAll(t *testing.T, srv *Server, tails []sentTail) {
	t.Helper()
	for _, tail := range tails {
		if handled, err := srv.AdoptTail(tail.kind, tail.raw); !handled || err != nil {
			t.Fatalf("AdoptTail(%s) = %v, %v", tail.kind, handled, err)
		}
	}
}

func storedItem(id, text string) map[string]any {
	return map[string]any{"id": id, "output": []any{map[string]any{"type": "message", "text": text}}}
}

func userItem(text string) []json.RawMessage {
	return []json.RawMessage{json.RawMessage(`{"type":"message","role":"user","content":"` + text + `"}`)}
}

// An exported store imported elsewhere answers the same chain lookups, and an
// entry keeps the deadline it had: moving it neither lengthens nor shortens
// its life.
func TestResponseStoreExportImportKeepsChainsAndDeadlines(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }
	from := newResponseStore()
	from.now = clock
	from.put("r1", "k", "", storedItem("r1", "a"), userItem("q1"))
	now = now.Add(40 * time.Minute)
	from.put("r2", "k", "r1", storedItem("r2", "b"), userItem("q2"))
	from.put("solo", "k2", "", storedItem("solo", "c"), userItem("q3"))
	now = now.Add(15 * time.Minute) // r1 has five minutes left, r2 and solo fifty

	moved := func() *responseStore {
		to := newResponseStore()
		to.now = clock
		for _, tail := range from.export() {
			raw, err := json.Marshal(tail)
			if err != nil {
				t.Fatal(err)
			}
			var received responseTail
			if err := json.Unmarshal(raw, &received); err != nil {
				t.Fatal(err)
			}
			if err := to.importTail(received); err != nil {
				t.Fatal(err)
			}
		}
		return to
	}

	to := moved()
	last, items, ok := to.get("r2", "k")
	if !ok || last.id != "r2" {
		t.Fatalf("chain lookup after the move: %v %v", last, ok)
	}
	if got := string(joinRaw(items)); !strings.Contains(got, "q1") || !strings.Contains(got, `"a"`) || !strings.Contains(got, "q2") || !strings.Contains(got, `"b"`) {
		t.Fatalf("the chain lost items: %s", got)
	}
	if _, _, ok := to.get("r2", "k2"); ok {
		t.Fatal("a response must stay private to the key that made it")
	}

	// r1's deadline passes six minutes on, though it arrived only now: its
	// descendant is unusable with it, while an unrelated entry lives on.
	later := moved()
	now = now.Add(6 * time.Minute)
	if _, _, ok := later.get("r2", "k"); ok {
		t.Fatal("an expired ancestor must make the chain not found")
	}
	if _, _, ok := later.get("solo", "k2"); !ok {
		t.Fatal("an entry within its deadline must survive the move")
	}
}

// What a store may not keep, an import may not keep either.
func TestResponseStoreImportKeepsTheStoresLimits(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }

	expired := newResponseStore()
	expired.now = clock
	tail, ok := newResponseTail("old", "k", "", storedItem("old", "a"), userItem("q"), now.Add(-time.Second))
	if !ok {
		t.Fatal("tail")
	}
	if err := expired.importTail(tail); err != nil || len(expired.entries) != 0 {
		t.Fatalf("an expired entry must not be imported: %v, %d entries", err, len(expired.entries))
	}

	source := newResponseStore()
	source.now = clock
	for _, id := range []string{"r1", "r2", "r3"} {
		source.put(id, "k", "", storedItem(id, "same size"), userItem("q"))
	}
	size := source.entries["r1"].size
	small := newResponseStore()
	small.now = clock
	small.keyMaxBytes = 2*size + size/2
	for _, tail := range source.export() {
		if err := small.importTail(tail); err != nil {
			t.Fatal(err)
		}
	}
	if _, kept := small.entries["r1"]; kept || len(small.entries) != 2 || small.keyBytes["k"] > small.keyMaxBytes {
		t.Fatalf("the oldest entry must make room for the key's share: %d entries, %d bytes", len(small.entries), small.keyBytes["k"])
	}
}

// Responses stored before the handoff reach the successor as a snapshot and
// those stored after it one by one; a client chains from either there.
func TestHandoffForwardsStoredResponses(t *testing.T) {
	old, successor := newTestServer(t), newTestServer(t)
	old.putResponse("r1", "k", "", storedItem("r1", "a"), userItem("q1"))
	var tails []sentTail
	old.BeginHandoff(captureTails(t, &tails))
	old.putResponse("r2", "k", "r1", storedItem("r2", "b"), userItem("q2"))
	if len(tails) != 2 || tails[0].kind != responseTailKind || tails[1].kind != responseTailKind {
		t.Fatalf("tails = %v", tails)
	}
	adoptAll(t, successor, tails)
	if _, items, ok := successor.responses.get("r2", "k"); !ok || len(items) != 4 {
		t.Fatalf("the successor must resolve the whole chain: %d items, %v", len(items), ok)
	}
}

// A request that finished after the handoff is booked by the successor as it
// would have been here, and the draining process books nothing.
func TestAdoptedRequestTailBooksLikeALocalOne(t *testing.T) {
	const key = "sk-test-secret"
	old, successor, local := newTestServer(t), newTestServer(t), newTestServer(t)
	var tails []sentTail
	old.BeginHandoff(captureTails(t, &tails))

	usage := &quick.TurnUsage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 5, CacheWriteTokens: 7, CostUSD: 0.01, ServedModelID: "us.anthropic.claude-sonnet-4-5"}
	m := chatMetrics{
		id: "chatcmpl-1", model: "gpt-4o", catalogModel: "claude-sonnet-4-5", account: "t1", stream: true,
		started: time.Now().Add(-1500 * time.Millisecond), status: "ok", httpStatus: 200, usage: usage,
		toolCalls: 1, ttft: 300 * time.Millisecond, sessionID: "s1", sessionNew: true, apiKey: key,
	}
	for _, srv := range []*Server{old, local} {
		srv.recordChatMetrics(m)
		srv.recordServed("t1", "smart", usage)
	}
	if got := old.metrics.Snapshot().Totals.Requests; got != 0 || old.served.lookup("t1", "smart", "") != "" {
		t.Fatalf("a draining process must not keep its own books: %d requests", got)
	}
	adoptAll(t, successor, tails)

	book := func(srv *Server) (totals string, usage string, tokens string, served string) {
		snap := srv.metrics.Snapshot().Totals
		snap.AvgLatencyMs = 0 // measured at slightly different instants
		raw, _ := json.Marshal(snap)
		days, _ := json.Marshal(srv.keys.UsageDays(key))
		_, used := srv.keys.Lookup(key)
		var prom bytes.Buffer
		srv.writePrometheus(&prom, time.Now())
		var counters []string
		for _, line := range strings.Split(prom.String(), "\n") {
			if strings.HasPrefix(line, "quick2api_requests_total") || strings.HasPrefix(line, "quick2api_tokens_total") {
				counters = append(counters, line)
			}
		}
		return string(raw), string(days), strings.Join(counters, "\n") + "\n" + string(rune('0'+used.Tokens%10)) + "/" + srv.served.lookup("t1", "smart", ""), ""
	}
	wantTotals, wantDays, wantTokens, _ := book(local)
	gotTotals, gotDays, gotTokens, _ := book(successor)
	if gotTotals != wantTotals || gotDays != wantDays || gotTokens != wantTokens {
		t.Fatalf("adopted tail booked differently:\ntotals %s\n   vs  %s\ndays %s\n vs %s\ncounters %s\n vs %s", gotTotals, wantTotals, gotDays, wantDays, gotTokens, wantTokens)
	}
	if _, used := successor.keys.Lookup(key); used.Tokens != 132 {
		t.Fatalf("the key must be charged what the request used: %d tokens", used.Tokens)
	}
	if successor.served.lookup("t1", "smart", "") != "claude-sonnet-4-5" {
		t.Fatal("the served model report must reach the successor")
	}
}

func TestAdoptTailIgnoresKindsItDoesNotOwn(t *testing.T) {
	srv := newTestServer(t)
	if handled, err := srv.AdoptTail("quick.dormant", json.RawMessage(`{}`)); handled || err != nil {
		t.Fatalf("a quick tail: %v %v", handled, err)
	}
	if handled, err := srv.AdoptTail(requestTailKind, json.RawMessage(`{`)); !handled || err == nil {
		t.Fatalf("a torn request tail must be reported: %v %v", handled, err)
	}
}

// The handoff writes the files the successor owns once, with everything up to
// the switch, and this process writes none of them after it.
func TestHandoffStopsStateFiles(t *testing.T) {
	srv := newTestServer(t)
	dir := t.TempDir()
	usage, cache, sessions := filepath.Join(dir, "usage.json"), filepath.Join(dir, "cache.json"), filepath.Join(dir, "sessions.json")
	if _, err := srv.EnableUsageState(usage); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.EnablePromptCacheState(cache); err != nil {
		t.Fatal(err)
	}
	if err := srv.EnableAdminSessionState(sessions); err != nil {
		t.Fatal(err)
	}
	// Finished just before the switch: the successor must find it in the file.
	srv.recordChatMetrics(chatMetrics{id: "chatcmpl-1", account: "t1", started: time.Now(), status: "ok", httpStatus: 200})

	if err := srv.BeginHandoff(func(string, any) {}); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(usage); err != nil || !bytes.Contains(data, []byte("chatcmpl-1")) {
		t.Fatalf("the request finished before the switch is not in the usage file: %v %s", err, data)
	}
	snapshot := func() map[string]string {
		files := make(map[string]string)
		for _, path := range []string{usage, cache, sessions} {
			data, err := os.ReadFile(path)
			if err != nil && !os.IsNotExist(err) {
				t.Fatal(err)
			}
			files[filepath.Base(path)] = string(data)
		}
		return files
	}
	before := snapshot()

	// Dirty after the switch, so a write would have something to write.
	srv.recordChatMetrics(chatMetrics{id: "chatcmpl-2", account: "t1", started: time.Now(), status: "ok", httpStatus: 200})
	if err := srv.FlushState(); err != nil {
		t.Fatal(err)
	}
	// The console refuses sign-ins now, so a session is created directly:
	// the file must stay unwritten even for one that still gets in.
	if _, _, err := srv.adminAuth.createSession(time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}
	if after := snapshot(); !maps.Equal(before, after) {
		t.Fatalf("files written after the handoff:\nbefore %v\nafter  %v", before, after)
	}

	// A console edit would write the configuration or the key policies.
	w := updAdmin(srv, nil, http.MethodPost, "/admin/keys/policy", `{}`)
	if w.Code != http.StatusServiceUnavailable || errorCode(w.Body.String()) != "server_restarting" {
		t.Fatalf("a console edit during the handoff: %d %s", w.Code, w.Body.String())
	}
}

// With a master, the update hands over instead of draining and restarting.
func TestUpdateApplyWithSeamlessAsksTheMasterNotARestart(t *testing.T) {
	g := newFakeGitHub(t, "v1.1.0")
	srv, cookie, exe := updateServer(t, g, "v1.0.0")
	calls := 0
	srv.SetSeamless(func() error { calls++; return nil })
	if info := checkUpdate(t, srv, cookie, ""); !info.Seamless {
		t.Fatal("the console must be told the update hands over, so it does not warn of a restart")
	}

	w := updAdmin(srv, cookie, http.MethodPost, "/admin/update/apply", `{"tag":"v1.1.0"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("apply: %d %s", w.Code, w.Body.String())
	}
	var resp map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["status"] != "restarting" || resp["to"] != "v1.1.0" {
		t.Fatalf("the console expects its usual answer: %v", resp)
	}
	if calls != 1 || read(t, exe) != newProgram {
		t.Fatalf("handoff requested %d times, exe=%q", calls, read(t, exe))
	}
	select {
	case <-srv.RestartRequested():
		t.Fatal("the process is not restarted: the master starts its successor")
	case <-time.After(200 * time.Millisecond):
	}
	if srv.update.draining.Load() {
		t.Fatal("this process drains only when the master tells it to hand off")
	}
	if info := checkUpdate(t, srv, cookie, ""); !info.Applying {
		t.Fatal("the console must see the update as running until the handoff ends")
	}
}

// A handoff the master refuses leaves the running version serving and the
// console free to try again.
func TestUpdateApplyWithSeamlessReportsAFailedHandoff(t *testing.T) {
	g := newFakeGitHub(t, "v1.1.0")
	srv, cookie, exe := updateServer(t, g, "v1.0.0")
	srv.SetSeamless(func() error { return os.ErrDeadlineExceeded })

	w := updAdmin(srv, cookie, http.MethodPost, "/admin/update/apply", `{"tag":"v1.1.0"}`)
	if w.Code != http.StatusInternalServerError || errorCode(w.Body.String()) != "handoff_failed" || !strings.Contains(w.Body.String(), os.ErrDeadlineExceeded.Error()) {
		t.Fatalf("apply: %d %s", w.Code, w.Body.String())
	}
	if srv.update.applying.Load() || srv.update.draining.Load() {
		t.Fatal("a failed handoff must leave the update free to be tried again")
	}
	select {
	case <-srv.RestartRequested():
		t.Fatal("a failed handoff must not restart")
	default:
	}
	if read(t, exe) != newProgram {
		t.Fatal("the file stays installed: the master's own retry and rollback cover it")
	}
}

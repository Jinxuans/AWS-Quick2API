package convlog

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const day48h = 48 * time.Hour

// writeSessionFile writes a session file by hand under sessions/ and returns
// its path. rel is slash-separated.
func writeSessionFile(t *testing.T, root, rel, content string) string {
	t.Helper()
	path := filepath.Join(root, sessionsDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func openLog(t *testing.T, root string) *Logger {
	t.Helper()
	l, err := Open(root, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	return l
}

// A turn_start without a turn_end is closed once: the file gains an
// "interrupted" turn_end, the result names what is known of the request, and a
// second run finds nothing.
func TestRecoverInterruptedClosesUnfinishedTurn(t *testing.T) {
	root := t.TempDir()
	l, err := Open(root, 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	session := Session{Protocol: "openai_chat"}
	done := l.Begin("", "r-done", session, TurnStart{Model: "quick-opus-5.5", Stream: false, Msgs: 1})
	done.End("k1", TurnEnd{Status: "ok", HTTP: 200, Attempts: 1})
	cut := l.Begin("k1", "r-cut", session, TurnStart{Model: "claude-opus-4-5", Stream: true, Msgs: 3})
	cut.Attempt(Attempt{N: 1, Account: "acc-1"})
	cut.AttemptEnd(AttemptEnd{N: 1, Retry: "rotate_account"})
	cut.Attempt(Attempt{N: 2, Account: "acc-2"})
	sid := cut.SessionID()
	l.Close() // the process "dies" here: r-cut never ended

	l = openLog(t, root)
	before := time.Now()
	got := l.RecoverInterrupted(day48h)
	if len(got) != 1 {
		t.Fatalf("exactly the unfinished turn must be recovered: %+v", got)
	}
	r := got[0]
	if r.Req != "r-cut" || r.SID != sid || r.Model != "quick-smart" || !r.Stream || r.AccountID != "acc-2" {
		t.Fatalf("recovered request: %+v", r)
	}
	if r.Start.IsZero() || r.Last.Before(r.Start) || r.Last.After(before) {
		t.Fatalf("start %v / last %v must bracket the logged events", r.Start, r.Last)
	}

	// It is on disk now, not only queued.
	files := sessionFiles(t, root)
	if len(files) != 1 {
		t.Fatalf("the two turns share one session file: %v", files)
	}
	lines := readLines(t, files[0])
	last := lines[len(lines)-1]
	if last["type"] != "turn_end" || last["req"] != "r-cut" || last["status"] != "interrupted" || last["http"] != float64(0) ||
		last["attempts"] != float64(2) {
		t.Fatalf("appended line: %v", last)
	}
	if msg, _ := last["error"].(map[string]any)["msg"].(string); msg != "the gateway stopped before the reply finished" {
		t.Fatalf("error message: %v", last["error"])
	}
	if last["latency_ms"] != float64(r.Last.Sub(r.Start).Milliseconds()) {
		t.Fatalf("latency %v must run from turn_start to the last event %v", last["latency_ms"], r.Last.Sub(r.Start))
	}

	if again := l.RecoverInterrupted(day48h); len(again) != 0 {
		t.Fatalf("a second run must find nothing: %+v", again)
	}
	if after := readLines(t, files[0]); len(after) != len(lines) {
		t.Fatalf("a second run must not write: %d -> %d lines", len(lines), len(after))
	}

	// The request index is empty after the restart: the session names it.
	if _, err := l.Lookup("r-cut"); err == nil {
		t.Fatal("a fresh logger has no request index")
	}
	detail, err := l.LookupInSession("r-cut", sid)
	if err != nil {
		t.Fatalf("lookup through the session: %v", err)
	}
	status := map[string]string{}
	for _, turn := range detail.Turns {
		status[turn.Req] = turn.Status
	}
	if detail.SID != sid || status["r-cut"] != "interrupted" || status["r-done"] != "ok" {
		t.Fatalf("detail %+v, turn statuses %v", detail, status)
	}
	if !strings.HasPrefix(detail.File, sessionsDir+"/") || !strings.HasSuffix(detail.File, "_"+sid+".jsonl") {
		t.Fatalf("detail file %q", detail.File)
	}
}

// Times, counts and the model come from the file: latency is the last event of
// the request minus its turn_start, an unmappable model is "unknown", and a
// request with a turn_end is never returned.
func TestRecoverInterruptedReadsTimesAndModelFromTheFile(t *testing.T) {
	root := t.TempDir()
	base := time.Now().Add(-time.Hour).UnixMilli()
	content := strings.Join([]string{
		fmt.Sprintf(`{"t":%d,"type":"session","sid":"s_hand","protocol":"anthropic"}`, base),
		fmt.Sprintf(`{"t":%d,"type":"turn_start","req":"a","model":"not-a-model","stream":true,"msgs":1}`, base+10),
		fmt.Sprintf(`{"t":%d,"type":"turn_start","req":"b","model":"quick-fast","stream":false,"msgs":1}`, base+20),
		fmt.Sprintf(`{"t":%d,"type":"attempt","req":"a","n":1,"account":"acc-7"}`, base+30),
		fmt.Sprintf(`{"t":%d,"type":"turn_end","req":"b","status":"ok","http":200,"latency_ms":40,"attempts":1}`, base+60),
		fmt.Sprintf(`{"t":%d,"type":"message","req":"a","role":"assistant","partial":true,"blocks":[]}`, base+5010),
		"",
	}, "\n")
	writeSessionFile(t, root, "2026/12/17/2026-12-17T10-00-00_s_hand.jsonl", content)
	l := openLog(t, root)

	got := l.RecoverInterrupted(day48h)
	if len(got) != 1 {
		t.Fatalf("only request a is unfinished: %+v", got)
	}
	r := got[0]
	if r.Req != "a" || r.SID != "s_hand" || r.Model != "unknown" || !r.Stream || r.AccountID != "acc-7" ||
		r.Start.UnixMilli() != base+10 || r.Last.UnixMilli() != base+5010 {
		t.Fatalf("recovered request: %+v", r)
	}
	lines := readLines(t, filepath.Join(root, sessionsDir, "2026", "12", "17", "2026-12-17T10-00-00_s_hand.jsonl"))
	last := lines[len(lines)-1]
	if last["latency_ms"] != float64(5000) || last["attempts"] != float64(1) {
		t.Fatalf("turn_end: %v", last)
	}
}

// Files not written within the window are left alone.
func TestRecoverInterruptedSkipsFilesOlderThanTheWindow(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	open := fmt.Sprintf(`{"t":%d,"type":"turn_start","req":"old","model":"quick-fast"}`+"\n", now.Add(-72*time.Hour).UnixMilli())
	oldPath := writeSessionFile(t, root, "2026/12/10/2026-12-10T10-00-00_s_old.jsonl", open)
	stale := now.Add(-72 * time.Hour)
	if err := os.Chtimes(oldPath, stale, stale); err != nil {
		t.Fatal(err)
	}
	l := openLog(t, root)

	if got := l.RecoverInterrupted(day48h); len(got) != 0 {
		t.Fatalf("a file older than the window must be skipped: %+v", got)
	}
	if data, _ := os.ReadFile(oldPath); string(data) != open {
		t.Fatalf("the old file must stay as it was: %q", data)
	}
	if got := l.RecoverInterrupted(100 * time.Hour); len(got) != 1 {
		t.Fatalf("a wider window reaches it: %+v", got)
	}
}

// Only the last MiB is read. A turn_start further back is not recovered, one
// inside the tail is, and the line the cut falls in is dropped without error.
func TestRecoverInterruptedReadsOnlyTheLastMiB(t *testing.T) {
	root := t.TempDir()
	base := time.Now().Add(-time.Hour).UnixMilli()
	pad := strings.Repeat("x", 900)
	filler := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, `{"t":%d,"type":"message","req":"fill","role":"user","pad":"%s"}`+"\n", base+int64(i), pad)
		}
		return b.String()
	}
	head := fmt.Sprintf(`{"t":%d,"type":"session","sid":"s_big","protocol":"anthropic"}`+"\n"+
		`{"t":%d,"type":"turn_start","req":"far","model":"quick-fast"}`+"\n", base, base+1)
	tail := fmt.Sprintf(`{"t":%d,"type":"turn_start","req":"near","model":"quick-smart"}`+"\n", base+9000)
	path := writeSessionFile(t, root, "2026/12/17/2026-12-17T11-00-00_s_big.jsonl", head+filler(2000)+tail)
	if info, _ := os.Stat(path); info.Size() < recoveryTailBytes+recoveryTailBytes/2 {
		t.Fatalf("test file too small to cut: %d", info.Size())
	}
	l := openLog(t, root)

	got := l.RecoverInterrupted(day48h)
	if len(got) != 1 || got[0].Req != "near" || got[0].Model != "quick-smart" {
		t.Fatalf("only the turn inside the last MiB is recovered: %+v", got)
	}
	if again := l.RecoverInterrupted(day48h); len(again) != 0 {
		t.Fatalf("second run: %+v", again)
	}

	// A file whose unfinished turn is out of reach is handled without error or writes.
	far := writeSessionFile(t, root, "2026/12/17/2026-12-17T12-00-00_s_far.jsonl",
		fmt.Sprintf(`{"t":%d,"type":"turn_start","req":"gone","model":"quick-fast"}`+"\n", base)+filler(2000))
	before, _ := os.ReadFile(far)
	if got := l.RecoverInterrupted(day48h); len(got) != 0 {
		t.Fatalf("a turn_start out of reach is not recovered: %+v", got)
	}
	if after, _ := os.ReadFile(far); string(after) != string(before) {
		t.Fatal("the file must not change")
	}
}

// A crash can leave a torn last line. The turn_end must start on a line of its
// own, so the rest of the file still parses.
func TestRecoverInterruptedAfterATornLine(t *testing.T) {
	root := t.TempDir()
	base := time.Now().Add(-time.Minute).UnixMilli()
	content := fmt.Sprintf(`{"t":%d,"type":"turn_start","req":"t1","model":"quick-fast"}`+"\n", base) +
		`{"t":1,"type":"mess`
	path := writeSessionFile(t, root, "2026/12/17/2026-12-17T13-00-00_s_torn.jsonl", content)
	l := openLog(t, root)

	if got := l.RecoverInterrupted(day48h); len(got) != 1 || got[0].Req != "t1" {
		t.Fatalf("recovered: %+v", got)
	}
	data, _ := os.ReadFile(path)
	rows := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(rows) != 3 || !strings.HasPrefix(rows[2], `{"t":`) || !strings.Contains(rows[2], `"type":"turn_end"`) {
		t.Fatalf("the turn_end must be its own line: %q", rows)
	}
	if again := l.RecoverInterrupted(day48h); len(again) != 0 {
		t.Fatalf("second run: %+v", again)
	}
}

func TestLookupInSessionOnlyMatchesTheSessionFile(t *testing.T) {
	root := t.TempDir()
	base := time.Now().UnixMilli()
	writeSessionFile(t, root, "2026/12/17/2026-12-17T10-00-00_s_abc.jsonl",
		fmt.Sprintf(`{"t":%d,"type":"turn_start","req":"r1","model":"quick-fast"}`+"\n", base))
	writeSessionFile(t, root, "2026/12/17/2026-12-17T10-00-00_s_abc.content.jsonl",
		fmt.Sprintf(`{"t":%d,"type":"message","req":"r1"}`+"\n", base))
	l := openLog(t, root)

	if d, err := l.LookupInSession("r1", "s_abc"); err != nil || d.SID != "s_abc" || len(d.Events) != 1 {
		t.Fatalf("known session: %+v %v", d, err)
	}
	for _, sid := range []string{"abc", "s_ab", "s_abc.content", "", "../s_abc", `..\s_abc`, "s_abc/x", strings.Repeat("a", 65)} {
		if _, err := l.LookupInSession("r1", sid); err != ErrNotFound {
			t.Errorf("session %q: got %v, want ErrNotFound", sid, err)
		}
	}
	if _, err := l.LookupInSession("other", "s_abc"); err != ErrNotFound {
		t.Errorf("a request that is not in the session: %v", err)
	}
	for sid, want := range map[string]bool{"s_abc": true, "A-z_09": true, "": false, "a.b": false, "a/b": false, "a b": false, strings.Repeat("a", 64): true, strings.Repeat("a", 65): false} {
		if got := ValidSessionID(sid); got != want {
			t.Errorf("ValidSessionID(%q) = %t", sid, got)
		}
	}
}

func TestRecoverInterruptedOnNilLogger(t *testing.T) {
	var l *Logger
	if got := l.RecoverInterrupted(day48h); got != nil {
		t.Fatalf("a disabled logger recovers nothing: %v", got)
	}
	if _, err := l.LookupInSession("r", "s_x"); err != ErrNotFound {
		t.Fatalf("a disabled logger finds nothing: %v", err)
	}
}

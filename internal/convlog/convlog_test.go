package convlog

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type line map[string]any

func sessionFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	_ = filepath.WalkDir(filepath.Join(root, sessionsDir), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && entry.Name() != indexName {
			files = append(files, path)
		}
		return nil
	})
	return files
}

func readLines(t *testing.T, path string) []line {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var lines []line
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var parsed line
		if err := json.Unmarshal(scanner.Bytes(), &parsed); err != nil {
			t.Fatalf("invalid JSONL line %q: %v", scanner.Text(), err)
		}
		lines = append(lines, parsed)
	}
	return lines
}

func types(lines []line) string {
	kinds := make([]string, len(lines))
	for i, l := range lines {
		kinds[i], _ = l["type"].(string)
	}
	return strings.Join(kinds, ",")
}

func TestSessionContinuesAcrossTurnsAndRestart(t *testing.T) {
	root := t.TempDir()
	session := Session{Protocol: "anthropic", Client: "claude-cli/2.0"}

	l, err := Open(root, 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	first := l.Begin("", "r1", session, TurnStart{Model: "quick-opus-5.5", Msgs: 1})
	if !first.New {
		t.Fatal("a request without history must start a session")
	}
	first.End("k1", TurnEnd{Status: "ok", HTTP: 200})
	second := l.Begin("k1", "r2", session, TurnStart{Model: "quick-opus-5.5", Msgs: 3})
	if second.New {
		t.Fatal("a request continuing k1 must stay in its session")
	}
	second.End("k2", TurnEnd{Status: "ok", HTTP: 200})
	l.Close()

	// The persisted index carries the link across a restart.
	l, err = Open(root, 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	third := l.Begin("k2", "r3", session, TurnStart{Model: "quick-sonnet-5.5", Msgs: 5})
	if third.New {
		t.Fatal("the session must continue after a restart")
	}
	third.End("", TurnEnd{Status: "upstream_error", HTTP: 502})
	other := l.Begin("compacted", "r4", session, TurnStart{Msgs: 2})
	if !other.New {
		t.Fatal("an unknown prefix must start a session")
	}
	l.Close()

	files := sessionFiles(t, root)
	if len(files) != 2 {
		t.Fatalf("expected two session files, got %v", files)
	}
	var main []line
	for _, file := range files {
		if lines := readLines(t, file); len(lines) > len(main) {
			main = lines
		}
	}
	if got := types(main); got != "session,turn_start,turn_end,turn_start,turn_end,turn_start,turn_end" {
		t.Fatalf("unexpected event sequence: %s", got)
	}
	if main[0]["protocol"] != "anthropic" || main[0]["client"] != "claude-cli/2.0" {
		t.Fatalf("session header missing fields: %v", main[0])
	}
	if main[3]["req"] != "r2" || main[3]["parent"] != "k1" || main[4]["key"] != "k2" {
		t.Fatalf("turn lines must chain parent to key: %v / %v", main[3], main[4])
	}
	if main[5]["model"] != "quick-sonnet-5.5" {
		t.Fatalf("model belongs to each turn: %v", main[5])
	}
}

func TestRetentionRemovesExpiredSessions(t *testing.T) {
	root := t.TempDir()
	start := time.Now()
	retention := 14 * 24 * time.Hour

	l, err := open(root, retention, func() time.Time { return start })
	if err != nil {
		t.Fatal(err)
	}
	turn := l.Begin("", "r1", Session{Protocol: "openai_chat"}, TurnStart{})
	turn.End("old", TurnEnd{Status: "ok"})
	l.Reject(Rejected{Method: "POST", Path: "/v1/messages", HTTP: 401})
	l.Close()

	stale := start.Add(-time.Hour)
	for _, file := range append(sessionFiles(t, root), mustGlob(t, filepath.Join(root, "rejected-*.jsonl"))...) {
		if err := os.Chtimes(file, stale, stale); err != nil {
			t.Fatal(err)
		}
	}

	later := start.Add(retention + time.Minute)
	l, err = open(root, retention, func() time.Time { return later })
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if files := sessionFiles(t, root); len(files) != 0 {
		t.Fatalf("expired session files survived: %v", files)
	}
	if rejected := mustGlob(t, filepath.Join(root, "rejected-*.jsonl")); len(rejected) != 0 {
		t.Fatalf("expired rejected log survived: %v", rejected)
	}
	if next := l.Begin("old", "r2", Session{}, TurnStart{}); !next.New {
		t.Fatal("an expired link must not continue a deleted session")
	}
}

func mustGlob(t *testing.T, pattern string) []string {
	t.Helper()
	matches, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

func TestEncodePutsHeaderFirst(t *testing.T) {
	at := time.UnixMilli(1763857860123)
	got := string(encode(at, "attempt", "msg_1", Attempt{N: 2, Account: "acct-3", Path: "import"}))
	want := `{"t":1763857860123,"type":"attempt","req":"msg_1","n":2,"account":"acct-3","path":"import"}` + "\n"
	if got != want {
		t.Fatalf("encode:\n got %s\nwant %s", got, want)
	}
}

func TestNilLoggerIsNoOp(t *testing.T) {
	var l *Logger
	turn := l.Begin("", "r1", Session{}, TurnStart{})
	turn.Message(Message{Role: "user"})
	turn.Attempt(Attempt{})
	turn.AttemptEnd(AttemptEnd{})
	turn.End("k", TurnEnd{})
	l.Reject(Rejected{})
	l.Flush()
	l.Close()
}

// A request still running shows its lines so far, and the session lists it
// without a status.
func TestLookupShowsRunningRequest(t *testing.T) {
	l, err := Open(t.TempDir(), 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	session := Session{Protocol: "anthropic"}
	done := l.Begin("", "r1", session, TurnStart{Model: "quick-opus-5.5"})
	done.End("k1", TurnEnd{Status: "ok", HTTP: 200, LatencyMs: 900, Attempts: 1})
	running := l.Begin("k1", "r2", session, TurnStart{Model: "quick-sonnet-5.5"})
	running.Attempt(Attempt{N: 1, Account: "a1", Path: "reuse", Thread: "th-1"})

	detail, err := l.Lookup("r2")
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, raw := range detail.Events {
		var event struct{ Type, Req string }
		_ = json.Unmarshal(raw, &event)
		if event.Req != "r2" {
			t.Fatalf("foreign line in detail: %s", raw)
		}
		kinds = append(kinds, event.Type)
	}
	if strings.Join(kinds, ",") != "turn_start,attempt" {
		t.Fatalf("unexpected running events: %v", kinds)
	}
	if len(detail.Turns) != 2 || detail.Turns[0].Status != "ok" || detail.Turns[0].Attempts != 1 ||
		detail.Turns[1].Req != "r2" || detail.Turns[1].Status != "" || detail.Turns[1].Model != "quick-sonnet-5.5" {
		t.Fatalf("unexpected session outline: %+v", detail.Turns)
	}
	if detail.Session == nil || !strings.Contains(string(detail.Session), `"protocol":"anthropic"`) {
		t.Fatalf("missing session header: %s", detail.Session)
	}
	if _, err := l.Lookup("never-logged"); err != ErrNotFound {
		t.Fatalf("unknown request: got %v, want ErrNotFound", err)
	}
}

// Content goes to a sibling file: a system prompt once per sha, messages per
// request, and LookupContent returns the prompt the request used.
func TestContentLookupAndSystemOncePerSession(t *testing.T) {
	root := t.TempDir()
	l, err := Open(root, 14*24*time.Hour, WithContentRetention(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	session := Session{Protocol: "anthropic"}
	system := ContentSystem{SHA: "abc", Text: "be terse", Bytes: 8}

	first := l.Begin("", "r1", session, TurnStart{SystemSHA: "abc"})
	first.System(system)
	first.Message(Message{Role: "user", Blocks: []Block{{Type: "text", Chars: 2}}})
	first.Content(ContentMessage{Role: "user", Blocks: []ContentBlock{{Type: "text", Text: "hi", Bytes: 2}}})
	first.End("k1", TurnEnd{Status: "ok"})
	second := l.Begin("k1", "r2", session, TurnStart{SystemSHA: "abc"})
	second.System(system)
	second.Content(ContentMessage{Role: "assistant", Reply: true, Partial: true, Blocks: []ContentBlock{{Type: "text", Text: "par", Bytes: 3}}})
	silent := l.Begin("k1", "r3", session, TurnStart{SystemSHA: "abc"})
	silent.End("", TurnEnd{Status: "ok"})

	content, err := l.LookupContent("r2")
	if err != nil {
		t.Fatal(err)
	}
	if content.System == nil || content.System.Text != "be terse" || len(content.Messages) != 1 ||
		!content.Messages[0].Partial || content.Messages[0].Blocks[0].Text != "par" {
		t.Fatalf("unexpected content: %+v", content)
	}
	if _, err := l.LookupContent("r3"); err != ErrNotFound {
		t.Fatalf("a request without text: got %v, want ErrNotFound", err)
	}
	if _, err := l.LookupContent("never-logged"); err != ErrNotFound {
		t.Fatalf("unknown request: got %v, want ErrNotFound", err)
	}

	var contentPath string
	for _, file := range sessionFiles(t, root) {
		if strings.HasSuffix(file, contentSuffix) {
			contentPath = file
		}
	}
	if got := types(readLines(t, contentPath)); got != "system,message,message" {
		t.Fatalf("the system prompt must be written once per session file: %s", got)
	}
	if _, err := os.Stat(strings.TrimSuffix(contentPath, contentSuffix) + ".jsonl"); err != nil {
		t.Fatalf("content file must sit next to its session file: %v", err)
	}
	// The metadata file holds no text.
	for _, file := range sessionFiles(t, root) {
		if raw, _ := os.ReadFile(file); !strings.HasSuffix(file, contentSuffix) && strings.Contains(string(raw), "be terse") {
			t.Fatalf("text reached the metadata file %s", file)
		}
	}
}

// Content files expire on their own retention; session files stay.
func TestContentRetentionKeepsMetadata(t *testing.T) {
	root := t.TempDir()
	start := time.Now()
	retention, contentRetention := 14*24*time.Hour, 24*time.Hour

	l, err := open(root, retention, func() time.Time { return start }, WithContentRetention(contentRetention))
	if err != nil {
		t.Fatal(err)
	}
	turn := l.Begin("", "r1", Session{Protocol: "openai_chat"}, TurnStart{SystemSHA: "abc"})
	turn.System(ContentSystem{SHA: "abc", Text: "sys"})
	turn.Content(ContentMessage{Role: "user", Blocks: []ContentBlock{{Type: "text", Text: "hello"}}})
	turn.End("k1", TurnEnd{Status: "ok"})
	l.Close()

	stale := start.Add(-time.Hour)
	for _, file := range sessionFiles(t, root) {
		if err := os.Chtimes(file, stale, stale); err != nil {
			t.Fatal(err)
		}
	}
	later := start.Add(contentRetention + time.Minute)
	l, err = open(root, retention, func() time.Time { return later }, WithContentRetention(contentRetention))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	files := sessionFiles(t, root)
	if len(files) != 1 || strings.HasSuffix(files[0], contentSuffix) {
		t.Fatalf("expected only the metadata file to survive, got %v", files)
	}
	next := l.Begin("k1", "r2", Session{}, TurnStart{SystemSHA: "abc"})
	if next.New {
		t.Fatal("the session must continue after its text expired")
	}
	if _, err := l.Lookup("r2"); err != nil {
		t.Fatalf("metadata lookup after content expiry: %v", err)
	}
	if _, err := l.LookupContent("r2"); err != ErrNotFound {
		t.Fatalf("expired text: got %v, want ErrNotFound", err)
	}
}

// A failed rename (Windows refuses it while another process holds the index
// open) must not leave the rewritten index behind as a temp file.
func TestRewriteIndexRemovesTempOnRenameFailure(t *testing.T) {
	root := t.TempDir()
	l, err := Open(root, 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	orig := renameFile
	defer func() { renameFile = orig }()
	renameFile = func(oldpath, newpath string) error {
		return errors.New("the process cannot access the file because it is being used by another process")
	}
	if err := l.rewriteIndex(); err == nil {
		t.Fatal("expected the injected rename failure")
	}
	if temps, _ := filepath.Glob(filepath.Join(root, sessionsDir, indexName+".*.tmp")); len(temps) != 0 {
		t.Fatalf("a failed rename left temp files behind: %v", temps)
	}
}

// Temps an interrupted write left behind are swept once they are old enough;
// a write still in progress keeps its temp file.
func TestSweepRemovesStaleTemps(t *testing.T) {
	root := t.TempDir()
	l, err := Open(root, 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	write := func(path string, age time.Duration) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Now().Add(-age)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		return path
	}
	sessions := filepath.Join(root, sessionsDir)
	staleIndex := write(filepath.Join(sessions, indexName+".123.tmp"), 2*time.Hour)
	freshIndex := write(filepath.Join(sessions, indexName+".456.tmp"), time.Minute)
	staleMedia := write(filepath.Join(root, mediaDir, "ab", mediaTempPrefix+"deadbeef-1"), 2*time.Hour)

	l.removeStaleTemps()
	for _, path := range []string{staleIndex, staleMedia} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s must be swept: %v", filepath.Base(path), err)
		}
	}
	if _, err := os.Stat(freshIndex); err != nil {
		t.Fatalf("a temp file younger than the stale age must survive: %v", err)
	}
}

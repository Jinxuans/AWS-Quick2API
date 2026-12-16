package convlog

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 18:30 UTC is already the next day in Shanghai: the date in a file name is
// the configured zone's, and a zone change applies to the next new file.
func TestFileNamesUseTheConfiguredZone(t *testing.T) {
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 16, 18, 30, 0, 0, time.UTC)
	root := t.TempDir()
	l, err := open(root, 0, func() time.Time { return at }, WithLocation(shanghai))
	if err != nil {
		t.Fatal(err)
	}
	l.Begin("", "r1", Session{Protocol: "openai_chat"}, TurnStart{}).End("a", TurnEnd{Status: "ok"})
	l.Reject(Rejected{Method: "POST", Path: "/v1/messages", HTTP: 401})
	l.SetLocation(time.UTC)
	l.Begin("", "r2", Session{Protocol: "openai_chat"}, TurnStart{}).End("b", TurnEnd{Status: "ok"})
	l.Close()

	var names []string
	for _, file := range sessionFiles(t, root) {
		rel, _ := filepath.Rel(filepath.Join(root, sessionsDir), file)
		names = append(names, filepath.ToSlash(rel))
	}
	for _, want := range []string{"2026/12/17/2026-12-17T02-30-00_", "2026/12/16/2026-12-16T18-30-00_"} {
		found := false
		for _, name := range names {
			found = found || strings.HasPrefix(name, want)
		}
		if !found {
			t.Errorf("no session file named %s…; files: %v", want, names)
		}
	}
	if rejected := mustGlob(t, filepath.Join(root, "rejected-2026-12-17.jsonl")); len(rejected) != 1 {
		t.Errorf("rejected log not dated in Shanghai: %v", mustGlob(t, filepath.Join(root, "rejected-*.jsonl")))
	}
}

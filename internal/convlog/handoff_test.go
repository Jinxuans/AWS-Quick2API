package convlog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// A link made by the draining process reaches the successor as a tail, not
// through the index file, and the successor persists it as its own.
func TestHandoffForwardsLinksToSuccessor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("seamless update is Unix only: Windows cannot replace an index file the other process holds open")
	}
	root := t.TempDir()
	retention := 14 * 24 * time.Hour
	session := Session{Protocol: "anthropic"}

	old, err := Open(root, retention)
	if err != nil {
		t.Fatal(err)
	}
	first := old.Begin("", "r1", session, TurnStart{Msgs: 1})
	first.End("k1", TurnEnd{Status: "ok", HTTP: 200})

	type sent struct {
		kind string
		raw  json.RawMessage
	}
	var tails []sent
	old.BeginHandoff(func(kind string, v any) {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		tails = append(tails, sent{kind, raw})
	})

	// The successor opens the directory and rewrites the index.
	next, err := Open(root, retention)
	if err != nil {
		t.Fatal(err)
	}
	indexPath := filepath.Join(root, sessionsDir, indexName)
	indexAtTakeover, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}

	// A turn still running on the old process finishes.
	second := old.Begin("k1", "r2", session, TurnStart{Msgs: 3})
	second.End("k2", TurnEnd{Status: "ok", HTTP: 200})
	old.Close()
	if len(tails) != 2 || tails[0].kind != "convlog.link" || tails[1].kind != "convlog.link" {
		t.Fatalf("tails = %+v, want the links of r2's start and end", tails)
	}
	if got, _ := os.ReadFile(indexPath); string(got) != string(indexAtTakeover) {
		t.Fatalf("the draining process changed the shared index:\n%s\nwas:\n%s", got, indexAtTakeover)
	}

	for _, tail := range tails {
		if handled, err := next.AdoptTail(tail.kind, tail.raw); !handled || err != nil {
			t.Fatalf("AdoptTail = %v, %v", handled, err)
		}
	}
	if handled, _ := next.AdoptTail("quick.dormant", nil); handled {
		t.Fatal("a kind that is not convlog's must not be handled")
	}
	third := next.Begin("k2", "r3", session, TurnStart{Msgs: 5})
	if third.New || third.SessionID() != first.SessionID() {
		t.Fatalf("the adopted link must continue session %s, got %s (new=%v)", first.SessionID(), third.SessionID(), third.New)
	}
	next.Close()

	// The adopted link was persisted: it survives a restart.
	again, err := Open(root, retention)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if turn := again.Begin("k2", "r4", session, TurnStart{Msgs: 5}); turn.New {
		t.Fatal("the forwarded link must be in the successor's persisted index")
	}
}

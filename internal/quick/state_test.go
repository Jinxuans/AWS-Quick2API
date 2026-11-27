package quick

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
)

func enableState(t *testing.T, manager *Manager, path string) (restored, deletes int) {
	t.Helper()
	restored, deletes, err := manager.EnableSessionState(path)
	if err != nil {
		t.Fatal(err)
	}
	return restored, deletes
}

func readState(t *testing.T, path string) savedState {
	t.Helper()
	var state savedState
	data, err := os.ReadFile(path)
	if err != nil {
		return state
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatalf("state file is not JSON: %v", err)
	}
	return state
}

// A restart must not cost an idle conversation a history import: the next
// process reattaches to the same cloud session and device and sends only the
// new turn, and the shutdown does not delete the session it keeps.
func TestRestartResumesSavedSessions(t *testing.T) {
	gateway := newMockGateway(t)
	gateway.onUserMessage = replyOK
	path := filepath.Join(t.TempDir(), "state.json")
	first := newTestManager(t, gateway.srv.URL)
	enableState(t, first, path)
	history, thread := twoTurnConversation(t, first, gateway.srv.URL)
	first.Close()

	gateway.mu.Lock()
	outpost := gateway.outposts[0]
	imports, users := len(gateway.imports), len(gateway.userMessages)
	if slices.Contains(gateway.deletes, thread) {
		gateway.mu.Unlock()
		t.Fatalf("shutdown deleted the resumable session %s", thread)
	}
	gateway.mu.Unlock()

	second := newTestManager(t, gateway.srv.URL)
	if restored, _ := enableState(t, second, path); restored != 1 {
		t.Fatalf("restored %d sessions, want 1", restored)
	}
	route := routedTurn(t, second, gateway.srv.URL, append(history, userText("three"))...)
	if route.Path != "reattach" || route.Detail != "restart" || route.Thread != thread {
		t.Fatalf("route = %+v, want a reattach to thread %s", route, thread)
	}
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if last := gateway.outposts[len(gateway.outposts)-1]; last != outpost {
		t.Fatalf("reattach dialed outpost %s, want the session's own %s", last, outpost)
	}
	if len(gateway.imports) != imports {
		t.Fatalf("a reattach must not import history: %d new store calls", len(gateway.imports)-imports)
	}
	if sent := gateway.userMessages[users:]; len(sent) != 1 || sent[0]["text"] != "three" {
		t.Fatalf("only the new turn should be sent, got %v", sent)
	}
}

// A killed process runs no shutdown; the file it last wrote must still let
// the next process resume the idle session, and must delete the session that
// was serving a turn rather than resume it behind a user message the gateway
// never recorded.
func TestKilledProcessResumesIdleAndDeletesBusySessions(t *testing.T) {
	gateway := newMockGateway(t)
	sent := make(chan struct{}, 1)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		if payload["text"] == "hang" {
			sent <- struct{}{}
			return
		}
		replyOK(ws, payload)
	}
	path := filepath.Join(t.TempDir(), "state.json")
	first := newTestManager(t, gateway.srv.URL)
	enableState(t, first, path)
	history, idle := twoTurnConversation(t, first, gateway.srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, busy, err := first.Turn(ctx, testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText("hang")}, nil))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for range events {
		}
	}()
	<-sent
	waitFor(t, "the state file to list both sessions", func() bool {
		state := readState(t, path)
		return len(state.Dormant) == 1 && state.Dormant[0].Thread == idle &&
			slices.ContainsFunc(state.Deletes, func(d deleteState) bool { return d.Thread == busy.Thread })
	})
	// The kill: the next process gets the file as it was, while this one's
	// sockets are never closed.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	killed := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(killed, data, 0o600); err != nil {
		t.Fatal(err)
	}

	second := newTestManager(t, gateway.srv.URL)
	if restored, deletes := enableState(t, second, killed); restored != 1 || deletes != 1 {
		t.Fatalf("restored %d sessions and %d deletes, want 1 and 1", restored, deletes)
	}
	route := routedTurn(t, second, gateway.srv.URL, append(history, userText("three"))...)
	if route.Path != "reattach" || route.Thread != idle {
		t.Fatalf("route = %+v, want a reattach to the idle thread %s", route, idle)
	}
	second.flushDeletes(context.Background(), 0)
	waitFor(t, "the busy session's delete", func() bool {
		gateway.mu.Lock()
		defer gateway.mu.Unlock()
		return slices.Contains(gateway.deletes, busy.Thread) && !slices.Contains(gateway.deletes, idle)
	})
}

// Saved sessions past the dormant TTL or on a disabled account are deleted
// instead of resumed; those of an account that is gone are forgotten, as no
// socket can reach them.
func TestRestoreDropsExpiredAndDisabledSessions(t *testing.T) {
	accounts := filepath.Join(t.TempDir(), "accounts.json")
	body := `{"accounts":[` +
		`{"id":"a1","tenant_url":"http://127.0.0.1:1","access_token":"at","access_token_expiry":2000000000},` +
		`{"id":"a2","tenant_url":"http://127.0.0.1:1","access_token":"at","access_token_expiry":2000000000,"disabled":true}]}`
	if err := os.WriteFile(accounts, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewStore(accounts, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(store, "", true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)

	now := time.Now()
	fresh, old := now.Add(-time.Minute), now.Add(-2*defaultDormantTTL)
	restored, deletes := manager.restoreState(savedState{
		Version: stateVersion,
		Dormant: []dormantState{
			{Key: "k-fresh", StickKey: "s-fresh", Account: "a1", Thread: "t-fresh", Since: fresh},
			{Key: "k-old", Account: "a1", Thread: "t-old", Since: old},
			{Key: "k-disabled", Account: "a2", Thread: "t-disabled", Since: fresh},
			{Key: "k-gone", Account: "a3", Thread: "t-gone", Since: fresh},
		},
		Deletes: []deleteState{
			{Account: "a1", Thread: "t-busy", Since: fresh},
			{Account: "a3", Thread: "t-gone-busy", Since: fresh},
		},
	}, now)
	if restored != 1 || deletes != 3 {
		t.Fatalf("restored %d and deleted %d, want 1 and 3", restored, deletes)
	}
	if rec := manager.takeDormant("k-fresh", "a1"); rec == nil || rec.thread != "t-fresh" {
		t.Fatalf("the fresh session was not restored: %+v", rec)
	}
	if got := manager.StickyAccount("s-fresh"); got != "a1" {
		t.Fatalf("restored prefix routes to %q, want a1", got)
	}
	queued := func(accountID string) []string {
		manager.dormantMu.Lock()
		defer manager.dormantMu.Unlock()
		var threads []string
		for _, item := range manager.pendingDeletes[accountID] {
			threads = append(threads, item.thread)
		}
		slices.Sort(threads)
		return threads
	}
	if got := queued("a1"); !slices.Equal(got, []string{"t-busy", "t-old"}) {
		t.Fatalf("a1 deletes = %v", got)
	}
	if got := queued("a2"); !slices.Equal(got, []string{"t-disabled"}) {
		t.Fatalf("a2 deletes = %v", got)
	}
	if got := queued("a3"); len(got) != 0 {
		t.Fatalf("a missing account cannot be reached, got deletes %v", got)
	}
}

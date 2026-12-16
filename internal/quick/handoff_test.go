package quick

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
)

// tailLog collects what a handing-off manager sends to its successor.
type tailLog struct {
	mu    sync.Mutex
	items []recordedTail
}

type recordedTail struct {
	kind string
	raw  json.RawMessage
}

func (l *tailLog) send(kind string, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	l.mu.Lock()
	l.items = append(l.items, recordedTail{kind, raw})
	l.mu.Unlock()
}

func (l *tailLog) all() []recordedTail {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.items)
}

func (l *tailLog) of(kind string) []json.RawMessage {
	var raws []json.RawMessage
	for _, item := range l.all() {
		if item.kind == kind {
			raws = append(raws, item.raw)
		}
	}
	return raws
}

// heldAndReleased sums the sockets the log reports held or opened on the
// account and the ones it reports released.
func (l *tailLog) heldAndReleased(t *testing.T, accountID string) (held, released int) {
	t.Helper()
	for _, raw := range l.of(tailHeld) {
		var tail heldTail
		if err := json.Unmarshal(raw, &tail); err != nil {
			t.Fatal(err)
		}
		if tail.Account == accountID {
			held += tail.N
		}
	}
	for _, raw := range l.of(tailAcquire) {
		var tail accountTail
		if err := json.Unmarshal(raw, &tail); err != nil {
			t.Fatal(err)
		}
		if tail.Account == accountID {
			held++
		}
	}
	for _, raw := range l.of(tailRelease) {
		var tail accountTail
		if err := json.Unmarshal(raw, &tail); err != nil {
			t.Fatal(err)
		}
		if tail.Account == accountID {
			released++
		}
	}
	return held, released
}

func adoptTail(t *testing.T, m *Manager, kind string, v any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if handled, err := m.AdoptTail(kind, raw); !handled || err != nil {
		t.Fatalf("AdoptTail(%s, %s) = %v, %v", kind, raw, handled, err)
	}
}

func queuedDeletes(m *Manager, accountID string) []string {
	m.dormantMu.Lock()
	defer m.dormantMu.Unlock()
	var threads []string
	for _, item := range m.pendingDeletes[accountID] {
		threads = append(threads, item.thread)
	}
	slices.Sort(threads)
	return threads
}

// Connections the predecessor still holds are in use: they take from the
// account's capacity, and each one it frees, or all of them once it exited,
// goes to the request waiting first.
func TestForeignSocketsOccupyConnectionsUntilReleased(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetMaxConnectionsPerAccount(2)
	adoptTail(t, manager, tailHeld, heldTail{Account: "a1", N: 2})

	if free, capacity := manager.ConnectionLoad("a1"); free != 0 || capacity != 2 {
		t.Fatalf("load = %d free of %d, want none free of 2", free, capacity)
	}
	if _, err := manager.reserveSlot(context.Background(), "a1", "", false, nil); !IsConnectionLimit(err) {
		t.Fatalf("a connection was taken from the predecessor's: %v", err)
	}

	first := manager.QueueForConnection("r1", nil)
	adoptTail(t, manager, tailRelease, accountTail{Account: "a1"})
	if !woken(first, time.Second) {
		t.Fatal("a connection the predecessor closed must wake the request waiting first")
	}
	slot, err := manager.reserveSlot(context.Background(), "a1", "r1", false, nil)
	if err != nil {
		t.Fatalf("the freed connection must go to r1: %v", err)
	}
	defer slot.release()
	if _, err := manager.reserveSlot(context.Background(), "a1", "", false, nil); !IsConnectionLimit(err) {
		t.Fatalf("the predecessor's last connection is still in use: %v", err)
	}

	second := manager.QueueForConnection("r2", nil)
	manager.ReleaseForeignAll()
	if !woken(second, time.Second) {
		t.Fatal("freeing every connection of the predecessor must wake the request waiting first")
	}
	if free, _ := manager.ConnectionLoad("a1"); free != 1 {
		t.Fatalf("%d connections free after the predecessor's were released, want 1", free)
	}
}

// Quick refusing a connection the gateway counted as free caps the account at
// the sockets that exist, the predecessor's among them.
func TestLoweredCapCountsForeignSockets(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	adoptTail(t, manager, tailHeld, heldTail{Account: "a1", N: 2})
	slot, err := manager.reserveSlot(context.Background(), "a1", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer slot.release()

	manager.lowerCap("a1", slot)
	if _, capacity := manager.ConnectionLoad("a1"); capacity != 2 {
		t.Fatalf("cap = %d, want the 2 foreign sockets besides the refused one", capacity)
	}
}

// A release can reach the successor before the count it belongs to; the two
// still add up.
func TestForeignReleaseBeforeHeldStillAddsUp(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetMaxConnectionsPerAccount(3)
	adoptTail(t, manager, tailRelease, accountTail{Account: "a1"})
	adoptTail(t, manager, tailHeld, heldTail{Account: "a1", N: 3})
	if free, _ := manager.ConnectionLoad("a1"); free != 1 {
		t.Fatalf("%d connections free, want 1 of the 3 held was released", free)
	}
	adoptTail(t, manager, tailAcquire, accountTail{Account: "a1"})
	if free, _ := manager.ConnectionLoad("a1"); free != 0 {
		t.Fatalf("%d connections free, want none once the predecessor opened another", free)
	}
	if handled, err := manager.AdoptTail("server.request", json.RawMessage(`{}`)); handled || err != nil {
		t.Fatalf("a kind of another owner was handled: %v, %v", handled, err)
	}
}

// The state file the successor reads lists the idle sessions as dormant and
// not the sessions still serving a turn as deletes: the process finishes them.
// The file is not written again, a closing process leaves the dormant sessions
// alone, and every socket it announced as held is reported once it closes.
func TestBeginHandoffSavesIdleSessionsNotBusyOnes(t *testing.T) {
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
	manager := newTestManager(t, gateway.srv.URL)
	enableState(t, manager, path)
	_, idle := twoTurnConversation(t, manager, gateway.srv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, busy, err := manager.Turn(ctx, testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText("hang")}, nil))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for range events {
		}
	}()
	<-sent

	var tails tailLog
	manager.BeginHandoff(tails.send)
	state := readState(t, path)
	if len(state.Dormant) != 1 || state.Dormant[0].Thread != idle {
		t.Fatalf("dormant sessions = %+v, want the idle one %s", state.Dormant, idle)
	}
	if len(state.Deletes) != 0 {
		t.Fatalf("deletes = %+v: the busy session %s is still running", state.Deletes, busy.Thread)
	}
	held, _ := tails.heldAndReleased(t, "a1")
	if held < 1 {
		t.Fatalf("held %d sockets, the busy turn holds one", held)
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	cancel()
	manager.Close()
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, written) {
		t.Fatalf("closing after the handoff rewrote the state file (%v)", err)
	}
	waitFor(t, "every held socket to be reported released", func() bool {
		held, released := tails.heldAndReleased(t, "a1")
		return released == held
	})
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if slices.Contains(gateway.deletes, idle) {
		t.Fatalf("the handed-over session %s was deleted", idle)
	}
}

// A turn that ends idle after the handoff began reaches the successor as a
// dormant tail before the turn's reply can end for the client, and the next
// turn of its conversation reattaches to the same cloud session.
func TestHandoffTailLetsTheSuccessorReattach(t *testing.T) {
	gateway := newMockGateway(t)
	gate := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(gate) }) }
	t.Cleanup(open)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		if payload["text"] == "three" {
			<-gate
		}
		replyOK(ws, payload)
	}
	old := newTestManager(t, gateway.srv.URL)
	history, thread := twoTurnConversation(t, old, gateway.srv.URL)
	events, route, err := old.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn(append(slices.Clone(history), userText("three")), nil))
	if err != nil || route.Path != "reuse" {
		t.Fatalf("turn: route %+v, error %v", route, err)
	}

	var tails tailLog
	old.BeginHandoff(tails.send)
	open()
	timeout := time.After(5 * time.Second)
	for complete := false; !complete; {
		select {
		case event := <-events:
			if event.Kind == "error" {
				t.Fatalf("unexpected error event: %+v", event)
			}
			if complete = event.Kind == "complete"; complete && len(tails.of(tailDormant)) != 1 {
				t.Fatalf("the reply ended with %d dormant tails sent, want 1", len(tails.of(tailDormant)))
			}
		case <-timeout:
			t.Fatal("the turn did not end")
		}
	}
	old.Close()
	gateway.mu.Lock()
	deleted := slices.Contains(gateway.deletes, thread)
	gateway.mu.Unlock()
	if deleted {
		t.Fatalf("the session %s handed to the successor was deleted", thread)
	}

	next := newTestManager(t, gateway.srv.URL)
	for _, tail := range tails.all() {
		if handled, err := next.AdoptTail(tail.kind, tail.raw); !handled || err != nil {
			t.Fatalf("AdoptTail(%s) = %v, %v", tail.kind, handled, err)
		}
	}
	messages := append(slices.Clone(history), userText("three"), assistantText("ok"), userText("four"))
	if route := routedTurn(t, next, gateway.srv.URL, messages...); route.Path != "reattach" || route.Detail != reasonHandoff || route.Thread != thread {
		t.Fatalf("route = %+v, want a reattach to thread %s with reason handoff", route, thread)
	}
}

// A session whose key the successor holds already was served by a newer
// session; the predecessor's is deleted instead of replacing it.
func TestAdoptedDormantSessionYieldsToOneAlreadyHeld(t *testing.T) {
	gateway := newMockGateway(t)
	gateway.onUserMessage = replyOK
	manager := newTestManager(t, gateway.srv.URL)
	record := func(key, thread string) dormantState {
		return dormantState{Key: key, Account: "a1", Thread: thread, Outpost: "o-" + thread, Working: "w-" + thread, UserMsgs: 2, Since: time.Now()}
	}

	adoptTail(t, manager, tailDormant, record("k1", "t1"))
	adoptTail(t, manager, tailDormant, record("k1", "t2"))
	if rec := manager.takeDormant("k1", "a1"); rec == nil || rec.thread != "t1" || rec.reason != reasonHandoff {
		t.Fatalf("dormant record = %+v, want the first session t1 filed for handoff", rec)
	}
	if got := queuedDeletes(manager, "a1"); !slices.Equal(got, []string{"t2"}) {
		t.Fatalf("queued deletes = %v, want only the second session t2", got)
	}

	twoTurnConversation(t, manager, gateway.srv.URL)
	manager.sessionsMu.Lock()
	var pooledKey string
	for key := range manager.sessions {
		pooledKey = key
	}
	manager.sessionsMu.Unlock()
	adoptTail(t, manager, tailDormant, record(pooledKey, "t3"))
	if manager.DormantSessions() != 0 {
		t.Fatal("a session was filed under the key of a pooled one")
	}
	if got := queuedDeletes(manager, "a1"); !slices.Equal(got, []string{"t2", "t3"}) {
		t.Fatalf("queued deletes = %v, want t2 and t3", got)
	}

	adoptTail(t, manager, tailDelete, deleteState{Account: "a1", Thread: "t4", Since: time.Now()})
	if got := queuedDeletes(manager, "a1"); !slices.Equal(got, []string{"t2", "t3", "t4"}) {
		t.Fatalf("queued deletes = %v, want the predecessor's delete t4 too", got)
	}
}

// A turn that reaches the predecessor after the handoff began (on a connection
// it accepted before its listeners closed) runs on a session of its own: the
// successor counts its socket from the open to the close, its session reaches
// the successor as dormant before the reply ends, and no warm spare is dialed.
func TestTurnAfterBeginHandoffRunsAndReportsItsConnection(t *testing.T) {
	gateway := newMockGateway(t)
	gateway.onUserMessage = replyOK
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetWarmSpare(time.Minute)
	var tails tailLog
	manager.BeginHandoff(tails.send)

	// A conversation under way: a one-off first turn is never kept.
	history := []chat.Message{userText("one"), assistantText("ok"), userText("two")}
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn(history, nil))
	if err != nil || route.Path != "import" {
		t.Fatalf("turn after the handoff: route %+v, error %v", route, err)
	}
	if got := len(tails.of(tailAcquire)); got != 1 {
		t.Fatalf("%d connections reported opened, want the turn's one", got)
	}
	timeout := time.After(5 * time.Second)
	for complete := false; !complete; {
		select {
		case event := <-events:
			if event.Kind == "error" {
				t.Fatalf("unexpected error event: %+v", event)
			}
			if complete = event.Kind == "complete"; complete && len(tails.of(tailDormant)) != 1 {
				t.Fatalf("the reply ended with %d dormant tails sent, want 1", len(tails.of(tailDormant)))
			}
		case <-timeout:
			t.Fatal("the turn did not end")
		}
	}
	manager.noteArrival()
	manager.Close()
	waitFor(t, "the turn's socket to be reported released", func() bool {
		held, released := tails.heldAndReleased(t, "a1")
		return held == 1 && released == 1
	})
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	if gateway.dials != 1 {
		t.Fatalf("%d sockets dialed, want only the turn's: no warm spare after the handoff", gateway.dials)
	}
}

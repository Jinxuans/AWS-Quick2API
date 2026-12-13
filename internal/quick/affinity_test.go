package quick

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
)

// affinityScene is a long conversation whose session sits dormant on a1 while
// a session waiting for tool results holds a1's only connection: the account
// is full, and nothing on it can be retired for the conversation's reattach.
type affinityScene struct {
	gateway *mockGateway
	manager *Manager
	// history is the conversation as the client sends it back, thread the
	// cloud session it left dormant.
	history []chat.Message
	thread  string
	// blocker holds the connection; closing it frees one.
	blocker *conversation
}

func newAffinityScene(t *testing.T, factory func(*testing.T) func(string) *Manager) *affinityScene {
	t.Helper()
	gateway := newMockGateway(t)
	manager := factory(t)(gateway.srv.URL)
	gateway.onUserMessage = replyOK
	history, thread := twoTurnConversation(t, manager, gateway.srv.URL)
	if !manager.retireIdle("a1", "capacity") {
		t.Fatal("the idle conversation should be retired")
	}
	waitFor(t, "the retired socket to close", func() bool { return manager.ActiveConnections() == 0 })
	if manager.DormantSessions() != 1 {
		t.Fatalf("dormant sessions = %d, want the conversation's", manager.DormantSessions())
	}
	// One connection only, set once the session is dormant: with the cap
	// already at 1 the pool retires the idle session as soon as it is pooled.
	manager.SetMaxConnectionsPerAccount(1)
	blocker, err := manager.dialConversation(context.Background(), testAccount(gateway.srv.URL), TurnRequest{}, dialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	blocker.pending = []string{"call-1"}
	blocker.publishSession("blocker", &toolWait{calls: "calls", asked: 1}, false)
	if !manager.Saturated("a1") {
		t.Fatal("the account should be full")
	}
	return &affinityScene{gateway: gateway, manager: manager, history: history, thread: thread, blocker: blocker}
}

// next is the request that resumes the conversation.
func (s *affinityScene) next() TurnRequest {
	return toolTurn(append(append([]chat.Message(nil), s.history...), userText("three")), nil)
}

func (s *affinityScene) imports() int {
	s.gateway.mu.Lock()
	defer s.gateway.mu.Unlock()
	return len(s.gateway.imports)
}

// A long history waits for the account's connection instead of moving to
// another account: the connection frees up inside the wait, and the request
// resumes the dormant session without importing anything.
func TestAffinityWaitGetsTheConnectionAndResumesTheSession(t *testing.T) {
	logged := captureLog(t)
	scene := newAffinityScene(t, oneAccount)
	scene.manager.SetAffinityWait(3*time.Second, 5)
	importsBefore := scene.imports()
	go func() {
		time.Sleep(150 * time.Millisecond)
		scene.blocker.close("test")
	}()

	start := time.Now()
	route := routedTurn(t, scene.manager, scene.gateway.srv.URL, append(scene.history, userText("three"))...)
	elapsed := time.Since(start)
	if route.Path != "reattach" || route.Thread != scene.thread {
		t.Fatalf("route = %+v, want a reattach to thread %s", route, scene.thread)
	}
	if elapsed < 100*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("the turn took %s: it should wait for the connection freed after 150ms, no longer", elapsed)
	}
	if got := scene.imports(); got != importsBefore {
		t.Fatalf("%d history imports, want none", got-importsBefore)
	}
	if !strings.Contains(logged.String(), "and got one") || !strings.Contains(logged.String(), "waited ") {
		t.Fatalf("the wait and its outcome are not logged:\n%s", logged.String())
	}
}

// The connection does not free up inside the wait: the request fails with the
// connection limit once the wait is over, which moves it to another account,
// where the history is imported. The dormant session stays for later.
func TestAffinityWaitFallsBackToAnotherAccount(t *testing.T) {
	logged := captureLog(t)
	scene := newAffinityScene(t, accountsManager)
	scene.manager.SetAffinityWait(300*time.Millisecond, 5)

	start := time.Now()
	_, route, err := scene.manager.Turn(context.Background(), testAccount(scene.gateway.srv.URL), scene.next())
	elapsed := time.Since(start)
	if !IsConnectionLimit(err) {
		t.Fatalf("err = %v, want the connection limit", err)
	}
	if elapsed < 250*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("failed after %s, want about the 300ms wait", elapsed)
	}
	if route.Thread != scene.thread || route.Detail != "waited for a connection" {
		t.Fatalf("route = %+v, want the attempt to name the dormant session it waited for", route)
	}
	if scene.manager.DormantSessions() != 1 {
		t.Fatalf("dormant sessions = %d: giving up must leave the session for a later turn", scene.manager.DormantSessions())
	}
	if !strings.Contains(logged.String(), "and got none") {
		t.Fatalf("the fallback is not logged:\n%s", logged.String())
	}

	// What the request pipeline does with that error: the request goes to
	// the other account.
	other := auth.Account{ID: "a2", TenantURL: scene.gateway.srv.URL, AccessToken: "at", AccessTokenExpiry: 2000000000}
	events, moved, err := scene.manager.Turn(context.Background(), other, scene.next())
	if err != nil {
		t.Fatalf("the other account: %v", err)
	}
	collectEvents(t, events)
	if moved.Path != "import" || moved.Imported != len(scene.history) {
		t.Fatalf("route on the other account = %+v, want an import of the %d messages", moved, len(scene.history))
	}
}

// A history shorter than the threshold is cheaper to import than to wait
// for, and a wait of 0 is off: both move to another account at once.
func TestAffinityWaitSkippedForShortHistoryOrWhenOff(t *testing.T) {
	for name, set := range map[string]func(*Manager){
		"short history": func(m *Manager) { m.SetAffinityWait(5*time.Second, defaultAffinityMinTokens) },
		"wait off":      func(m *Manager) { m.SetAffinityWait(0, 5) },
	} {
		t.Run(name, func(t *testing.T) {
			logged := captureLog(t)
			scene := newAffinityScene(t, oneAccount)
			set(scene.manager)
			start := time.Now()
			_, _, err := scene.manager.Turn(context.Background(), testAccount(scene.gateway.srv.URL), scene.next())
			if !IsConnectionLimit(err) {
				t.Fatalf("err = %v, want the connection limit", err)
			}
			if elapsed := time.Since(start); elapsed > time.Second {
				t.Fatalf("failed after %s, want at once", elapsed)
			}
			if strings.Contains(logged.String(), "waited ") {
				t.Fatalf("the request waited:\n%s", logged.String())
			}
		})
	}
}

// A client that leaves during the wait ends it at once. The wait took no
// connection and no lock, so the account's accounting is as it was, and the
// dormant session is still there for the client's next try.
func TestAffinityWaitEndsWhenTheClientLeaves(t *testing.T) {
	logged := captureLog(t)
	scene := newAffinityScene(t, oneAccount)
	scene.manager.SetAffinityWait(10*time.Second, 5)
	freeBefore, capacityBefore := scene.manager.ConnectionLoad("a1")

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, _, err := scene.manager.Turn(ctx, testAccount(scene.gateway.srv.URL), scene.next())
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the context's cancellation", err)
	}
	if elapsed > time.Second {
		t.Fatalf("returned after %s, want promptly after the cancel at 100ms", elapsed)
	}
	if free, capacity := scene.manager.ConnectionLoad("a1"); free != freeBefore || capacity != capacityBefore {
		t.Fatalf("connections free/cap = %d/%d, was %d/%d: the wait leaked a slot", free, capacity, freeBefore, capacityBefore)
	}
	if scene.manager.DormantSessions() != 1 {
		t.Fatalf("dormant sessions = %d, the client's next try needs the session", scene.manager.DormantSessions())
	}
	if !strings.Contains(logged.String(), "the client left after waiting") {
		t.Fatalf("the departure is not logged:\n%s", logged.String())
	}

	// Nothing is stuck: once a connection is free, the retry resumes it.
	scene.blocker.close("test")
	if route := routedTurn(t, scene.manager, scene.gateway.srv.URL, append(scene.history, userText("three"))...); route.Path != "reattach" || route.Thread != scene.thread {
		t.Fatalf("route = %+v, want a reattach to thread %s", route, scene.thread)
	}
}

// The estimate only has to tell long from short: bytes over four, a flat
// charge per image, tool arguments and nested tool results counted.
func TestEstimateHistoryTokens(t *testing.T) {
	long := strings.Repeat("x", 400_000)
	messages := []chat.Message{
		userText(long),
		{Role: "assistant", Blocks: []chat.Block{{Type: "tool_use", Name: "read", Input: []byte(`{"path":"a.go"}`)}}},
		{Role: "user", Blocks: []chat.Block{
			{Type: "tool_result", Content: []chat.Block{{Type: "text", Text: long}, {Type: "image"}}},
		}},
	}
	got := estimateHistoryTokens("system", messages)
	want := (len("system")+400_000+len("read")+len(`{"path":"a.go"}`)+400_000)/bytesPerToken + imageTokenEstimate
	if got != want {
		t.Fatalf("estimate = %d, want %d", got, want)
	}
	if estimateHistoryTokens("", []chat.Message{userText("hello")}) >= defaultAffinityMinTokens {
		t.Fatal("a short history must stay under the default threshold")
	}
}

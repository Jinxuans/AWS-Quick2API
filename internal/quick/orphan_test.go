package quick

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
)

// readTools is the toolset of the conversations orphanGateway calls tools in.
var readTools = []chat.Tool{{Name: "read_file", Schema: json.RawMessage(`{"type":"object"}`)}}

// orphanGateway answers a message asking to read a file with a read_file
// call, its result with "Done.", and anything else with "ok". Quick names the
// first call pendingCall and every later one with a UUID of its own.
func orphanGateway(t *testing.T, manager func(url string) *Manager) (*mockGateway, *Manager) {
	t.Helper()
	gateway := newMockGateway(t)
	var calls atomic.Int32
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		if text, _ := payload["text"].(string); !strings.HasPrefix(text, "please read") {
			replyOK(ws, payload)
			return
		}
		id := pendingCall
		if calls.Add(1) > 1 {
			id = NewUUID()
		}
		_ = emitInnerFrame(ws, map[string]any{"type": "tool_call", "payload": map[string]any{
			"tool_call_id": id, "tool_name": toolAlias("read_file"),
			"arguments": map[string]any{"params": map[string]any{"path": "a.go"}},
		}})
	}
	gateway.onToolResult = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Done."}})
	}
	return gateway, manager(gateway.srv.URL)
}

// oneAccount is a manager of the single test account.
func oneAccount(t *testing.T) func(string) *Manager {
	return func(url string) *Manager { return newTestManager(t, url) }
}

// called is the reply orphanGateway's call makes, as the client sends it
// back, with the call's result.
func called() []chat.Message {
	return []chat.Message{
		{Role: "assistant", Blocks: []chat.Block{{Type: "tool_use", ID: pendingCall, Name: "read_file", Input: json.RawMessage(`{"path":"a.go"}`)}}},
		{Role: "user", Blocks: []chat.Block{{Type: "tool_result", ToolUseID: pendingCall, Content: []chat.Block{{Type: "text", Text: "package main"}}}}},
	}
}

// stoppedAndDeleted reports that the session of thread was told to stop and
// then deleted.
func stoppedAndDeleted(g *mockGateway, thread string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	stopped := slices.ContainsFunc(g.stops, func(stop map[string]any) bool { return stop["thread_id"] == thread })
	return stopped && slices.Contains(g.deletes, thread)
}

// pooledThread reports a pooled session of thread.
func pooledThread(m *Manager, thread string) bool {
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	for _, entry := range m.sessions {
		if entry.conv.thread == thread {
			return true
		}
	}
	return false
}

// A session that waited for tool results longer than the retire time
// gives its connection to a conversation that needs it: it is stopped and
// deleted, and a result that still comes imports the history.
func TestWaitingSessionRetiredForAConnectionAfterTheThreshold(t *testing.T) {
	gateway, manager := orphanGateway(t, oneAccount(t))
	manager.SetMaxConnectionsPerAccount(1)
	manager.SetPendingToolRetire(50 * time.Millisecond)
	asked := []chat.Message{userText("please read a.go")}
	waiting, _ := pendingTurn(t, manager, gateway, toolTurn(asked, readTools))
	time.Sleep(100 * time.Millisecond)

	if _, text := pendingTurn(t, manager, gateway, toolTurn([]chat.Message{userText("other")}, nil)); text != "ok" {
		t.Fatalf("the conversation that needed the connection got %q", text)
	}
	waitFor(t, "the waiting session to be stopped and deleted", func() bool { return stoppedAndDeleted(gateway, waiting.Thread) })
	if route, text := pendingTurn(t, manager, gateway, toolTurn(append(asked, called()...), readTools)); route.Path != "import" || text != "ok" {
		t.Fatalf("route %+v, reply %q: a late result must import the history", route, text)
	}
}

// A session that has waited less than the retire time keeps its
// connection: the account counts as full, a conversation that needs one
// fails with the connection limit, and the result still finds the session.
func TestYoungWaitingSessionKeepsItsConnection(t *testing.T) {
	gateway, manager := orphanGateway(t, oneAccount(t))
	manager.SetMaxConnectionsPerAccount(1)
	asked := []chat.Message{userText("please read a.go")}
	pendingTurn(t, manager, gateway, toolTurn(asked, readTools))
	if !manager.Saturated("a1") || manager.retireIdle("a1", "capacity") {
		t.Fatal("a young waiting session must not be retired for a connection")
	}
	if _, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText("other")}, nil)); !IsConnectionLimit(err) {
		t.Fatalf("error %v, want the connection limit", err)
	}
	if route, text := pendingTurn(t, manager, gateway, toolTurn(append(asked, called()...), readTools)); route.Path != "reuse" || text != "Done." {
		t.Fatalf("route %+v, reply %q: the result must reach the waiting session", route, text)
	}
}

// A session waiting for tool results is retired when a request shows its
// conversation went on without them: at once when the request carries the
// calls' own reply and goes on past it (their results went elsewhere), and
// once it has waited past the orphan grace when the client sent the request
// that made the calls again or replaced its message, which a parallel sibling
// looks like too. A request that only repeats a first message may be another
// conversation's and leaves the session alone.
func TestWaitingSessionRetiredWhenItsConversationMovesOn(t *testing.T) {
	asked := []chat.Message{userText("hello"), assistantText("ok"), userText("please read a.go")}
	for name, next := range map[string][]chat.Message{
		"resent":   asked,
		"replaced": {userText("hello"), assistantText("ok"), userText("please read b.go")},
		"went on":  append(append(slices.Clone(asked), called()...), assistantText("Done."), userText("next")),
	} {
		t.Run(name, func(t *testing.T) {
			gateway, manager := orphanGateway(t, oneAccount(t))
			pendingTurn(t, manager, gateway, toolTurn(asked[:1], nil))
			waiting, _ := pendingTurn(t, manager, gateway, toolTurn(asked, readTools))
			if name != "went on" {
				// Resent and replaced messages are what a sibling looks like:
				// the session must have waited past the grace.
				ageWaiting(t, manager, waiting.Thread, 2*manager.OrphanGrace())
			}
			if route, _ := pendingTurn(t, manager, gateway, toolTurn(next, readTools)); route.Thread == waiting.Thread {
				t.Fatalf("route %+v: the request must not run on the waiting session", route)
			}
			waitFor(t, "the waiting session to be stopped and deleted", func() bool { return stoppedAndDeleted(gateway, waiting.Thread) })
		})
	}

	gateway, manager := orphanGateway(t, oneAccount(t))
	first := []chat.Message{userText("please read a.go")}
	waiting, _ := pendingTurn(t, manager, gateway, toolTurn(first, readTools))
	ageWaiting(t, manager, waiting.Thread, 2*manager.OrphanGrace())
	pendingTurn(t, manager, gateway, toolTurn(first, readTools))
	if !pooledThread(manager, waiting.Thread) {
		t.Fatal("a repeated first message must not retire the waiting session")
	}
}

// A request shows only that a conversation of its own customer went on.
// Another customer's request with the same earlier history and a replaced
// message, as two clients given the same cached reply send, leaves the
// waiting session alone; the same customer's retires it.
func TestWaitingSessionRetiredOnlyForItsCustomer(t *testing.T) {
	gateway, manager := orphanGateway(t, oneAccount(t))
	asked := []chat.Message{userText("hello"), assistantText("ok"), userText("please read a.go")}
	replaced := []chat.Message{userText("hello"), assistantText("ok"), userText("please read b.go")}
	turn := func(customer string, messages []chat.Message, tools []chat.Tool) Route {
		t.Helper()
		req := toolTurn(messages, tools)
		req.Customer = customer
		route, _ := pendingTurn(t, manager, gateway, req)
		return route
	}
	turn("k1", asked[:1], nil)
	waiting := turn("k1", asked, readTools)
	ageWaiting(t, manager, waiting.Thread, 2*manager.OrphanGrace())
	if route := turn("k2", replaced, readTools); route.Thread == waiting.Thread || !pooledThread(manager, waiting.Thread) {
		t.Fatalf("route %+v: another customer's request must leave the waiting session alone", route)
	}
	turn("k1", replaced, readTools)
	waitFor(t, "the waiting session to be stopped and deleted", func() bool { return stoppedAndDeleted(gateway, waiting.Thread) })
}

// accountsManager is a manager of the accounts a1 and a2 on the gateway url.
func accountsManager(t *testing.T) func(string) *Manager {
	return func(url string) *Manager {
		t.Helper()
		var accounts []string
		for _, id := range []string{"a1", "a2"} {
			accounts = append(accounts, fmt.Sprintf(`{"id":%q,"tenant_url":%q,"access_token":"at","access_token_expiry":2000000000}`, id, url))
		}
		store, err := auth.NewStore(writeAccountFiles(t, `{"accounts":[`+strings.Join(accounts, ",")+`]}`), 5*time.Minute, "")
		if err != nil {
			t.Fatal(err)
		}
		manager, err := NewManager(store, "", false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(manager.Close)
		return manager
	}
}

// A conversation whose next turn goes to another account leaves its session
// on the first one: the session is retired then (stopped and deleted, as it
// waits for tool results) instead of holding a connection out of the pool,
// and the turn imports the history on the other account.
func TestSessionOnAnotherAccountIsRetired(t *testing.T) {
	gateway, manager := orphanGateway(t, accountsManager(t))
	asked := []chat.Message{userText("please read a.go")}
	waiting, _ := pendingTurn(t, manager, gateway, toolTurn(asked, readTools))

	other := auth.Account{ID: "a2", TenantURL: gateway.srv.URL, AccessToken: "at", AccessTokenExpiry: 2000000000}
	events, route, err := manager.Turn(context.Background(), other, toolTurn(append(asked, called()...), readTools))
	if err != nil {
		t.Fatalf("turn failed: %v", err)
	}
	collectEvents(t, events)
	if route.Path != "import" {
		t.Fatalf("route %+v, want an import on the other account", route)
	}
	waitFor(t, "the first account's session to be stopped and deleted", func() bool { return stoppedAndDeleted(gateway, waiting.Thread) })
}

package quick

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
)

// A side request (omp's recap, Claude Code's away summary) reuses the
// conversation's history and leaves its own exchange on the cloud session.
// The user's real next turn must branch at the side message instead of
// importing the history into a new session, and continue on the branch.
func TestSideRequestBranchesInsteadOfImport(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = replyOK
	ok := assistantText("ok")
	url := gateway.srv.URL

	root := routedTurn(t, manager, url, userText("one")).Thread
	routedTurn(t, manager, url, userText("one"), ok, userText("two"))
	if route := routedTurn(t, manager, url, userText("one"), ok, userText("two"), ok, userText("recap please")); route.Path != "reuse" {
		t.Fatalf("the side request reuses the session: %+v", route)
	}
	route := routedTurn(t, manager, url, userText("one"), ok, userText("two"), ok, userText("three"))
	if route.Path != "branch" {
		t.Fatalf("the real turn must branch, got %+v", route)
	}

	gateway.mu.Lock()
	side := gateway.userMessages[2]
	edit := gateway.edits[0]
	imports, dials := len(gateway.imports), gateway.dials
	gateway.mu.Unlock()
	if edit["original_message_id"] != side["message_id"] || edit["thread_id"] != root || edit["root_session_id"] != root || edit["text"] != "three" {
		t.Fatalf("the edit must replace the side message on the root session: edit=%+v side=%+v", edit, side)
	}
	if imports != 0 || dials != 1 {
		t.Fatalf("a branch costs no import and no new socket: imports=%d dials=%d", imports, dials)
	}

	if route := routedTurn(t, manager, url, userText("one"), ok, userText("two"), ok, userText("three"), ok, userText("four")); route.Path != "reuse" {
		t.Fatalf("the turn after the branch reuses it: %+v", route)
	}
	gateway.mu.Lock()
	next := gateway.userMessages[len(gateway.userMessages)-1]
	gateway.mu.Unlock()
	if next["thread_id"] != "branch-1" {
		t.Fatalf("turns after the edit go to the branch, got thread %v", next["thread_id"])
	}

	// A retired branch is deleted through its root, which takes the branches
	// with it, and is never kept dormant.
	manager.SetSessionTTL(time.Nanosecond)
	time.Sleep(time.Millisecond)
	manager.cleanupSessions()
	waitFor(t, "the root's deletion", func() bool {
		gateway.mu.Lock()
		defer gateway.mu.Unlock()
		return len(gateway.deletes) == 1
	})
	gateway.mu.Lock()
	deleted := gateway.deletes[0]
	gateway.mu.Unlock()
	if deleted != root || manager.DormantSessions() != 0 {
		t.Fatalf("expected the root %s deleted and nothing dormant, deleted %s dormant %d", root, deleted, manager.DormantSessions())
	}
}

// A branch keeps the device the conversation started on, and Quick knows the
// tools by that device's name: a turn on the branch routes them by the name
// the device was registered with, not one made from the branch.
func TestBranchKeepsTheDeviceName(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = replyOK
	ok := assistantText("ok")
	turn := func(messages ...chat.Message) Route {
		t.Helper()
		events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn(messages, []chat.Tool{{Name: "read_file"}}))
		if err != nil {
			t.Fatalf("turn failed: %v", err)
		}
		for _, event := range collectEvents(t, events) {
			if event.Kind == "error" {
				t.Fatalf("unexpected error: %+v", event)
			}
		}
		return route
	}
	root := turn(userText("one")).Thread
	turn(userText("one"), ok, userText("two"))
	turn(userText("one"), ok, userText("two"), ok, userText("recap please"))
	if route := turn(userText("one"), ok, userText("two"), ok, userText("three")); route.Path != "branch" {
		t.Fatalf("expected a branch, got %+v", route)
	}
	if route := turn(userText("one"), ok, userText("two"), ok, userText("three"), ok, userText("four")); route.Path != "reuse" || route.Thread != "branch-1" {
		t.Fatalf("expected the next turn on the branch, got %+v", route)
	}
	gateway.mu.Lock()
	registered, _ := gateway.puts[0]["name"].(string)
	prompt, _ := gateway.userMessages[len(gateway.userMessages)-1]["custom_prompt"].(string)
	gateway.mu.Unlock()
	if registered != outpostName(root) || !strings.HasPrefix(registered, deviceDisplayName+" ") ||
		registered == outpostName("branch-1") ||
		!strings.Contains(prompt, "("+registered+")") ||
		!strings.Contains(prompt, modelToolName(registered, "read_file")) ||
		strings.Contains(prompt, modelToolName(outpostName("branch-1"), "read_file")) {
		t.Fatalf("the routing on the branch must name the registered device %q:\n%s", registered, prompt)
	}
}

// An imported history can branch at any of its user messages: the edit names
// the message_id the import gave it.
func TestImportedHistoryBranchesAtImportedMessage(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = replyOK
	ok := assistantText("ok")
	history := []chat.Message{userText("one"), ok, userText("two"), ok, userText("three")}

	imported := routedTurn(t, manager, gateway.srv.URL, history...)
	if imported.Path != "import" {
		t.Fatalf("expected an import, got %+v", imported)
	}
	route := routedTurn(t, manager, gateway.srv.URL, userText("one"), ok, userText("two instead"))
	if route.Path != "branch" {
		t.Fatalf("expected a branch at the imported message, got %+v", route)
	}
	gateway.mu.Lock()
	edit := gateway.edits[0]
	gateway.mu.Unlock()
	want := historyMessageID(imported.Thread, 2, chat.Normalize(history)[2])
	if edit["original_message_id"] != want || edit["thread_id"] != imported.Thread {
		t.Fatalf("the edit must name the imported message %s, got %+v", want, edit)
	}
}

// An edit Quick refuses fails as retryable, so the request is tried again,
// and the retry imports the history.
func TestRejectedEditFallsBackToImport(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = replyOK
	gateway.onEditMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "error", "payload": map[string]any{"message": "Message not found - could not determine fork point"}})
	}
	ok := assistantText("ok")
	url := gateway.srv.URL
	routedTurn(t, manager, url, userText("one"))
	routedTurn(t, manager, url, userText("one"), ok, userText("side"))
	real := toolTurn([]chat.Message{userText("one"), ok, userText("real")}, nil)

	events, route, err := manager.Turn(context.Background(), testAccount(url), real)
	if err != nil || route.Path != "branch" {
		t.Fatalf("expected a branch attempt, got %+v err=%v", route, err)
	}
	var failure *StreamEvent
	for _, event := range collectEvents(t, events) {
		if event.Kind == "error" {
			failure = &event
		}
	}
	if failure == nil || failure.ErrorCode != "branch_failed" || !failure.Retryable {
		t.Fatalf("a refused edit must fail as a retryable branch_failed, got %+v", failure)
	}
	if retry := routedTurn(t, manager, url, real.Messages...); retry.Path != "import" || retry.Imported != 2 {
		t.Fatalf("the retry imports the history, got %+v", retry)
	}
}

// A client that leaves mid-reply keeps its session: once Quick ends the
// stopped reply, the next request branches at the stopped message instead of
// importing. Before that the request waits for the reply to end.
func TestStoppedReplyKeptForBranch(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	var mu sync.Mutex
	stopped := make(chan struct{})
	streaming := make(chan struct{})
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		if payload["text"] != "write a lot" {
			replyOK(ws, payload)
			return
		}
		go func() {
			defer close(streaming)
			mu.Lock()
			_ = emitInnerFrame(ws, map[string]any{"type": "message_start", "message_id": "m1", "payload": map[string]any{"role": "assistant"}})
			mu.Unlock()
			for range 200 {
				select {
				case <-stopped:
					return
				default:
				}
				mu.Lock()
				err := emitInnerFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "x"}})
				mu.Unlock()
				if err != nil {
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()
	}
	gateway.onStop = func(ws *websocket.Conn, payload map[string]any) {
		go func() {
			select {
			case <-stopped:
				return
			default:
				close(stopped)
			}
			<-streaming
			time.Sleep(50 * time.Millisecond)
			mu.Lock()
			_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "xx"}})
			mu.Unlock()
		}()
	}
	ok := assistantText("ok")
	url := gateway.srv.URL
	root := routedTurn(t, manager, url, userText("one")).Thread

	ctx, cancel := context.WithCancel(context.Background())
	events, _, err := manager.Turn(ctx, testAccount(url), toolTurn([]chat.Message{userText("one"), ok, userText("write a lot")}, nil))
	if err != nil {
		t.Fatalf("turn failed: %v", err)
	}
	for event := range events {
		if event.Kind == "text_delta" {
			break
		}
	}
	cancel()
	for range events {
	}

	// Sent while the stopped reply may still be ending: it waits for it.
	route := routedTurn(t, manager, url, userText("one"), ok, userText("write less"))
	if route.Path != "branch" || route.Reason != "stopped" {
		t.Fatalf("expected a branch at the stopped message, got %+v", route)
	}
	gateway.mu.Lock()
	edit := gateway.edits[0]
	stoppedMsg := gateway.userMessages[1]
	dials, deletes := gateway.dials, len(gateway.deletes)
	gateway.mu.Unlock()
	if edit["original_message_id"] != stoppedMsg["message_id"] || edit["thread_id"] != root {
		t.Fatalf("the edit must replace the stopped message: edit=%+v stopped=%+v", edit, stoppedMsg)
	}
	if dials != 1 || deletes != 0 {
		t.Fatalf("the stopped session is kept: dials=%d deletes=%d", dials, deletes)
	}
}

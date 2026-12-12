package quick

import (
	"context"
	"testing"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
)

// A dial takes the account's connection before any REST call: on a full
// account it fails at once with the connection limit, and user-info is not
// asked.
func TestFullAccountDialAsksNoUserInfo(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetMaxConnectionsPerAccount(1)
	busy, err := manager.reserveSlot(context.Background(), "a1", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.release()
	_, _, err = manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText("hi")}, nil))
	gateway.mu.Lock()
	asked := gateway.userInfos
	gateway.mu.Unlock()
	if !IsConnectionLimit(err) || asked != 0 {
		t.Fatalf("error %v after %d user-info calls, want the connection limit and none", err, asked)
	}
}

// user-info is asked once per account and access token: new conversations
// reuse the answer, a refreshed token asks again, and so does the next dial
// after the account was invalidated for an auth error.
func TestUserInfoIsAskedOncePerToken(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = replyOK
	acct := testAccount(gateway.srv.URL)
	refreshed := acct
	refreshed.AccessToken = "at-refreshed"
	turn := func(account auth.Account, text string, want int) {
		t.Helper()
		events, _, err := manager.Turn(context.Background(), account, toolTurn([]chat.Message{userText(text)}, nil))
		if err != nil {
			t.Fatalf("turn %q failed: %v", text, err)
		}
		collectEvents(t, events)
		gateway.mu.Lock()
		asked := gateway.userInfos
		gateway.mu.Unlock()
		if asked != want {
			t.Fatalf("after the conversation %q user-info was asked %d times, want %d", text, asked, want)
		}
	}
	turn(acct, "one", 1)
	turn(acct, "two", 1)
	turn(refreshed, "three", 2)
	manager.InvalidateConn(refreshed.ID)
	turn(refreshed, "four", 3)
}

// woken reports that wake fires within the duration.
func woken(wake <-chan struct{}, within time.Duration) bool {
	select {
	case <-wake:
		return true
	case <-time.After(within):
		return false
	}
}

// Waiting requests take connections in arrival order. While one waits, every
// account it tries is full for the requests behind it and for new ones, even
// with a connection free, and the free connection wakes the head instead.
// Taking a connection moves the head out of the queue and wakes the next one,
// and a released connection wakes the head.
func TestConnectionQueueKeepsArrivalOrder(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetMaxConnectionsPerAccount(1)
	first := manager.QueueForConnection("r1", nil)
	second := manager.QueueForConnection("r2", nil)
	for _, id := range []string{"r2", "", "newcomer"} {
		if _, err := manager.reserveSlot(context.Background(), "a1", id, true, nil); !IsConnectionLimit(err) {
			t.Fatalf("%q took a connection before r1: %v", id, err)
		}
	}
	if !woken(first, time.Second) {
		t.Fatal("a free connection must wake the head")
	}
	slot, err := manager.reserveSlot(context.Background(), "a1", "r1", true, nil)
	if err != nil {
		t.Fatalf("the head must get the connection: %v", err)
	}
	if !manager.MayTakeConnection("r2") || !woken(second, time.Second) {
		t.Fatal("the head must leave the queue with its connection and wake the next")
	}
	if _, err := manager.reserveSlot(context.Background(), "a1", "r2", false, nil); !IsConnectionLimit(err) {
		t.Fatalf("the account's only connection is taken: %v", err)
	}
	slot.release()
	if !woken(second, time.Second) {
		t.Fatal("a released connection must wake the head")
	}
	if _, err := manager.reserveSlot(context.Background(), "a1", "newcomer", false, nil); !IsConnectionLimit(err) {
		t.Fatalf("a new request must not overtake r2: %v", err)
	}
	slot, err = manager.reserveSlot(context.Background(), "a1", "r2", false, nil)
	if err != nil {
		t.Fatalf("r2 must get the released connection: %v", err)
	}
	slot.release()
	if !manager.MayTakeConnection("newcomer") {
		t.Fatal("the queue must be empty")
	}
}

// A waiting request holds back the others only on the accounts it tries. A
// connection that frees on an account it failed on is not offered to it, and
// a new request takes it at once; on an account it tries, it still comes
// first.
func TestQueueHeadLeavesTheAccountsItExcludes(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetMaxConnectionsPerAccount(1)
	busy, err := manager.reserveSlot(context.Background(), "c", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	head := manager.QueueForConnection("head", map[string]bool{"c": true})
	busy.release()
	if woken(head, 100*time.Millisecond) {
		t.Fatal("the head was woken for an account it does not try")
	}
	if !manager.MayTakeConnection("newcomer") {
		t.Fatal("an account the head does not try must be open to a new request")
	}
	slot, err := manager.reserveSlot(context.Background(), "c", "newcomer", false, nil)
	if err != nil {
		t.Fatalf("a new request must take the connection the head does not try: %v", err)
	}
	slot.release()
	if _, err := manager.reserveSlot(context.Background(), "d", "newcomer", false, nil); !IsConnectionLimit(err) {
		t.Fatalf("a new request must not overtake the head on an account it tries: %v", err)
	}
	if !woken(head, time.Second) {
		t.Fatal("the free connection of an account the head tries must wake it")
	}
}

// A request offered a free connection that takes none within wakeGrace no
// longer holds back the others: the connection is offered to the next request,
// and once that one's grace ends too, a new request takes it.
func TestQueueOfferPassesOnAfterTheGrace(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetMaxConnectionsPerAccount(1)
	busy, err := manager.reserveSlot(context.Background(), "c", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	head := manager.QueueForConnection("head", nil)
	next := manager.QueueForConnection("next", nil)
	busy.release()
	if !woken(head, time.Second) {
		t.Fatal("the released connection must be offered to the head")
	}
	if _, err := manager.reserveSlot(context.Background(), "c", "newcomer", false, nil); !IsConnectionLimit(err) {
		t.Fatalf("a new request must not overtake the head within its grace: %v", err)
	}
	if woken(next, 0) || !woken(next, 2*wakeGrace) {
		t.Fatal("the connection must be offered to the next request once the head's grace ends")
	}
	time.Sleep(wakeGrace + 50*time.Millisecond)
	slot, err := manager.reserveSlot(context.Background(), "c", "newcomer", false, nil)
	if err != nil {
		t.Fatalf("a new request must take the connection nobody took: %v", err)
	}
	slot.release()
}

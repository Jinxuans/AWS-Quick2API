package server

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
)

// queueSetup answers every user message with "ok", except that a message
// containing "slow" waits for release; served lists the messages Quick got,
// each by the first of labels it contains.
type queueSetup struct {
	stub    *gatewayStub
	srv     *Server
	busy    chan struct{}
	release func()
	served  func() []string
}

func newQueueSetup(t *testing.T, labels []string, ids ...string) *queueSetup {
	t.Helper()
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, ids...)
	q := &queueSetup{stub: stub, srv: srv, busy: make(chan struct{}, 1)}
	released := make(chan struct{})
	q.release = sync.OnceFunc(func() { close(released) })
	t.Cleanup(q.release)
	var served []string
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		text, _ := payload["text"].(string)
		for _, label := range labels {
			if strings.Contains(text, label) {
				stub.mu.Lock()
				served = append(served, label)
				stub.mu.Unlock()
				break
			}
		}
		if strings.Contains(text, "slow") {
			q.busy <- struct{}{}
			<-released
		}
		complete(ws, "ok")
	}
	q.served = func() []string {
		stub.mu.Lock()
		defer stub.mu.Unlock()
		return append([]string(nil), served...)
	}
	return q
}

// post sends a one-message conversation and delivers its response on results.
func (q *queueSetup) post(text string, results chan<- *httptest.ResponseRecorder) {
	go func() {
		results <- postAPI(q.srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"`+text+`"}]}`)
	}()
}

// waitBusy waits until the slow request holds its connection.
func (q *queueSetup) waitBusy(t *testing.T) {
	t.Helper()
	select {
	case <-q.busy:
	case <-time.After(5 * time.Second):
		t.Fatal("the slow request never reached Quick")
	}
}

func expectOK(t *testing.T, results <-chan *httptest.ResponseRecorder, n int) {
	t.Helper()
	for range n {
		select {
		case response := <-results:
			if response.Code != http.StatusOK {
				t.Fatalf("every request must succeed: %d %s", response.Code, response.Body.String())
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a request never finished")
		}
	}
}

// A request waiting for a connection gets the next one free. A request that
// arrives later and finds a connection free, before the waiting one heard of
// it, waits behind it instead of taking it.
func TestQueuedRequestIsNotOvertaken(t *testing.T) {
	q := newQueueSetup(t, []string{"slow", "waited", "later"}, "a1")
	q.srv.manager.SetMaxConnectionsPerAccount(1)
	slow := make(chan *httptest.ResponseRecorder, 1)
	q.post("slow", slow)
	q.waitBusy(t)

	queued := make(chan *httptest.ResponseRecorder, 2)
	q.post("waited", queued)
	deadline := time.Now().Add(5 * time.Second)
	for q.srv.manager.MayTakeConnection("probe") {
		if time.Now().After(deadline) {
			t.Fatal("the second request never queued")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A connection frees without a release the queue hears of, as when a
	// lowered cap ends.
	q.srv.manager.SetMaxConnectionsPerAccount(2)
	q.post("later", queued)
	expectOK(t, queued, 2)
	q.release()
	expectOK(t, slow, 1)
	if order := q.served(); !slices.Equal(order, []string{"slow", "waited", "later"}) {
		t.Fatalf("Quick served %v: the waiting request must come before the later one", order)
	}
}

// A queued request leaves the accounts that failed it for another reason
// than a full account to the requests behind it. Here a1 refused the tools of
// the request, which then queued for a2: a new request takes a1's free
// connection at once instead of queueing behind it, and the queued request
// still gets a2 once that frees.
func TestQueuedRequestLeavesTheAccountItFailedOn(t *testing.T) {
	q := newQueueSetup(t, []string{"slow", "tools", "newcomer"}, "a1", "a2")
	q.srv.manager.SetMaxConnectionsPerAccount(1)
	q.srv.store.MarkCooldownWithKind("a1", auth.CooldownRateLimited, time.Minute, "throttled")
	slow := make(chan *httptest.ResponseRecorder, 1)
	q.post("slow", slow)
	q.waitBusy(t)
	q.srv.store.ResetCooldown("a1")

	q.stub.mu.Lock()
	q.stub.refusePuts = 1
	q.stub.mu.Unlock()
	tools := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		tools <- postAPI(q.srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"tools"}],
			"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}]}`)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		q.stub.mu.Lock()
		refused := q.stub.refusePuts == 0
		q.stub.mu.Unlock()
		if refused {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a1 never refused the tools")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The request queues for a2 right after the refusal.
	time.Sleep(100 * time.Millisecond)
	newcomer := make(chan *httptest.ResponseRecorder, 1)
	q.post("newcomer", newcomer)
	select {
	case response := <-newcomer:
		if response.Code != http.StatusOK {
			t.Fatalf("the new request failed: %d %s", response.Code, response.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("the new request must take a1's free connection at once")
	}
	select {
	case early := <-tools:
		t.Fatalf("the queued request must wait for a2, got %d %s", early.Code, early.Body.String())
	default:
	}
	q.release()
	expectOK(t, tools, 1)
	expectOK(t, slow, 1)
	if order := q.served(); !slices.Equal(order, []string{"slow", "newcomer", "tools"}) {
		t.Fatalf("Quick served %v: the new request must use a1 while the queued one waits for a2", order)
	}
}

// The only usable account refuses a connection the gateway counted as free,
// because other clients of the account use it, and every other account is
// cooling down. The request has hit a connection limit, so it waits for a
// connection instead of failing at once, and gets the one that frees.
func TestConnectionLimitThenCoolingStillQueues(t *testing.T) {
	q := newQueueSetup(t, []string{"slow", "queued"}, "a1", "a2")
	q.srv.store.MarkCooldownWithKind("a2", auth.CooldownRateLimited, time.Minute, "throttled")
	q.srv.manager.SetMaxConnectionsPerAccount(2)
	slow := make(chan *httptest.ResponseRecorder, 1)
	q.post("slow", slow)
	q.waitBusy(t)

	q.stub.mu.Lock()
	q.stub.rejectDials = 1
	q.stub.mu.Unlock()
	queued := make(chan *httptest.ResponseRecorder, 1)
	q.post("queued", queued)
	select {
	case early := <-queued:
		t.Fatalf("the request must wait for a connection, got %d %s", early.Code, early.Body.String())
	case <-time.After(500 * time.Millisecond):
	}
	q.stub.mu.Lock()
	left := q.stub.rejectDials
	q.stub.mu.Unlock()
	if left != 0 {
		t.Fatal("the account never refused the dial")
	}
	q.release()
	expectOK(t, queued, 1)
	expectOK(t, slow, 1)
}

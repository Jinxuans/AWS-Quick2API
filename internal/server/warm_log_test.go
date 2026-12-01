package server

import (
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/config"
)

// A request that ran on a spare socket says so where the operator looks: its
// attempt in the request log carries a warm flag and how long the spare had
// waited (not a word hidden in the miss reason), the console's request list
// marks it, and the totals count it. One that dialed for itself carries none.
func TestWarmSpareIsMarkedInTheLogAndTheRequestList(t *testing.T) {
	stub, srv, requestLog, _ := newContentServer(t, config.ContentOff)
	srv.manager.SetWarmSpare(time.Minute)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "ok") }

	cold := postAPI(srv, "/v1/chat/completions", chatBody("one", ""))
	if cold.Code != http.StatusOK {
		t.Fatalf("first request: %d %s", cold.Code, cold.Body.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for srv.manager.WarmSpares() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("no spare was dialed after the first request")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond) // the spare waits a measurable time
	warm := postAPI(srv, "/v1/chat/completions", chatBody("two", ""))
	if warm.Code != http.StatusOK {
		t.Fatalf("second request: %d %s", warm.Code, warm.Body.String())
	}

	requestLog.Flush()
	attemptOf := func(header http.Header) map[string]any {
		t.Helper()
		_, detail, _ := getDetail(t, srv, header.Get("X-Request-Id"))
		attempts := eventsOfType(detail.Events, "attempt")
		if len(attempts) != 1 {
			t.Fatalf("%d attempts logged, want 1", len(attempts))
		}
		return attempts[0]
	}
	coldAttempt, warmAttempt := attemptOf(cold.Header()), attemptOf(warm.Header())
	if coldAttempt["warm"] != nil || coldAttempt["spare_age_ms"] != nil {
		t.Fatalf("a request that dialed for itself is marked warm: %v", coldAttempt)
	}
	if warmAttempt["warm"] != true {
		t.Fatalf("the attempt on a spare is not marked warm: %v", warmAttempt)
	}
	if age, _ := warmAttempt["spare_age_ms"].(float64); age < 1 {
		t.Fatalf("spare_age_ms = %v, want how long the spare waited", warmAttempt["spare_age_ms"])
	}
	if detail, _ := warmAttempt["detail"].(string); detail != "" {
		t.Fatalf("the warm marker must not live in the miss reason's detail: %q", detail)
	}

	snap := srv.metrics.Snapshot()
	if snap.Totals.WarmSpareHits != 1 || snap.Totals.Requests != 2 {
		t.Fatalf("totals %+v, want 2 requests of which 1 on a spare", snap.Totals)
	}
	if len(snap.Recent) != 2 || !snap.Recent[0].Warm || snap.Recent[1].Warm {
		t.Fatalf("recent feed %+v, want only the second request marked warm", snap.Recent)
	}
}

package quick

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
)

// Close lets a turn still running end first: a server's drain leaves turns
// finishing after their requests. The session such a turn publishes is closed
// and deleted with the rest of the pool, its cleanup waited for, instead of
// staying open after the pool was swept.
func TestCloseWaitsForRunningTurns(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		time.Sleep(300 * time.Millisecond)
		replyOK(ws, payload)
	}
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText("hi")}, nil))
	if err != nil {
		t.Fatal(err)
	}
	manager.Close()
	ended := false
drain:
	for {
		select {
		case _, ok := <-events:
			if !ok {
				ended = true
				break drain
			}
		default:
			break drain
		}
	}
	if !ended {
		t.Fatal("Close returned while the turn was still running")
	}
	waitFor(t, "the turn's session to be deleted", func() bool {
		gateway.mu.Lock()
		defer gateway.mu.Unlock()
		return slices.Contains(gateway.deletes, route.Thread)
	})
}

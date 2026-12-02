package quick

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
)

// The preload tests send an unconfirmed first turn the way Quick sometimes
// starts a session: the model replies before aqe_preload_complete, so it has
// no client tools.

type preloadHarness struct {
	t       *testing.T
	gateway *mockGateway
	manager *Manager
	tools   []chat.Tool
}

func newPreloadHarness(t *testing.T) *preloadHarness {
	t.Helper()
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "ok"}})
	}
	return &preloadHarness{t: t, gateway: gateway, manager: manager, tools: []chat.Tool{{Name: "read_file"}}}
}

// confirming sets whether the gateway confirms the skill preload.
func (h *preloadHarness) confirming(on bool) {
	h.gateway.mu.Lock()
	h.gateway.noPreloadConfirm = !on
	h.gateway.mu.Unlock()
}

// turn runs one request and returns its route and error event, if any.
func (h *preloadHarness) turn(requestID string, messages ...chat.Message) (Route, *StreamEvent) {
	h.t.Helper()
	req := toolTurn(messages, h.tools)
	req.RequestID = requestID
	events, route, err := h.manager.Turn(context.Background(), testAccount(h.gateway.srv.URL), req)
	if err != nil {
		h.t.Fatalf("%s: turn failed to start: %v", requestID, err)
	}
	for _, event := range collectEvents(h.t, events) {
		if event.Kind == "error" {
			return route, &event
		}
	}
	return route, nil
}

func (h *preloadHarness) wantMissing(requestID, text string, retryable bool) {
	h.t.Helper()
	_, failure := h.turn(requestID, userText(text))
	if failure == nil || failure.ErrorCode != "skill_preload_missing" || failure.Retryable != retryable {
		h.t.Fatalf("%s %q: failure = %+v, want skill_preload_missing with retryable=%t", requestID, text, failure, retryable)
	}
}

// A fresh manager has seen no confirmation yet; the check is on all the same.
// After a gateway restart the check used to wait for a first confirmation, so
// every first turn that started without the tools was answered in text.
func TestPreloadCheckIsOnAfterRestart(t *testing.T) {
	h := newPreloadHarness(t)
	h.confirming(false)
	h.wantMissing("r1", "first turn after a restart", true)
}

// A request that keeps missing is retried preloadRetries times and then
// fails for good, and the next request starts its own count.
func TestPreloadRetriesAreCappedPerRequest(t *testing.T) {
	h := newPreloadHarness(t)
	h.confirming(false)
	for i := range preloadRetries {
		h.wantMissing("r1", fmt.Sprintf("miss %d", i+1), true)
	}
	h.wantMissing("r1", "the miss after the last retry", false)
	h.wantMissing("r2", "another request is retried again", true)
}

// A confirmed first turn works, and a session Quick did confirm is pooled
// and reused.
func TestPreloadConfirmedSessionIsReused(t *testing.T) {
	h := newPreloadHarness(t)
	if _, failure := h.turn("r1", userText("one")); failure != nil {
		t.Fatalf("a confirmed preload must succeed: %+v", failure)
	}
	route, failure := h.turn("r2", userText("one"), assistantText("ok"), userText("two"))
	if failure != nil || route.Path != "reuse" {
		t.Fatalf("route = %+v failure = %+v, want a reused session", route, failure)
	}
}

// When Quick has stopped confirming altogether, failing every request would
// not help: after preloadStandDown misses in a row across requests the check
// stands down, and the next confirmation arms it again. The session such a
// stood-down turn started is not pooled: reusing it would answer every later
// turn without the client tools.
func TestPreloadStandsDownWhenQuickStopsConfirming(t *testing.T) {
	h := newPreloadHarness(t)
	h.confirming(false)
	for i := range preloadStandDown {
		h.wantMissing(fmt.Sprintf("q%d", i), "miss", true)
	}
	if _, failure := h.turn("late", userText("let through")); failure != nil {
		t.Fatalf("after %d misses in a row the check stands down: %+v", preloadStandDown, failure)
	}
	if route, _ := h.turn("next", userText("let through"), assistantText("ok"), userText("next")); route.Path == "reuse" {
		t.Fatalf("a session without a confirmed preload was reused: %+v", route)
	}
	h.confirming(true)
	if _, failure := h.turn("back", userText("confirmed again")); failure != nil {
		t.Fatalf("a confirmed preload must succeed: %+v", failure)
	}
	h.confirming(false)
	h.wantMissing("again", "armed again after a confirmation", true)
}

// A failed confirmation fails the turn like a missing one, and the log names
// Quick's own payload and the frames the turn saw.
func TestPreloadFailedConfirmationFailsTheTurn(t *testing.T) {
	h := newPreloadHarness(t)
	h.confirming(false)
	h.gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "aqe_preload_complete", "payload": map[string]any{"skill_name": "quick2api", "success": false, "reason": "skill_not_found"}})
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "ok"}})
	}
	h.wantMissing("r1", "failed confirmation", true)
}

// The frame trail is kept for the log line.
func TestPreloadMissLogNamesTheTrail(t *testing.T) {
	c := &conversation{}
	c.beginTrail()
	c.noteInbound("status")
	c.noteInbound("thinking_delta")
	c.noteInbound("thinking_delta")
	if got := strings.Join(c.trailText(), ","); !strings.Contains(got, "status@") || !strings.Contains(got, "thinking_delta×2@") {
		t.Fatalf("trail = %q", got)
	}
}

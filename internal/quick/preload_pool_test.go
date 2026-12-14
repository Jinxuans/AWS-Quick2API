package quick

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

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

// The check never stands down. Quick sends no confirmation for a session whose
// preload failed, so a reply that starts first is a failure however many came
// before it: letting it through is a 200 with a "tools unavailable" text that
// clients take as final (2026-12-02: 72 of them in half an hour, because the
// old global stand-down counted every attempt of every request).
func TestPreloadNeverStandsDown(t *testing.T) {
	h := newPreloadHarness(t)
	h.confirming(false)
	// More misses in a row than the old threshold of 20: each request spends
	// all its retries, 4 attempts apiece.
	for i := range 8 {
		id := fmt.Sprintf("q%d", i)
		for range preloadRetries {
			h.wantMissing(id, "miss", true)
		}
		h.wantMissing(id, "gave up", false)
	}
	h.wantMissing("late", "still a failure, not a text answer", true)
	h.wantMissing("late", "and it is retried like any other request", true)

	// A confirmation works at once; nothing has to re-arm anything.
	h.confirming(true)
	if _, failure := h.turn("back", userText("confirmed again")); failure != nil {
		t.Fatalf("a confirmed preload must succeed: %+v", failure)
	}
	h.confirming(false)
	h.wantMissing("again", "failing again right after a confirmation", true)
}

// A session whose preload was not confirmed is never reused: the failed turn
// closes it, so the next turn of the conversation imports into a new one.
func TestPreloadMissedSessionIsNotReused(t *testing.T) {
	h := newPreloadHarness(t)
	h.confirming(false)
	h.wantMissing("r1", "missed", true)
	h.confirming(true)
	route, failure := h.turn("r2", userText("missed"), assistantText("ok"), userText("again"))
	if failure != nil || route.Path == "reuse" {
		t.Fatalf("route = %+v failure = %+v, want a fresh session", route, failure)
	}
}

// A failed confirmation fails the turn like a missing one, and the log names
// Quick's own payload and the frames the turn saw.
func TestPreloadFailedConfirmationFailsTheTurn(t *testing.T) {
	h := newPreloadHarness(t)
	h.confirming(false)
	h.gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "aqe_preload_complete", "payload": map[string]any{"skill_name": preloadedSkills[0], "success": false, "reason": "skill_not_found"}})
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

// Every watched first turn counts for or against its account, which is what
// lets the pool draw fewer new conversations onto an account that keeps
// missing. A turn after the first is not watched and counts for nothing.
func TestPreloadOutcomesAreNotedPerAccount(t *testing.T) {
	h := newPreloadHarness(t)
	h.manager.store.SetPreloadHalfLife(time.Hour)
	h.confirming(false)
	h.wantMissing("r1", "first miss", true)
	h.wantMissing("r1", "second miss", true)
	h.confirming(true)
	if _, failure := h.turn("r2", userText("confirmed")); failure != nil {
		t.Fatalf("a confirmed preload must succeed: %+v", failure)
	}
	if _, failure := h.turn("r3", userText("confirmed"), assistantText("ok"), userText("second turn")); failure != nil {
		t.Fatalf("second turn: %+v", failure)
	}
	got := h.manager.store.Statuses()[0].Preload
	if got == nil || got.Samples < 2.99 || got.Samples > 3.01 || got.MissPercent != 67 {
		t.Fatalf("preload status = %+v, want 3 first turns, 67%% of them missed", got)
	}
}

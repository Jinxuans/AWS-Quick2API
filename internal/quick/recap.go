package quick

import (
	"context"
	"errors"
	"strings"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
)

// A recap request (omp's <recap>, Claude Code's away summary) asks for a
// short summary of the conversation so far. Quick has its own: recap_session,
// what the desktop app shows a user returning after a break. It answers in
// the conversation's language within seconds and leaves the session as it
// was, so the user's next real turn reuses the session directly. Run as a
// turn instead, the recap's exchange lands on the session, and the next turn
// has to branch past it.

// recapWait bounds a recap_session; a long imported history took 13 s.
const recapWait = 60 * time.Second

// errRecapFailed is a recap Quick did not produce; the request then runs as
// an ordinary turn on the same session.
var errRecapFailed = errors.New("Quick cloud produced no recap")

// recapTurn answers a recap request with recap_session on the session that
// holds the request's history: a pooled one, a dormant one reattached, or,
// failing both, a new one with the history imported. ok is false when the
// request does not qualify; the caller then runs it as an ordinary turn.
func (m *Manager) recapTurn(ctx context.Context, acct auth.Account, req TurnRequest, key, stickKey string, messages []chat.Message, last chat.Message) (<-chan StreamEvent, Route, bool, error) {
	if len(messages) < 2 || !forkableMessage(last) || len(req.Images) > 0 {
		return nil, Route{}, false, nil
	}
	conv, route, err := m.recapSession(ctx, acct, req, key, stickKey, messages, last)
	if err != nil {
		return nil, route, true, err
	}
	identity := accountIdentity(acct)
	events := make(chan StreamEvent, 64)
	m.turns.Go(func() {
		defer close(events)
		conv.turnMu.Lock()
		defer conv.turnMu.Unlock()
		if conv.runRecap(ctx, key, conv.identityRedactor(req), events) {
			return
		}
		// No recap: answer as an ordinary turn, which the session can serve.
		conv.runTurn(ctx, req, identity, messages, last, events)
	})
	return events, route, true, nil
}

// recapSession finds or makes the session holding messages[:len-1].
func (m *Manager) recapSession(ctx context.Context, acct auth.Account, req TurnRequest, key, stickKey string, messages []chat.Message, last chat.Message) (*conversation, Route, error) {
	if entry := m.takeSession(key, acct.ID); entry != nil {
		conv := entry.conv
		route := Route{Path: "recap", Reason: "hit", Thread: conv.thread}
		conv.req.Store(req.RequestID)
		m.markStick(stickKey, conv, stickInUse)
		// Should the recap fail, the turn runs here with the caller's tools.
		registry, err := newToolRegistry(req.Tools)
		if err != nil {
			conv.close("invalid_tools")
			return nil, route, err
		}
		conv.registry = registry
		if err := conv.register(ctx); err != nil {
			conv.close("register_failed")
			return nil, route, err
		}
		return conv, route, nil
	}
	fallback, fallbackDetail := "", ""
	if rec := m.takeDormant(key, acct.ID); rec != nil {
		conv, route, err := m.reattach(ctx, acct, req, rec, stickKey)
		if err == nil {
			conv.req.Store(req.RequestID)
			route.Path = "recap"
			return conv, route, nil
		}
		var stale *staleDormantError
		if !errors.As(err, &stale) {
			m.restoreDormant(rec)
			return nil, route, err
		}
		fallback, fallbackDetail = "reattach_failed", stale.Error()
	}
	conv, route, err := m.importConversation(ctx, acct, req, stickKey, messages, last, fallback, fallbackDetail, false)
	if err == nil {
		route.Path = "recap"
	}
	return conv, route, err
}

// runRecap asks Quick for the session's recap and streams it as the reply,
// redacted by redact. The session is unchanged, so it goes back to the pool
// under key, the history it held. It reports false, having sent nothing,
// when Quick produced no recap.
func (c *conversation) runRecap(ctx context.Context, key string, redact *redactor, out chan<- StreamEvent) bool {
	c.beginTrail()
	requestID := "recap-" + NewUUID()
	if err := c.write(map[string]any{"type": "recap_session", "payload": map[string]any{
		"session_id": c.thread,
		"request_id": requestID,
	}}); err != nil {
		return false
	}
	recap, err := c.awaitRecap(ctx, requestID)
	if err != nil {
		if ctx.Err() != nil {
			// The client left; nothing reached the session.
			out <- errorEvent(ctx.Err())
			c.publishSession(key, nil, false)
			return true
		}
		return false
	}
	recap = redact.text(recap)
	reply := chat.Message{Role: "assistant", Blocks: []chat.Block{{Type: "text", Text: recap}}}
	select {
	case out <- StreamEvent{Kind: "text_delta", Text: recap}:
	case <-ctx.Done():
	}
	c.mgr.markStick(c.currentStickKey(), c, stickPooled)
	c.publishSession(key, nil, false)
	select {
	case out <- StreamEvent{Kind: "complete", Reply: &reply, Pooled: true}:
	case <-ctx.Done():
	}
	return true
}

// awaitRecap reads frames until Quick answers requestID.
func (c *conversation) awaitRecap(ctx context.Context, requestID string) (string, error) {
	timer := time.NewTimer(recapWait)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-timer.C:
			return "", errRecapFailed
		case batch, ok := <-c.batches:
			if !ok {
				return "", errRecapFailed
			}
			for _, event := range batch {
				c.noteInbound(event.kind)
				switch event.kind {
				case "permission_request":
					if _, err := c.permission(event); err != nil {
						return "", errRecapFailed
					}
				case "recap_result":
					if stringField(event.payload, "request_id") != requestID {
						continue
					}
					recap := strings.TrimSpace(stringField(event.payload, "recap"))
					if stringField(event.payload, "error_code") != "" || recap == "" {
						return "", errRecapFailed
					}
					return recap, nil
				}
			}
		}
	}
}

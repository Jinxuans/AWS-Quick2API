package quick

import (
	"errors"
	"testing"
)

func frame(kind string, payload map[string]any) inbound {
	return inbound{kind: kind, payload: payload}
}

// Frames that end a turn without a reply fail it at once, retryable on a
// fresh session, instead of leaving the turn to the idle timeout.
func TestReplyFailsOnAbortedOrTruncatedTurn(t *testing.T) {
	for _, kind := range []string{"turn_aborted", "stream_truncated", "turn_failed", "session_error", "stream_error"} {
		tr := newReplyTranslator("smart", "", nil)
		if _, _, err := tr.ingest(frame("text_delta", map[string]any{"delta": "partial"})); err != nil {
			t.Fatalf("%s: text_delta: %v", kind, err)
		}
		_, done, err := tr.ingest(frame(kind, map[string]any{}))
		var upstream *UpstreamError
		if done || !errors.As(err, &upstream) || upstream.Code != kind || !upstream.Retryable {
			t.Fatalf("%s: done=%v err=%#v, want a retryable failure coded %q", kind, done, err, kind)
		}
	}
}

// Terminal names some clients report are only honoured once this turn has
// started: before that they can only be the tail of the previous turn.
func TestReplyIgnoresStaleTerminalFrames(t *testing.T) {
	for _, kind := range []string{"turn_ended", "turn_completed", "chat_complete"} {
		tr := newReplyTranslator("smart", "", nil)
		if events, done, err := tr.ingest(frame(kind, map[string]any{})); err != nil || done || len(events) != 0 {
			t.Fatalf("%s before any frame of the turn: events=%v done=%v err=%v, want ignored", kind, events, done, err)
		}
		_, _, _ = tr.ingest(frame("text_delta", map[string]any{"delta": "hi"}))
		if _, _, err := tr.ingest(frame(kind, map[string]any{})); err == nil {
			t.Fatalf("%s after the turn started must end it", kind)
		}
	}
}

// A message_complete that expects another message does not end the turn;
// the next message's snapshot is reconciled against that message alone.
func TestReplyContinuationKeepsTurnOpen(t *testing.T) {
	tr := newReplyTranslator("smart", "", nil)
	steps := []inbound{
		{kind: "message_start", messageID: "m1"},
		frame("text_delta", map[string]any{"delta": "First."}),
		frame("message_complete", map[string]any{"text": "First.", "continuation_expected": true}),
		{kind: "message_start", messageID: "m2"},
		frame("text_delta", map[string]any{"delta": "Sec"}),
		frame("text_complete", map[string]any{"text": "Second."}),
	}
	var text string
	for _, step := range steps {
		events, done, err := tr.ingest(step)
		if err != nil || done {
			t.Fatalf("%s: done=%v err=%v", step.kind, done, err)
		}
		for _, event := range events {
			text += event.Text
		}
	}
	events, done, err := tr.ingest(frame("message_complete", map[string]any{"text": "Second."}))
	if err != nil || !done {
		t.Fatalf("final message_complete: done=%v err=%v", done, err)
	}
	for _, event := range events {
		text += event.Text
	}
	if text != "First.\n\nSecond." {
		t.Fatalf("reply = %q", text)
	}
}

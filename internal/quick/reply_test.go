package quick

import (
	"errors"
	"testing"

	"quick2api/internal/chat"
)

func frame(kind string, payload map[string]any) inbound {
	return inbound{kind: kind, payload: payload}
}

// Frames that end a turn without a reply fail it at once, retryable on a
// fresh session, instead of leaving the turn to the idle timeout.
func TestReplyFailsOnAbortedOrTruncatedTurn(t *testing.T) {
	for _, kind := range []string{"turn_aborted", "stream_truncated", "turn_failed", "session_error", "stream_error"} {
		tr := newReplyTranslator("smart", "", nil, nil, nil)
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
		tr := newReplyTranslator("smart", "", nil, nil, nil)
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
	tr := newReplyTranslator("smart", "", nil, nil, nil)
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

// Quick resumes its text after running one of its own tools inside the same
// message, without a break (captured frames, 2026-11-27). The client gets a
// paragraph break there; snapshots, which hold the unbroken text, still
// reconcile, and the recorded reply is what the client saw.
func TestReplySeparatesTextAroundBuiltInTools(t *testing.T) {
	tool := func(id string) []inbound {
		return []inbound{
			frame("tool_start", map[string]any{"tool_name": "ripgrep", "tool_id": id}),
			frame("tool_arguments", map[string]any{"tool_id": id}),
			frame("tool_result", map[string]any{"tool_id": id, "status": "complete"}),
		}
	}
	full := "Searching the file.The flag cut values, retrying.\nA,B,C"
	steps := append([]inbound{{kind: "message_start", messageID: "m1"}}, tool("t0")...)
	steps = append(steps, frame("text_delta", map[string]any{"delta": "Searching the file."}))
	steps = append(steps, tool("t1")...)
	steps = append(steps, frame("text_delta", map[string]any{"delta": "The flag cut values, retrying.\n"}))
	steps = append(steps, tool("t2")...)
	steps = append(steps,
		frame("text_delta", map[string]any{"delta": "A,B"}),
		frame("text_complete", map[string]any{"text": full}),
		frame("message_complete", map[string]any{"text": full}),
	)
	tr := newReplyTranslator("smart", "", nil, nil, nil)
	var text string
	done := false
	for _, step := range steps {
		events, finished, err := tr.ingest(step)
		if err != nil {
			t.Fatalf("%s: %v", step.kind, err)
		}
		done = done || finished
		for _, event := range events {
			text += event.Text
		}
	}
	want := "Searching the file.\n\nThe flag cut values, retrying.\n\nA,B,C"
	if !done || text != want {
		t.Fatalf("reply = %q (done=%v), want %q", text, done, want)
	}
	if blocks := tr.blocks(); len(blocks) != 1 || blocks[0].Text != want {
		t.Fatalf("recorded reply = %+v, want the text the client received", blocks)
	}
}

// A reply of only invisible characters reaches neither the client nor the
// recorded history, so the turn ends as an empty reply; leading blanks before
// visible text still arrive with it.
func TestReplyHoldsInvisibleOnlyText(t *testing.T) {
	run := func(deltas ...string) (string, []chat.Block) {
		tr := newReplyTranslator("smart", "", nil, nil, nil)
		var text, full string
		for _, delta := range deltas {
			full += delta
			events, _, err := tr.ingest(frame("text_delta", map[string]any{"delta": delta}))
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				text += event.Text
			}
		}
		events, done, err := tr.ingest(frame("message_complete", map[string]any{"text": full}))
		if err != nil || !done {
			t.Fatalf("message_complete: done=%v err=%v", done, err)
		}
		for _, event := range events {
			text += event.Text
		}
		return text, tr.blocks()
	}
	if text, blocks := run("\u200b", "\n \u200d"); text != "" || len(blocks) != 0 {
		t.Fatalf("invisible reply = %q, blocks %+v; want nothing", text, blocks)
	}
	if text, blocks := run("\u200b\n", "Hi"); text != "\u200b\nHi" || len(blocks) != 1 || blocks[0].Text != text {
		t.Fatalf("reply = %q, blocks %+v; want the held blanks before the text", text, blocks)
	}
}

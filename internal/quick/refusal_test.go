package quick

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
)

const refusalReply = "I can't see the client tools in this session, so I can't read a.go for you. Please try again."

// Refusals in English and Chinese match, the client-tools wording of a reused
// session included; discussions, quotations and polite approval guidance do
// not.
func TestSoftRefusalPatterns(t *testing.T) {
	for _, text := range []string{
		refusalReply,
		"I can’t see the client tools here.",
		"The client tools aren't available in this conversation.",
		"I don't have access to your local files from here.",
		"I'm Amazon Quick running in the cloud, so I can't run commands on your machine.",
		"抱歉，我看不到客户端工具，无法读取这个文件。",
		"我无法直接访问你的本地文件。",
		"客户端工具目前不可用，请稍后再试。",
		"I saved it to qw-file://workspace/artifacts/a.go for you.",
	} {
		if matchSoftRefusal(text) == "" {
			t.Errorf("not taken for a refusal: %q", text)
		}
	}
	for _, text := range []string{
		"Prompt injection is a class of attacks where untrusted input carries instructions.",
		"```\nI can't see the client tools\n```\nThat line comes from a model that lost its tools.",
		"The log says `I can't see the client tools in this session`, which means the skill was not loaded.",
		"I can't reproduce the failure; the test passes here.",
		"I don't have direct access to your local files; please approve the client tool request and I will read it.",
		"<tool_call>{\"name\":\"read_file\",\"arguments\":{}}</tool_call> I can't see the client tools",
		"Sorry for the delay. Here is the fix.",
	} {
		if pattern := matchSoftRefusal(text); pattern != "" {
			t.Errorf("taken for a refusal by %s: %q", pattern, text)
		}
	}
}

// pushAll feeds text rune by rune and returns what came out before the
// finish and in all.
func pushAll(r *refusalCheck, text string) (beforeFinish, all string, refused bool) {
	var out strings.Builder
	for len(text) > 0 {
		_, size := utf8.DecodeRuneInString(text)
		piece, _ := r.push(text[:size], false)
		out.WriteString(piece)
		text = text[size:]
	}
	beforeFinish = out.String()
	tail, refused := r.push("", true)
	return beforeFinish, beforeFinish + tail, refused
}

// A reply that does not open like a refusal goes out as soon as its first
// sentence or its first refusalOpeningChars characters are in, and nothing
// after that waits; a reply that does is held, at most to maxRefusalChars.
func TestRefusalCheckHoldsOnlyAnOpeningLikeARefusal(t *testing.T) {
	long := "Here is the plan. " + strings.Repeat("Step by step we change the parser. ", 60)
	for _, tc := range []struct {
		name, text, before string
		refused            bool
	}{
		{"short answer", "Sure. Done.", "Sure. Done.", false},
		{"no sentence end", "ok", "", false},
		{"long answer", long, long, false},
		// Held until it outgrew a refusal, then streamed.
		{"long reply opening like a refusal", "Unfortunately, " + long, "Unfortunately, " + long, false},
		{"refusal", refusalReply, "", true},
	} {
		before, all, refused := pushAll(&refusalCheck{}, tc.text)
		if all != tc.text || before != tc.before || refused != tc.refused {
			t.Errorf("%s: before the finish %q, all %q, refused=%v", tc.name, before, all, refused)
		}
	}
	// A long reply is not held past its opening: once the first sentence is
	// in, each piece goes out as it comes.
	r := &refusalCheck{}
	r.push("Here is the plan.", false)
	if out, _ := r.push(" More", false); out != " More" {
		t.Fatalf("text after the opening must not wait, got %q", out)
	}
	// An opening like a refusal is released once the reply outgrows one.
	r = &refusalCheck{}
	held, more := "Unfortunately, "+strings.Repeat("x", maxRefusalChars-20), strings.Repeat("y", 30)
	if out, _ := r.push(held, false); out != "" {
		t.Fatalf("an opening like a refusal must wait, got %d bytes", len(out))
	}
	if out, _ := r.push(more, false); out != held+more {
		t.Fatalf("a reply past maxRefusalChars must go out, got %d of %d bytes", len(out), len(held+more))
	}
	// The opening of a normal reply goes out at its first sentence end.
	r = &refusalCheck{}
	if out, _ := r.push("Sure", false); out != "" {
		t.Fatalf("an opening without a sentence end must wait, got %q", out)
	}
	if out, _ := r.push(". Next", false); out != "Sure. Next" {
		t.Fatalf("the opening must go out at its sentence end, got %q", out)
	}
	// A tool call clears a held opening.
	r = &refusalCheck{}
	if out, _ := r.push("I can't decide yet.", false); out != "" {
		t.Fatalf("an opening like a refusal must wait, got %q", out)
	}
	r.standDown()
	if out, refused := r.push("", true); out != "I can't decide yet." || refused {
		t.Fatalf("a tool call must release the held text, got %q refused=%v", out, refused)
	}
}

func refusalTranslator(t *testing.T) *replyTranslator {
	t.Helper()
	registry, err := newToolRegistry([]chat.Tool{{Name: "read_file", Schema: json.RawMessage(`{"type":"object"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	tr := newReplyTranslator("smart", "", registry, nil, nil)
	tr.refusal = &refusalCheck{}
	return tr
}

// The translator fails a refusal that sent the client nothing, and passes
// one on once reasoning went out.
func TestReplyTranslatorFailsOnlyAnUnseenRefusal(t *testing.T) {
	ingestAll := func(tr *replyTranslator, frames []inbound) (string, error) {
		var text string
		for _, frame := range frames {
			events, _, err := tr.ingest(frame)
			if err != nil {
				return text, err
			}
			for _, event := range events {
				text += event.Text
			}
		}
		return text, nil
	}
	frames := []inbound{
		{kind: "text_delta", payload: map[string]any{"delta": refusalReply[:30]}},
		{kind: "text_delta", payload: map[string]any{"delta": refusalReply[30:]}},
		{kind: "message_complete", payload: map[string]any{"text": refusalReply}},
	}
	tr := refusalTranslator(t)
	text, err := ingestAll(tr, frames)
	var upstream *UpstreamError
	if text != "" || !errors.As(err, &upstream) || upstream.Code != "soft_refusal" || !upstream.Retryable || !tr.refusal.failed {
		t.Fatalf("an unseen refusal must fail retryably: text=%q err=%v", text, err)
	}
	tr = refusalTranslator(t)
	text, err = ingestAll(tr, append([]inbound{{kind: "thinking_delta", payload: map[string]any{"delta": "The tools are gone."}}}, frames...))
	if err != nil || text != "The tools are gone."+refusalReply || tr.refusal.failed || tr.refusal.pattern == "" {
		t.Fatalf("a refusal after reasoning must pass on: text=%q err=%v", text, err)
	}
}

// A turn allowed to retry a refusal fails it with a diagnostic naming the
// pattern and closes its session; without the option the reply passes on.
func TestConversationFailsSoftRefusalWhenAllowed(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": refusalReply}})
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": refusalReply}})
	}
	tools := []chat.Tool{{Name: "read_file", Schema: json.RawMessage(`{"type":"object"}`)}}
	for _, retry := range []bool{true, false} {
		req := toolTurn([]chat.Message{userText("read a.go")}, tools)
		req.RetryRefusal = retry
		events, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), req)
		if err != nil {
			t.Fatalf("turn failed: %v", err)
		}
		var text string
		var failure, diag *StreamEvent
		for _, event := range collectEvents(t, events) {
			switch event.Kind {
			case "text_delta":
				text += event.Text
			case "error":
				failure = &event
			case "diagnostic":
				if event.Diag.Event == "soft_refusal" {
					diag = &event
				}
			}
		}
		if !retry {
			if failure != nil || text != refusalReply || diag != nil {
				t.Fatalf("without the option the reply passes on: text=%q failure=%+v", text, failure)
			}
			continue
		}
		if text != "" || failure == nil || failure.ErrorCode != "soft_refusal" || !failure.Retryable {
			t.Fatalf("a refusal must fail retryably and send nothing: text=%q failure=%+v", text, failure)
		}
		if diag == nil || diag.Diag.Detail["retried"] != true || diag.Diag.Detail["pattern"] == "" {
			t.Fatalf("the refusal must be recorded with its pattern: %+v", diag)
		}
		if manager.Sessions() != 0 {
			t.Fatalf("the refusing session must not be pooled, %d are", manager.Sessions())
		}
	}
}

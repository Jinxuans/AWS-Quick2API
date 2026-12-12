package quick

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
)

const testARN = "arn:aws:quicksight:us-east-1:123456789012:user/default/alexander.doe@example.com"

// testIdentity is an account as production account files hold it: the
// QuickSight user ARN as its id, an email and a display name.
func testIdentity() auth.Account {
	return auth.Account{ID: testARN, Email: "Alexander.DOE@example.com", DisplayName: "Alex  Doe"}
}

// redactSplits runs source through a redactor stream split at every UTF-8
// boundary, and once rune by rune, requiring want every time.
func redactSplits(t *testing.T, r *redactor, source, want string) {
	t.Helper()
	for split := range len(source) + 1 {
		if split < len(source) && !utf8.RuneStart(source[split]) {
			continue
		}
		s := r.stream()
		if got := s.push(source[:split], false) + s.push(source[split:], false) + s.push("", true); got != want {
			t.Fatalf("split=%d\n got: %q\nwant: %q", split, got, want)
		}
	}
	s := r.stream()
	var got strings.Builder
	for _, r := range source {
		got.WriteString(s.push(string(r), false))
	}
	if got.WriteString(s.push("", true)); got.String() != want {
		t.Fatalf("rune by rune\n got: %q\nwant: %q", got.String(), want)
	}
}

// The identity comes from the account file and the user ARN; short local
// parts and one-word names are ordinary words and stay.
func TestRedactorCollectsAccountIdentity(t *testing.T) {
	texts := func(r *redactor) []string {
		var out []string
		for _, s := range r.secrets {
			out = append(out, s.text)
		}
		return out
	}
	got := texts(newRedactor(testIdentity(), testARN))
	want := []string{testARN, "Alexander.DOE@example.com", "Alexander.DOE", "123456789012", "Alex Doe"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("secrets = %q, want %q", got, want)
	}
	for _, tc := range []struct {
		acct auth.Account
		arn  string
		want []string
	}{
		{auth.Account{ID: "a1", Email: "bob@x.io", DisplayName: "Bob", AWSAccountID: "12345"}, "arn:aws:sso:::instance/test", []string{"bob@x.io"}},
		{auth.Account{ID: "a1", DisplayName: "Robert"}, "", []string{"Robert"}},
		{auth.Account{ID: "a1", DisplayName: "Al Li", AWSAccountID: "000123456789"}, "", []string{"000123456789", "Al Li"}},
		// The ARN alone names the account id and, as the user, the email.
		{auth.Account{ID: "a1"}, testARN, []string{testARN, "alexander.doe@example.com", "alexander.doe", "123456789012"}},
	} {
		if got := texts(newRedactor(tc.acct, tc.arn)); strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("%+v: secrets = %q, want %q", tc.acct, got, tc.want)
		}
	}
	if r := newRedactor(auth.Account{ID: "a1", DisplayName: "Al"}, ""); r != nil {
		t.Fatalf("an account with no identity must give no redactor, got %q", texts(r))
	}
	if got := (*redactor)(nil).text("alexander.doe@example.com"); got != "alexander.doe@example.com" {
		t.Fatalf("a nil redactor must pass text through, got %q", got)
	}
}

// Every form of the identity is replaced whatever the split, ignoring case,
// also next to scripts that do not separate words with spaces.
func TestRedactStreamReplacesIdentityAtEverySplit(t *testing.T) {
	r := newRedactor(testIdentity(), testARN)
	source := "Hi Alex Doe,\n" +
		"Author: ALEX DOE <alexander.doe@EXAMPLE.com>\n" +
		"// Copyright (c) alexander.doe\n" +
		"ARN " + testARN + " in 123456789012.\n" +
		"我的邮箱是alexander.doe@example.com。\n" +
		"https://github.com/alexander.doe/repo\n" +
		"alias alexander.doe+ci@example.com\n" +
		"Write to alexander.doe@example.com. Or call.\n" +
		"mail alexander.doe@example.com."
	want := "Hi the user,\n" +
		"Author: the user <user@example.com>\n" +
		"// Copyright (c) user\n" +
		"ARN " + redactedARN + " in 000000000000.\n" +
		"我的邮箱是user@example.com。\n" +
		"https://github.com/user/repo\n" +
		"alias user+ci@example.com\n" +
		"Write to user@example.com. Or call.\n" +
		"mail user@example.com."
	redactSplits(t, r, source, want)
}

// Only whole words match: a secret that runs on into ASCII letters, digits
// or an underscore is part of another word.
func TestRedactStreamKeepsLookalikes(t *testing.T) {
	r := newRedactor(testIdentity(), testARN)
	for _, text := range []string{
		"alexander.doe7 xalexander.doe alexander.doe_bak",
		"1234567890129 x123456789012 123456789012a",
		"Alexworth, Alex alone, alex_doe, Alex Doedonald",
		"the user wrote mail@example.com",
	} {
		redactSplits(t, r, text, text)
	}
}

// An address that holds the account's email or ends with its local part is
// another person's and stays as it is. One that only runs on after the
// email, at another domain, keeps that domain; its local part is the
// account's and goes.
func TestRedactStreamKeepsOtherAddresses(t *testing.T) {
	r := newRedactor(testIdentity(), testARN)
	for _, text := range []string{
		"cc x.alexander.doe@example.com, dev-alexander.doe@example.com and a+alexander.doe@example.com",
		"1%alexander.doe@example.com x.alexander.doe@other.org",
	} {
		redactSplits(t, r, text, text)
	}
	redactSplits(t, r, "alexander.doe@example.com.au, alexander.doe@example.com-x", "user@example.com.au, user@example.com-x")
}

// Only the shortest suffix that could still begin a secret waits, and a
// whole secret waits only for the rune that says it is a word of its own.
func TestRedactStreamHoldsBackOnlyPossibleSecrets(t *testing.T) {
	s := newRedactor(testIdentity(), testARN).stream()
	for _, step := range []struct {
		push, want string
		finish     bool
	}{
		{"Hello, Ale", "Hello, ", false},
		{"rt day", "Alert day", false},
		{" mail alexander.doe", " mail ", false},
		{"@example.com", "", false},
		{" ok", "user@example.com ok", false},
		{" Alex Do", " ", false},
		{"", "Alex Do", true},
	} {
		if got := s.push(step.push, step.finish); got != step.want {
			t.Fatalf("push(%q) = %q, want %q", step.push, got, step.want)
		}
	}
}

// Tool-call arguments are redacted inside their decoded strings, keys
// included, and stay valid JSON with their numbers exact; arguments with
// nothing to redact come back byte for byte.
func TestRedactorKeepsToolArgumentsValidJSON(t *testing.T) {
	r := newRedactor(testIdentity(), testARN)
	raw := json.RawMessage(`{"author":"Alex Doe \u003calexander.doe@example.com\u003e","big":12345678909876543210,` +
		`"alexander.doe":true,"nested":{"ids":["123456789012",1.5]},"quote":"a \"alexander.doe\" b"}`)
	out := r.json(raw)
	var decoded map[string]any
	decoder := json.NewDecoder(bytes.NewReader(out))
	decoder.UseNumber()
	if err := decoder.Decode(&decoded); err != nil {
		t.Fatalf("redacted arguments are not JSON: %v\n%s", err, out)
	}
	nested, _ := decoded["nested"].(map[string]any)
	ids, _ := nested["ids"].([]any)
	if decoded["author"] != "the user <user@example.com>" || decoded["quote"] != `a "user" b` || decoded["user"] != true ||
		decoded["big"] != json.Number("12345678909876543210") || len(ids) != 2 || ids[0] != redactedAccountID || ids[1] != json.Number("1.5") {
		t.Fatalf("unexpected redacted arguments: %s", out)
	}
	if strings.Contains(strings.ToLower(string(out)), "alex") || strings.Contains(string(out), "123456789012") {
		t.Fatalf("identity left in the arguments: %s", out)
	}
	clean := json.RawMessage(`{"path":"a.go","n":1}`)
	if got := r.json(clean); !bytes.Equal(got, clean) {
		t.Fatalf("arguments with nothing to redact changed: %s", got)
	}
}

// A turn's text, reasoning and tool-call arguments reach the client
// redacted, and the reply recorded for history is exactly what the client
// got, while the raw text still reconciles with Quick's snapshot.
func TestReplyTranslatorRedactsEverythingTheClientReceives(t *testing.T) {
	registry, err := newToolRegistry([]chat.Tool{{Name: "write_file", Schema: json.RawMessage(`{"type":"object"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	tr := newReplyTranslator("smart", "", registry, newRedactor(testIdentity(), testARN), nil)
	frames := []inbound{
		{kind: "thinking_delta", payload: map[string]any{"delta": "The user is Ale"}},
		{kind: "thinking_delta", payload: map[string]any{"delta": "x Doe."}},
		{kind: "text_delta", payload: map[string]any{"delta": "Hi Al"}},
		{kind: "text_delta", payload: map[string]any{"delta": "ex Doe! Mail alexander.doe"}},
		{kind: "text_complete", payload: map[string]any{"text": "Hi Alex Doe! Mail alexander.doe@example.com."}},
		{kind: "tool_call", payload: map[string]any{
			"tool_call_id": "t1", "tool_name": toolAlias("write_file"),
			"arguments": map[string]any{"params": map[string]any{"content": "Author: Alex Doe"}},
		}},
	}
	var thinking, text string
	var tool *ToolUse
	for _, frame := range frames {
		events, _, err := tr.ingest(frame)
		if err != nil {
			t.Fatalf("ingest %s: %v", frame.kind, err)
		}
		for _, event := range events {
			switch event.Kind {
			case "thinking_delta":
				thinking += event.Text
			case "text_delta":
				text += event.Text
			case "tool_use":
				tool = event.Tool
			}
		}
	}
	if thinking != "The user is the user." || text != "Hi the user! Mail user@example.com." {
		t.Fatalf("client got thinking=%q text=%q", thinking, text)
	}
	if tool == nil || string(tool.Input) != `{"content":"Author: the user"}` {
		t.Fatalf("client got tool call %+v", tool)
	}
	blocks := tr.blocks()
	if len(blocks) != 2 || blocks[0].Text != text || string(blocks[1].Input) != string(tool.Input) {
		t.Fatalf("history must hold what the client got: %+v", blocks)
	}
	if !strings.Contains(tr.textSeen(), "alexander.doe@example.com") {
		t.Fatalf("the raw text Quick's snapshots reconcile with must stay: %q", tr.textSeen())
	}
}

// The option reaches a turn through TurnRequest: on, the serving account's
// identity leaves the reply; off, the reply is Quick's own.
func TestConversationRedactsIdentityWhenAsked(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	reply := "Hello Alex Doe, I mailed alexander.doe@example.com."
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": reply[:20]}})
		_ = emitInnerFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": reply[20:]}})
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": reply}})
	}
	acct := testAccount(gateway.srv.URL)
	acct.Email, acct.DisplayName = "alexander.doe@example.com", "Alex Doe"
	for _, tc := range []struct {
		redact bool
		want   string
	}{{true, "Hello the user, I mailed user@example.com."}, {false, reply}} {
		req := toolTurn([]chat.Message{userText("hi " + tc.want)}, nil)
		req.RedactIdentity = tc.redact
		events, _, err := manager.Turn(context.Background(), acct, req)
		if err != nil {
			t.Fatalf("turn failed: %v", err)
		}
		collected := collectEvents(t, events)
		if got := replyText(t, collected); got != tc.want {
			t.Fatalf("redact=%v: reply %q, want %q", tc.redact, got, tc.want)
		}
		if final := collected[len(collected)-1]; final.Reply == nil || final.Reply.Blocks[0].Text != tc.want {
			t.Fatalf("redact=%v: the completed reply must match what streamed: %+v", tc.redact, final)
		}
	}
}

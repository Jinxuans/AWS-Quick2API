package quick

import (
	"context"
	"strings"
	"testing"

	"quick2api/internal/chat"
	"quick2api/internal/prompts"
)

// stagedRequest is a turn whose system prompt needs several frames.
func stagedRequest(messages ...chat.Message) TurnRequest {
	req := toolTurn(messages, nil)
	req.System = strings.Repeat("Reference note line for the staging test.\n", 4000)
	return req
}

// stagedTurnRun runs req on a fresh manager with staging import and
// experiment_percent as given and returns the route, the number of parts the
// turn reported, the user_message frames Quick got and the events it imported.
func stagedTurnRun(t *testing.T, stagingImport bool, experimentPercent int, req TurnRequest) (Route, int, []map[string]any, []map[string]any) {
	t.Helper()
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	manager.SetStagingImport(stagingImport)
	manager.SetExperimentPercent(experimentPercent)
	gateway.onUserMessage = replyOK
	events, route, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), req)
	if err != nil {
		t.Fatalf("turn failed: %v", err)
	}
	parts := 0
	for _, event := range collectEvents(t, events) {
		switch event.Kind {
		case "sent":
			parts = event.Frames
		case "error":
			t.Fatalf("turn failed: %s", event.ErrorMsg)
		}
	}
	gateway.mu.Lock()
	defer gateway.mu.Unlock()
	var imported []map[string]any
	for _, invoke := range gateway.imports {
		body, _ := invoke["body"].(map[string]any)
		batch, _ := body["events"].([]any)
		for _, raw := range batch {
			if event, ok := raw.(map[string]any); ok {
				imported = append(imported, event)
			}
		}
	}
	return route, parts, append([]map[string]any(nil), gateway.userMessages...), imported
}

// eventText is the text an imported message event carries.
func eventText(event map[string]any) string {
	data, _ := event["data"].(map[string]any)
	if text, ok := data["content"].(string); ok {
		return text
	}
	text, _ := data["full_content"].(string)
	return text
}

// With staging_mode import, a fresh session's message that needs several
// frames imports its earlier parts after the history, each answered with an
// OK, and Quick gets one user message: the last part, which carries the
// turn's own system prompt instead of the staging directive.
func TestStagingImportSendsOnlyTheLastPart(t *testing.T) {
	for name, history := range map[string][]chat.Message{
		"new":    nil,
		"import": {userText("first"), assistantText("answer")},
	} {
		t.Run(name, func(t *testing.T) {
			route, parts, sent, imported := stagedTurnRun(t, true, 100, stagedRequest(append(history, userText("hi"))...))
			if route.Path != name || route.Staging != "import" || parts < 2 || len(sent) != 1 {
				t.Fatalf("route %+v, %d parts, %d user messages: want one user message after the imported parts", route, parts, len(sent))
			}
			final, _ := sent[0]["text"].(string)
			if !strings.HasPrefix(final, prompts.FinalPartHeader(parts, parts)) || !strings.HasSuffix(final, "hi") ||
				sent[0]["custom_prompt"] == prompts.StagingDirective {
				t.Fatalf("the user message must be the last part with the turn's prompt: %q, custom_prompt %v", truncate(final, 120), truncate(sent[0]["custom_prompt"].(string), 80))
			}
			var messages []string
			for _, event := range imported {
				switch event["type"] {
				case "message_user", "message_assistant_complete":
					messages = append(messages, eventText(event))
				}
			}
			want := len(history) + 2*(parts-1)
			if len(messages) != want {
				t.Fatalf("imported %d messages, want %d: %q", len(messages), want, messages)
			}
			for i, message := range messages[:len(history)] {
				if message != history[i].Text() {
					t.Fatalf("imported message %d = %q, want the history's %q", i, message, history[i].Text())
				}
			}
			for part, i := 1, len(history); i < len(messages); part, i = part+1, i+2 {
				if !strings.HasPrefix(messages[i], prompts.StagedPartHeader(part, parts, prompts.PartLabel("reference"))) || messages[i+1] != prompts.StagedPartAck {
					t.Fatalf("part %d imported as %q then %q", part, truncate(messages[i], 80), messages[i+1])
				}
			}
		})
	}
}

// A staged message keeps frames in import mode when it carries an
// attachment, which history import cannot carry, and in frames mode (the
// default) every part is a user message as before.
func TestStagingImportKeepsFramesForAttachments(t *testing.T) {
	withImage := stagedRequest(userText("hi"))
	withImage.Images = []chat.Image{{Name: "ok.png", MimeType: "image/png", Data: testPNG(t)}}
	for name, c := range map[string]struct {
		on  bool
		req TurnRequest
	}{
		"attachment": {true, withImage},
		"frames":     {false, stagedRequest(userText("hi"))},
	} {
		t.Run(name, func(t *testing.T) {
			route, parts, sent, _ := stagedTurnRun(t, c.on, 100, c.req)
			if route.Staging != "" || parts < 2 || len(sent) != parts || sent[0]["custom_prompt"] != prompts.StagingDirective {
				t.Fatalf("route %+v, %d parts, %d user messages: every part must be a user message", route, parts, len(sent))
			}
		})
	}
}

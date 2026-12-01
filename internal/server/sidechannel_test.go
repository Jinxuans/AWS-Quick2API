package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
)

// omp's composer-prediction turn, as it sends it after an assistant reply.
const predictionTurn = "<system-reminder>\\nEphemeral side-channel turn; reuses current conversation context.\\n" +
	"Tool catalog attached only to keep prompt cache warm; tools NOT available this turn.\\n</system-reminder>\\n" +
	"<composer-prediction>\\nPredict the user's next message in this conversation.\\n" +
	"- No confident guess: reply exactly NO_PREDICTION\\n</composer-prediction>"

// A composer prediction is answered without Quick, in every protocol, so the
// conversation's pooled session stays usable: the user's real next turn
// reuses it instead of importing the whole history again.
func TestComposerPredictionLeavesSessionUntouched(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "Answer.") }
	dials := func() int {
		stub.mu.Lock()
		defer stub.mu.Unlock()
		return stub.dials
	}

	const first = `{"role":"user","content":"question"}`
	const answered = first + `,{"role":"assistant","content":"Answer."}`
	if r := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[`+first+`]}`); r.Code != http.StatusOK {
		t.Fatalf("first turn failed: %d %s", r.Code, r.Body.String())
	}

	for _, tc := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[` + answered + `,{"role":"user","content":"` + predictionTurn + `"}]}`},
		{"/v1/chat/completions", `{"model":"quick-opus-5.5","stream":true,"messages":[` + answered + `,{"role":"user","content":"` + predictionTurn + `"}]}`},
		{"/v1/messages", `{"model":"quick-opus-5.5","max_tokens":64,"messages":[` + answered + `,{"role":"user","content":"` + predictionTurn + `"}]}`},
		{"/v1/responses", `{"model":"quick-opus-5.5","input":[` + answered + `,{"role":"user","content":"` + predictionTurn + `"}]}`},
	} {
		response := postJSONTo(t, srv, tc.path, tc.body)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), noPrediction) {
			t.Fatalf("%s: prediction must answer %s, got %d %s", tc.path, noPrediction, response.Code, response.Body.String())
		}
	}
	if got := dials(); got != 1 {
		t.Fatalf("predictions must not reach Quick: %d dials", got)
	}

	next := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[`+answered+`,{"role":"user","content":"follow-up"}]}`)
	var body struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if next.Code != http.StatusOK || json.Unmarshal(next.Body.Bytes(), &body) != nil || len(body.Choices) == 0 || body.Choices[0].Message.Content != "Answer." {
		t.Fatalf("the real next turn failed: %d %s", next.Code, next.Body.String())
	}
	if got := dials(); got != 1 {
		t.Fatalf("the real next turn must reuse the pooled session, got %d dials", got)
	}
}

// A prediction answered here reports a small non-zero usage in every protocol
// and stream mode. With none, a gateway in front (new-api) tokenizes the whole
// conversation itself and bills its full history for a reply that cost nothing.
func TestComposerPredictionReportsSmallUsage(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	const msgs = `[{"role":"user","content":"question"},{"role":"assistant","content":"Answer."},{"role":"user","content":"` + predictionTurn + `"}]`

	for _, tc := range []struct {
		name, path, body string
		// usage finds the reported usage in the response body.
		usage func(t *testing.T, body string) map[string]any
	}{
		{"chat json", "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":` + msgs + `}`, jsonField("usage")},
		{"chat stream", "/v1/chat/completions", `{"model":"quick-opus-5.5","stream":true,"stream_options":{"include_usage":true},"messages":` + msgs + `}`, lastFrameField("usage")},
		{"messages json", "/v1/messages", `{"model":"quick-opus-5.5","max_tokens":64,"messages":` + msgs + `}`, jsonField("usage")},
		{"messages stream", "/v1/messages", `{"model":"quick-opus-5.5","max_tokens":64,"stream":true,"messages":` + msgs + `}`, lastFrameField("usage")},
		{"responses json", "/v1/responses", `{"model":"quick-opus-5.5","input":` + msgs + `}`, jsonField("usage")},
		{"responses stream", "/v1/responses", `{"model":"quick-opus-5.5","stream":true,"input":` + msgs + `}`, lastFrameField("response", "usage")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := postJSONTo(t, srv, tc.path, tc.body)
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), noPrediction) {
				t.Fatalf("prediction failed: %d %s", response.Code, response.Body.String())
			}
			usage := tc.usage(t, response.Body.String())
			var in, out float64
			for _, k := range []string{"prompt_tokens", "input_tokens"} {
				if v, ok := usage[k].(float64); ok {
					in = v
				}
			}
			for _, k := range []string{"completion_tokens", "output_tokens"} {
				if v, ok := usage[k].(float64); ok {
					out = v
				}
			}
			if in < 1 || out < 1 || in+out > 10 {
				t.Fatalf("usage must be small and non-zero, got %v", usage)
			}
		})
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.dials != 0 {
		t.Fatalf("predictions must not reach Quick: %d dials", stub.dials)
	}
}

// jsonField reads path from a JSON response body.
func jsonField(path ...string) func(*testing.T, string) map[string]any {
	return func(t *testing.T, body string) map[string]any {
		t.Helper()
		var v any
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			t.Fatalf("bad JSON %q: %v", body, err)
		}
		return dig(t, v, path)
	}
}

// lastFrameField reads path from the last stream frame that has it.
func lastFrameField(path ...string) func(*testing.T, string) map[string]any {
	return func(t *testing.T, body string) map[string]any {
		t.Helper()
		var found map[string]any
		for _, frame := range namedFrames(body) {
			if m := digOK(frame.data, path); m != nil {
				found = m
			}
		}
		if found == nil {
			t.Fatalf("no frame has %v in %s", path, body)
		}
		return found
	}
}

func dig(t *testing.T, v any, path []string) map[string]any {
	t.Helper()
	m := digOK(v, path)
	if m == nil {
		t.Fatalf("no %v in %v", path, v)
	}
	return m
}

func digOK(v any, path []string) map[string]any {
	for _, k := range path {
		m, _ := v.(map[string]any)
		if m == nil {
			return nil
		}
		v = m[k]
	}
	m, _ := v.(map[string]any)
	return m
}

// Ordinary user text that merely mentions the markers is not a prediction.
func TestComposerPredictionNeedsTheSideChannelPreamble(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "Real reply.") }
	quoted := "why does my log show <composer-prediction> and Ephemeral side-channel turn?"
	r := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"`+quoted+`"}]}`)
	if r.Code != http.StatusOK || !strings.Contains(r.Body.String(), "Real reply.") {
		t.Fatalf("a user question about the markers must go to Quick: %d %s", r.Code, r.Body.String())
	}
}

// Recap requests are recognized only in the exact shapes the clients send.
func TestSessionRecapDetection(t *testing.T) {
	request := func(text string) chat.Request {
		return chat.Request{Messages: []chat.Message{
			{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "fix the bug"}}},
			{Role: "assistant", Blocks: []chat.Block{{Type: "text", Text: "fixed"}}},
			{Role: "user", Blocks: []chat.Block{{Type: "text", Text: text}}},
		}}
	}
	ompRecap := "<system-reminder>\nEphemeral side-channel turn; reuses current conversation context.\n</system-reminder>\n" +
		"<recap>\nUser stepped away; returning. Recap: <40 words, 1–2 plain sentences, no markdown.\n</recap>"
	awaySummary := "The user stepped away and is coming back. Recap in under 40 words, 1-2 plain sentences, no markdown. " +
		"Lead with the overall goal and current task, then the one next action."
	for _, tc := range []struct {
		name, text string
		want       bool
	}{
		{"omp recap", ompRecap, true},
		{"Claude Code away summary", awaySummary, true},
		{"away summary after a client reminder", "<system-reminder>\nToday is Monday.\n</system-reminder>\n" + awaySummary, true},
		{"recap block without the side-channel preamble", "<recap>\nsummarize\n</recap>", false},
		{"user asking about the markers", "why does my log show <recap> and Ephemeral side-channel turn?", false},
		{"user quoting the away summary", "what does this mean: " + awaySummary, false},
	} {
		if got := sessionRecap(request(tc.text)); got != tc.want {
			t.Errorf("%s: sessionRecap = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Claude Code's prompt-suggestion request ("[SUGGESTION MODE: ...]", sent with
// the conversation's own system prompt and tools) is answered without Quick in
// every protocol. Sent upstream, a model that stays silent, as the prompt
// allows, fails the whole request with an empty reply and closes the
// conversation's pooled session, so the user's real next turn imports the
// history again. The reply is empty: the client reads that as no suggestion.
func TestSuggestionModeLeavesSessionUntouched(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "Answer.") }
	dials := func() int {
		stub.mu.Lock()
		defer stub.mu.Unlock()
		return stub.dials
	}

	const first = `{"role":"user","content":"question"}`
	const answered = first + `,{"role":"assistant","content":"Answer."}`
	const suggestion = `<system-reminder>\nreminder\n</system-reminder>\n[SUGGESTION MODE: Suggest what the user might naturally type next into Claude Code.]\nReply with ONLY the suggestion.`
	if r := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[`+first+`]}`); r.Code != http.StatusOK {
		t.Fatalf("first turn failed: %d %s", r.Code, r.Body.String())
	}

	for _, tc := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[` + answered + `,{"role":"user","content":"` + suggestion + `"}]}`},
		{"/v1/chat/completions", `{"model":"quick-opus-5.5","stream":true,"messages":[` + answered + `,{"role":"user","content":"` + suggestion + `"}]}`},
		{"/v1/messages", `{"model":"quick-opus-5.5","max_tokens":64,"messages":[` + answered + `,{"role":"user","content":"` + suggestion + `"}]}`},
		{"/v1/messages", `{"model":"quick-opus-5.5","max_tokens":64,"stream":true,"messages":[` + answered + `,{"role":"user","content":"` + suggestion + `"}]}`},
		{"/v1/responses", `{"model":"quick-opus-5.5","input":[` + answered + `,{"role":"user","content":"` + suggestion + `"}]}`},
	} {
		response := postJSONTo(t, srv, tc.path, tc.body)
		if response.Code != http.StatusOK || strings.Contains(response.Body.String(), "Answer.") {
			t.Fatalf("%s: suggestion must be answered locally with no text, got %d %s", tc.path, response.Code, response.Body.String())
		}
	}
	if got := dials(); got != 1 {
		t.Fatalf("suggestions must not reach Quick: %d dials", got)
	}
	next := postAPI(srv, "/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[`+answered+`,{"role":"user","content":"follow-up"}]}`)
	if next.Code != http.StatusOK || dials() != 1 {
		t.Fatalf("the real next turn must reuse the pooled session: %d %s, %d dials", next.Code, next.Body.String(), dials())
	}
}

// Only a request whose last user message opens with the suggestion marker is a
// suggestion request; the marker quoted in an earlier turn or mid-message is
// an ordinary conversation.
func TestSuggestionModeNeedsTheMarkerOpeningTheLastUserMessage(t *testing.T) {
	user := func(text string) chat.Message {
		return chat.Message{Role: "user", Blocks: []chat.Block{{Type: "text", Text: text}}}
	}
	for text, want := range map[string]bool{
		"[SUGGESTION MODE: next]": true,
		"[suggestion mode: next]": true,
		"<system-reminder>x</system-reminder>\n[SUGGESTION MODE: next]": true,
		"explain the [SUGGESTION MODE: x] feature":                      false,
		"SUGGESTION MODE": false,
		"":                false,
	} {
		if got := suggestionMode(chat.Request{Messages: []chat.Message{user(text)}}); got != want {
			t.Errorf("suggestionMode(%q) = %v, want %v", text, got, want)
		}
	}
	earlier := chat.Request{Messages: []chat.Message{user("[SUGGESTION MODE: x]"), {Role: "assistant"}, user("hello")}}
	if suggestionMode(earlier) {
		t.Error("a marker in an earlier turn is not a suggestion request")
	}
}

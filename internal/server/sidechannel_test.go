package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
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

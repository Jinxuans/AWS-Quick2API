package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// Every CJK rune is a token of its own, punctuation and full-width forms
// included; the other runes go about four bytes a token. A delta is cut where
// the next rune would take the estimate past the limit, across deltas too.
func TestReplyCapCountsEveryCJKRuneAsAToken(t *testing.T) {
	for _, c := range []struct {
		limit  int
		deltas []string
		want   string
		cut    bool
	}{
		{2, []string{"1, 2, 3, 4, "}, "1, 2, 3,", true},
		{3, []string{"你好吗？我很好"}, "你好吗", true},
		{2, []string{"OK 你好"}, "OK 你", true},
		{3, []string{"你好", "吗呢"}, "你好吗", true},
		{5, []string{"你好", "吗"}, "你好吗", false},
	} {
		limit := newReplyCap(c.limit)
		got, cut := "", false
		for _, delta := range c.deltas {
			part, capped := limit.take(delta)
			got += part
			if capped {
				cut = true
				break
			}
		}
		if got != c.want || cut != c.cut {
			t.Errorf("limit %d over %q: took %q (cut %v), want %q (cut %v)", c.limit, c.deltas, got, cut, c.want, c.cut)
		}
	}
	if text, cut := newReplyCap(0).take("no limit set"); text != "no limit set" || cut {
		t.Fatalf("a request without a limit was cut: %q", text)
	}
}

// cappedServer serves requests whose replies stream the deltas, with
// enforce_max_tokens as given. A reply that does not finish stays open until
// the gateway stops it, or the request times out a few seconds later.
func cappedServer(t *testing.T, enforce, finish bool, deltas ...string) (*gatewayStub, *Server) {
	t.Helper()
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	srv.conf().EnforceMaxTokens = enforce
	srv.conf().RequestTimeoutSec = 5
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		for _, delta := range deltas {
			_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": delta}})
		}
		if finish {
			complete(ws, strings.Join(deltas, ""))
		}
	}
	return stub, srv
}

// replyEnd is a reply's text, how its protocol says it ended (Responses as
// status:reason) and its output tokens (-1 in a stream).
func replyEnd(t *testing.T, path string, stream bool, body string) (text, finish string, output float64) {
	t.Helper()
	output = -1
	responsesEnd := func(response map[string]any) string {
		status, _ := response["status"].(string)
		if details, ok := response["incomplete_details"].(map[string]any); ok {
			reason, _ := details["reason"].(string)
			return status + ":" + reason
		}
		return status
	}
	if !stream {
		var out map[string]any
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatalf("%v: %s", err, body)
		}
		usage, _ := out["usage"].(map[string]any)
		switch path {
		case "/v1/chat/completions":
			choice, _ := out["choices"].([]any)[0].(map[string]any)
			message, _ := choice["message"].(map[string]any)
			text, _ = message["content"].(string)
			finish, _ = choice["finish_reason"].(string)
			output, _ = usage["completion_tokens"].(float64)
		case "/v1/messages":
			for _, block := range out["content"].([]any) {
				if b, _ := block.(map[string]any); b["type"] == "text" {
					text += b["text"].(string)
				}
			}
			finish, _ = out["stop_reason"].(string)
			output, _ = usage["output_tokens"].(float64)
		default:
			for _, item := range out["output"].([]any) {
				if it, _ := item.(map[string]any); it["type"] == "message" {
					for _, part := range it["content"].([]any) {
						if p, _ := part.(map[string]any); p["type"] == "output_text" {
							text += p["text"].(string)
						}
					}
				}
			}
			finish = responsesEnd(out)
			output, _ = usage["output_tokens"].(float64)
		}
		return text, finish, output
	}
	for _, frame := range namedFrames(body) {
		switch path {
		case "/v1/chat/completions":
			choices, _ := frame.data["choices"].([]any)
			if len(choices) == 0 {
				continue
			}
			choice, _ := choices[0].(map[string]any)
			if delta, _ := choice["delta"].(map[string]any); delta != nil {
				if s, ok := delta["content"].(string); ok {
					text += s
				}
			}
			if f, ok := choice["finish_reason"].(string); ok {
				finish = f
			}
		case "/v1/messages":
			delta, _ := frame.data["delta"].(map[string]any)
			switch frame.data["type"] {
			case "content_block_delta":
				if s, ok := delta["text"].(string); ok {
					text += s
				}
			case "message_delta":
				finish, _ = delta["stop_reason"].(string)
			}
		default:
			switch frame.data["type"] {
			case "response.output_text.delta":
				text += frame.data["delta"].(string)
			case "response.completed", "response.incomplete":
				finish = responsesEnd(frame.data["response"].(map[string]any))
			}
		}
	}
	return text, finish, output
}

// waitStopped waits for the stop_generation that ends a cut reply.
func waitStopped(t *testing.T, stub *gatewayStub) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		stub.mu.Lock()
		stops := stub.stops
		stub.mu.Unlock()
		if stops > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("Quick was never asked to stop the cut reply")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// With enforce_max_tokens, every protocol cuts a reply where its text reaches
// the request's limit, asks Quick to stop as for a stop sequence, says the
// limit ended it, and reports what Quick reported plus the estimate of the cut
// call's output (here 12 bytes received, 3 tokens).
func TestMaxTokensCutsTheReplyInEveryProtocol(t *testing.T) {
	count := `"messages":[{"role":"user","content":"count"}]`
	for _, c := range []struct {
		name, path, body string
		stream           bool
		finish           string
	}{
		{"chat", "/v1/chat/completions", `{"model":"quick-fast","max_tokens":2,` + count + `}`, false, "length"},
		{"chat stream", "/v1/chat/completions", `{"model":"quick-fast","max_completion_tokens":2,"stream":true,` + count + `}`, true, "length"},
		{"messages", "/v1/messages", `{"model":"quick-fast","max_tokens":2,` + count + `}`, false, "max_tokens"},
		{"messages stream", "/v1/messages", `{"model":"quick-fast","max_tokens":2,"stream":true,` + count + `}`, true, "max_tokens"},
		{"responses", "/v1/responses", `{"model":"quick-fast","max_output_tokens":2,"input":"count"}`, false, "incomplete:max_output_tokens"},
		{"responses stream", "/v1/responses", `{"model":"quick-fast","max_output_tokens":2,"stream":true,"input":"count"}`, true, "incomplete:max_output_tokens"},
	} {
		t.Run(c.name, func(t *testing.T) {
			stub, srv := cappedServer(t, true, false, "1, 2, 3, 4, ", "5, 6, 7, 8, 9")
			response := postJSONTo(t, srv, c.path, c.body)
			if response.Code != http.StatusOK {
				t.Fatalf("%d %s", response.Code, response.Body.String())
			}
			text, finish, output := replyEnd(t, c.path, c.stream, response.Body.String())
			if text != "1, 2, 3," || finish != c.finish || !c.stream && output != float64(estimateOutputTokens(12)) {
				t.Fatalf("text %q, finish %q, output %v: want the text cut at 2 tokens, %q and 3 output tokens", text, finish, output, c.finish)
			}
			waitStopped(t, stub)
		})
	}
}

// A reply is cut only when enforce_max_tokens is on and the request set a
// limit; CJK text is cut at a token per rune.
func TestMaxTokensCutsOnlyWhenAskedTo(t *testing.T) {
	for _, c := range []struct {
		name, body string
		enforce    bool
		deltas     []string
		text       string
		finish     string
	}{
		{"off", `"max_tokens":2,`, false, []string{"1, 2, 3, 4, ", "5"}, "1, 2, 3, 4, 5", "stop"},
		{"no limit", ``, true, []string{"1, 2, 3, 4, ", "5"}, "1, 2, 3, 4, 5", "stop"},
		{"cjk", `"max_tokens":3,`, true, []string{"你好吗？", "我很好"}, "你好吗", "length"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, srv := cappedServer(t, c.enforce, true, c.deltas...)
			response := postJSONTo(t, srv, "/v1/chat/completions", `{"model":"quick-fast",`+c.body+`"messages":[{"role":"user","content":"hi"}]}`)
			if text, finish, _ := replyEnd(t, "/v1/chat/completions", false, response.Body.String()); text != c.text || finish != c.finish {
				t.Fatalf("text %q, finish %q: want %q, %q", text, finish, c.text, c.finish)
			}
		})
	}
}

// A tool call is never cut: it arrives whole and ends the reply, so one whose
// arguments go far past the limit still reaches the client intact, the reply
// ends with the call, and Quick is not stopped.
func TestMaxTokensNeverCutsAToolCall(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	srv.conf().EnforceMaxTokens = true
	path := strings.Repeat("a", 400)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		stub.mu.Lock()
		alias := stub.toolAlias
		stub.mu.Unlock()
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "Reading."}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "tool_call", "payload": map[string]any{
			"tool_call_id": "call_1", "tool_name": alias,
			"arguments": map[string]any{"params": map[string]any{"path": path}},
		}})
	}
	response := postJSONTo(t, srv, "/v1/chat/completions", `{"model":"quick-fast","max_tokens":4,
		"messages":[{"role":"user","content":"read it"}],
		"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]}`)
	var body struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					Function struct {
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || len(body.Choices) != 1 {
		t.Fatalf("%v: %s", err, response.Body.String())
	}
	choice := body.Choices[0]
	if choice.FinishReason != "tool_calls" || choice.Message.Content != "Reading." || len(choice.Message.ToolCalls) != 1 ||
		choice.Message.ToolCalls[0].Function.Arguments != `{"path":"`+path+`"}` {
		t.Fatalf("the tool call must reach the client whole: %s", response.Body.String())
	}
	time.Sleep(100 * time.Millisecond)
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.stops != 0 {
		t.Fatal("a reply that ended with its tool call was stopped")
	}
}

package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
	"quick2api/internal/quick"
)

func stopSequenceEvents() <-chan quick.StreamEvent {
	events := make(chan quick.StreamEvent, 4)
	events <- quick.StreamEvent{Kind: "text_delta", Text: "1, 2, 3, 4, "}
	events <- quick.StreamEvent{Kind: "text_delta", Text: "5, 6"}
	close(events)
	return events
}

// A reply that ends on a stop sequence names it in stop_sequence and carries a
// usage estimate: Quick's turn is cancelled before it reports any.
func TestMessagesJSONStopSequenceReportsSequenceAndUsage(t *testing.T) {
	srv := newTestServer(t)
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := httptest.NewRecorder()
	sink := newMessagesJSONSink(w, "msg_1", "quick-fast", false)
	dir := srv.pumpTurn(context.Background(), cancel, "anthropic", "msg_1", auth.Account{ID: "t1"}, chat.Request{}, []string{"5"}, 0, stopSequenceEvents(), false, false, false, false, sink, nil, nil)
	if dir.finish != "stop_sequence" {
		t.Fatalf("finish = %q, want stop_sequence", dir.finish)
	}
	var body struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		StopReason   string  `json:"stop_reason"`
		StopSequence *string `json:"stop_sequence"`
		Usage        struct {
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Content) != 1 || body.Content[0].Text != "1, 2, 3, 4, " {
		t.Fatalf("unexpected content: %s", w.Body.String())
	}
	if body.StopReason != "stop_sequence" || body.StopSequence == nil || *body.StopSequence != "5" {
		t.Fatalf("stop_reason/stop_sequence wrong: %s", w.Body.String())
	}
	if body.Usage.OutputTokens == 0 || dir.usage == nil || dir.usage.OutputTokens != body.Usage.OutputTokens {
		t.Fatalf("a stop-sequence reply must carry an output estimate, got %s (recorded %+v)", w.Body.String(), dir.usage)
	}
}

// A reply cut before Quick reported any usage, at a stop sequence or at the
// request's output limit, bills its prompt too, estimated the way
// count_tokens estimates it, next to the output estimated from the text that
// reached the client: neither half of a cut reply is free, but text the
// gateway cut or held back is not billed.
func TestCutReplyWithoutReportedUsageBillsTheEstimatedPrompt(t *testing.T) {
	request := chat.Request{System: "You count.", Messages: []chat.Message{{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "Count to six, please."}}}}}
	input := estimateRequestTokens(request)
	for _, c := range []struct {
		name      string
		stops     []string
		maxTokens int
		finish    string
		delivered string // the reply text that reached the client before the cut
	}{
		{"stop sequence", []string{"5"}, 0, "stop_sequence", "1, 2, 3, 4, "},
		{"max_tokens", nil, 2, "length", "1, 2, 3,"},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := newTestServer(t)
			_, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := httptest.NewRecorder()
			dir := srv.pumpTurn(context.Background(), cancel, "anthropic", "msg_4", auth.Account{ID: "t1"}, request, c.stops, c.maxTokens, stopSequenceEvents(), false, false, false, false,
				newMessagesJSONSink(w, "msg_4", "quick-fast", false), nil, nil)
			output := estimateOutputTokens(len(c.delivered))
			want := quick.TurnUsage{InputTokens: input, OutputTokens: output, TotalTokens: input + output}
			if dir.finish != c.finish || dir.usage == nil || *dir.usage != want {
				t.Fatalf("usage = %+v (finish %q), want %+v (finish %q)", dir.usage, dir.finish, want, c.finish)
			}
			var body struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				Usage struct {
					InputTokens  int `json:"input_tokens"`
					OutputTokens int `json:"output_tokens"`
				} `json:"usage"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if len(body.Content) != 1 || body.Content[0].Text != c.delivered {
				t.Fatalf("client content = %q, want the delivered prefix %q: %s", body.Content, c.delivered, w.Body.String())
			}
			if body.Usage.InputTokens != input || body.Usage.OutputTokens != output {
				t.Fatalf("the client was told %+v, want input %d and output %d: %s", body.Usage, input, output, w.Body.String())
			}
		})
	}
}

// Quick reported a model call before the one the stop sequence cut short (it
// ran one of its own tools in between): that usage stays, and only the cut
// call's delivered output is estimated, from the text since the last report.
func TestStopSequenceAddsAnEstimateToReportedUsage(t *testing.T) {
	srv := newTestServer(t)
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan quick.StreamEvent, 4)
	events <- quick.StreamEvent{Kind: "text_delta", Text: "Looking. "}
	events <- quick.StreamEvent{Kind: "turn_usage", Usage: &quick.TurnUsage{InputTokens: 2, CacheReadTokens: 100, CacheWriteTokens: 40, OutputTokens: 3, TotalTokens: 145}}
	events <- quick.StreamEvent{Kind: "text_delta", Text: "1, 2, 3, 4, 5, 6"}
	close(events)
	w := httptest.NewRecorder()
	dir := srv.pumpTurn(context.Background(), cancel, "anthropic", "msg_3", auth.Account{ID: "t1"}, chat.Request{}, []string{"5"}, 0, events, false, false, false, false,
		newMessagesJSONSink(w, "msg_3", "quick-fast", false), nil, nil)
	estimate := estimateOutputTokens(len("1, 2, 3, 4, "))
	want := quick.TurnUsage{InputTokens: 2, CacheReadTokens: 100, CacheWriteTokens: 40, OutputTokens: 3 + estimate, TotalTokens: 145 + estimate}
	if dir.finish != "stop_sequence" || dir.usage == nil || *dir.usage != want {
		t.Fatalf("usage = %+v (finish %q), want %+v", dir.usage, dir.finish, want)
	}
}

// Reasoning a protocol sink drops (the client did not ask for thinking) is not
// delivered and is not billed by a cut reply's output estimate; when the sink
// renders it, it is.
func TestCutReplyDoesNotBillDroppedThinking(t *testing.T) {
	request := chat.Request{System: "You count.", Messages: []chat.Message{{Role: "user", Blocks: []chat.Block{{Type: "text", Text: "Count to six, please."}}}}}
	const thinking = "internal reasoning the client did not ask to see"
	const delivered = "1, 2, 3, 4, "
	for _, tc := range []struct {
		name     string
		thinking bool
		want     int
	}{
		{"thinking dropped", false, estimateOutputTokens(len(delivered))},
		{"thinking delivered", true, estimateOutputTokens(len(thinking) + len(delivered))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(t)
			_, cancel := context.WithCancel(context.Background())
			defer cancel()
			events := make(chan quick.StreamEvent, 4)
			events <- quick.StreamEvent{Kind: "thinking_delta", Text: thinking}
			events <- quick.StreamEvent{Kind: "text_delta", Text: delivered}
			events <- quick.StreamEvent{Kind: "text_delta", Text: "5, 6"}
			close(events)
			w := httptest.NewRecorder()
			dir := srv.pumpTurn(context.Background(), cancel, "anthropic", "msg_think", auth.Account{ID: "t1"}, request, []string{"5"}, 0, events, false, false, false, false,
				newMessagesJSONSink(w, "msg_think", "quick-fast", tc.thinking), nil, nil)
			if dir.finish != "stop_sequence" || dir.usage == nil || dir.usage.OutputTokens != tc.want {
				t.Fatalf("usage = %+v (finish %q), want output %d", dir.usage, dir.finish, tc.want)
			}
		})
	}
}

// A reply that did not end on a stop sequence keeps stop_sequence null and the
// usage Quick reported.
func TestMessagesJSONWithoutStopKeepsNullAndReportedUsage(t *testing.T) {
	srv := newTestServer(t)
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan quick.StreamEvent, 3)
	events <- quick.StreamEvent{Kind: "text_delta", Text: "done"}
	events <- quick.StreamEvent{Kind: "turn_usage", Usage: &quick.TurnUsage{InputTokens: 7, OutputTokens: 3}}
	close(events)
	w := httptest.NewRecorder()
	sink := newMessagesJSONSink(w, "msg_2", "quick-fast", false)
	srv.pumpTurn(context.Background(), cancel, "anthropic", "msg_2", auth.Account{ID: "t1"}, chat.Request{}, []string{"5"}, 0, events, false, false, false, false, sink, nil, nil)
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if v, present := body["stop_sequence"]; !present || v != nil {
		t.Fatalf("stop_sequence must be null: %s", w.Body.String())
	}
	usage, _ := body["usage"].(map[string]any)
	if usage["input_tokens"] != float64(7) || usage["output_tokens"] != float64(3) {
		t.Fatalf("reported usage lost: %s", w.Body.String())
	}
}

// Through the real route (which wraps the sink), /v1/messages names the
// matched stop sequence, streamed and not.
func TestMessagesEndpointStopSequenceNamesTheSequence(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "1, 2, 3, 4, "}})
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "5, 6"}})
	}

	plain := postJSONTo(t, srv, "/v1/messages", `{"model":"quick-fast","max_tokens":100,
		"stop_sequences":["5"],"messages":[{"role":"user","content":"count"}]}`)
	var body struct {
		StopReason   string  `json:"stop_reason"`
		StopSequence *string `json:"stop_sequence"`
	}
	if err := json.Unmarshal(plain.Body.Bytes(), &body); err != nil {
		t.Fatalf("%v: %s", err, plain.Body.String())
	}
	if body.StopReason != "stop_sequence" || body.StopSequence == nil || *body.StopSequence != "5" {
		t.Fatalf("non-stream reply wrong: %s", plain.Body.String())
	}

	streamed := postJSONTo(t, srv, "/v1/messages", `{"model":"quick-fast","max_tokens":100,"stream":true,
		"stop_sequences":["5"],"messages":[{"role":"user","content":"count again"}]}`)
	var sequence any = "unset"
	for _, frame := range namedFrames(streamed.Body.String()) {
		if frame.data["type"] == "message_delta" {
			delta, _ := frame.data["delta"].(map[string]any)
			sequence = delta["stop_sequence"]
		}
	}
	if sequence != "5" {
		t.Fatalf("stream message_delta stop_sequence = %v: %s", sequence, streamed.Body.String())
	}
}

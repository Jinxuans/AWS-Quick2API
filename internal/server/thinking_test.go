package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
)

const thinkingTools = `[{"name":"read_file","description":"Read","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`

const responsesThinkingTools = `[{"type":"function","name":"read_file","description":"Read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]`

func gatewayFrame(ws *websocket.Conn, kind string, payload map[string]any) {
	_ = emitGatewayFrame(ws, map[string]any{"type": kind, "payload": payload})
}

// interleavedReply streams thinking, text, more thinking and then a client
// tool call, so every sink has to close and reopen its reasoning block.
func interleavedReply(stub *gatewayStub) func(ws *websocket.Conn, payload map[string]any) {
	return func(ws *websocket.Conn, payload map[string]any) {
		stub.mu.Lock()
		alias := stub.toolAlias
		stub.mu.Unlock()
		gatewayFrame(ws, "thinking_delta", map[string]any{"delta": "Plan."})
		gatewayFrame(ws, "text_delta", map[string]any{"delta": "First."})
		gatewayFrame(ws, "thinking_delta", map[string]any{"delta": "More."})
		gatewayFrame(ws, "tool_call", map[string]any{
			"tool_call_id": "tc1",
			"tool_name":    alias,
			"arguments":    map[string]any{"params": map[string]any{"path": "a.go"}},
		})
	}
}

// thinkThenAnswer replies with thinking and text on the first turn and plain
// text afterwards, so follow-up requests can be told apart.
func thinkThenAnswer() func(ws *websocket.Conn, payload map[string]any) {
	var turns atomic.Int32
	return func(ws *websocket.Conn, payload map[string]any) {
		if turns.Add(1) == 1 {
			gatewayFrame(ws, "thinking_delta", map[string]any{"delta": "Plan "})
			gatewayFrame(ws, "thinking_delta", map[string]any{"delta": "it."})
			gatewayFrame(ws, "text_delta", map[string]any{"delta": "Answer."})
			complete(ws, "Answer.")
			return
		}
		gatewayFrame(ws, "text_delta", map[string]any{"delta": "Again."})
		complete(ws, "Again.")
	}
}

// messagesShape renders the block structure of an Anthropic stream.
func messagesShape(frames []namedFrame) []string {
	var shape []string
	for _, frame := range frames {
		kind, _ := frame.data["type"].(string)
		switch kind {
		case "content_block_start":
			block, _ := frame.data["content_block"].(map[string]any)
			shape = append(shape, fmt.Sprintf("start:%v:%v", frame.data["index"], block["type"]))
		case "content_block_delta":
			delta, _ := frame.data["delta"].(map[string]any)
			shape = append(shape, fmt.Sprintf("delta:%v:%v", frame.data["index"], delta["type"]))
		case "content_block_stop":
			shape = append(shape, fmt.Sprintf("stop:%v", frame.data["index"]))
		default:
			shape = append(shape, kind)
		}
	}
	return shape
}

func TestMessagesStreamEmitsThinkingBlocks(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = interleavedReply(stub)
	stub.onToolReply = func(ws *websocket.Conn, payload map[string]any) {
		gatewayFrame(ws, "text_delta", map[string]any{"delta": "Done."})
		complete(ws, "Done.")
	}

	first := postJSONTo(t, srv, "/v1/messages", `{
		"model":"quick-opus-5.5","max_tokens":4096,"stream":true,
		"thinking":{"type":"enabled","budget_tokens":2048},
		"messages":[{"role":"user","content":"read a.go"}],
		"tools":`+thinkingTools+`
	}`)
	if first.Code != http.StatusOK {
		t.Fatalf("messages request failed: %d %s", first.Code, first.Body.String())
	}
	frames := namedFrames(first.Body.String())
	want := []string{
		"message_start",
		"start:0:thinking", "delta:0:thinking_delta", "delta:0:signature_delta", "stop:0",
		"start:1:text", "delta:1:text_delta", "stop:1",
		"start:2:thinking", "delta:2:thinking_delta", "delta:2:signature_delta", "stop:2",
		"start:3:tool_use", "delta:3:input_json_delta", "stop:3",
		"message_delta", "message_stop",
	}
	if got := messagesShape(frames); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("unexpected block structure:\n got %v\nwant %v", got, want)
	}

	thinking := map[float64]string{}
	signatures := map[float64]string{}
	for _, frame := range frames {
		index, _ := frame.data["index"].(float64)
		switch frame.data["type"] {
		case "content_block_start":
			block, _ := frame.data["content_block"].(map[string]any)
			if block["type"] == "thinking" && block["thinking"] != "" {
				t.Fatalf("thinking block must start empty: %v", block)
			}
		case "content_block_delta":
			delta, _ := frame.data["delta"].(map[string]any)
			switch delta["type"] {
			case "thinking_delta":
				thinking[index] += delta["thinking"].(string)
			case "signature_delta":
				signatures[index], _ = delta["signature"].(string)
			}
		}
	}
	if thinking[0] != "Plan." || thinking[2] != "More." {
		t.Fatalf("unexpected thinking text: %v", thinking)
	}
	if signatures[0] != unsignedReasoningMarker || signatures[2] != unsignedReasoningMarker {
		t.Fatalf("unexpected signatures: %v", signatures)
	}

	// Claude Code replays signed thinking verbatim with the tool result.
	second := postJSONTo(t, srv, "/v1/messages", `{
		"model":"quick-opus-5.5","max_tokens":4096,"stream":true,
		"thinking":{"type":"enabled","budget_tokens":2048},
		"messages":[
			{"role":"user","content":"read a.go"},
			{"role":"assistant","content":[
				{"type":"thinking","thinking":"Plan.","signature":"`+signatures[0]+`"},
				{"type":"text","text":"First."},
				{"type":"thinking","thinking":"More.","signature":"`+signatures[2]+`"},
				{"type":"redacted_thinking","data":"opaque"},
				{"type":"tool_use","id":"tc1","name":"read_file","input":{"path":"a.go"}}
			]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"tc1","content":"package main"}]}
		],
		"tools":`+thinkingTools+`
	}`)
	if second.Code != http.StatusOK {
		t.Fatalf("replayed thinking was rejected: %d %s", second.Code, second.Body.String())
	}
	var text string
	for _, frame := range namedFrames(second.Body.String()) {
		if frame.data["type"] == "content_block_delta" {
			delta, _ := frame.data["delta"].(map[string]any)
			if delta["type"] == "text_delta" {
				text += delta["text"].(string)
			}
		}
	}
	if text != "Done." {
		t.Fatalf("unexpected follow-up reply %q:\n%s", text, second.Body.String())
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.dials != 1 {
		t.Fatalf("replayed thinking must not break conversation reuse, dials=%d", stub.dials)
	}
}

type messagesBody struct {
	Content []struct {
		Type      string `json:"type"`
		Text      string `json:"text"`
		Thinking  string `json:"thinking"`
		Signature string `json:"signature"`
	} `json:"content"`
}

func decodeMessagesBody(t *testing.T, raw []byte) messagesBody {
	t.Helper()
	var body messagesBody
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("invalid messages body: %v\n%s", err, raw)
	}
	return body
}

func TestMessagesJSONIncludesThinkingBlocks(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = thinkThenAnswer()

	first := postJSONTo(t, srv, "/v1/messages", `{
		"model":"quick-opus-5.5","max_tokens":4096,
		"thinking":{"type":"adaptive"},
		"messages":[{"role":"user","content":"hi"}]
	}`)
	if first.Code != http.StatusOK {
		t.Fatalf("messages failed: %d %s", first.Code, first.Body.String())
	}
	body := decodeMessagesBody(t, first.Body.Bytes())
	if len(body.Content) != 2 ||
		body.Content[0].Type != "thinking" || body.Content[0].Thinking != "Plan it." || body.Content[0].Signature != unsignedReasoningMarker ||
		body.Content[1].Type != "text" || body.Content[1].Text != "Answer." {
		t.Fatalf("unexpected content: %s", first.Body.String())
	}

	second := postJSONTo(t, srv, "/v1/messages", `{
		"model":"quick-opus-5.5","max_tokens":4096,
		"thinking":{"type":"adaptive"},
		"messages":[
			{"role":"user","content":"hi"},
			{"role":"assistant","content":[
				{"type":"thinking","thinking":"Plan it.","signature":"`+body.Content[0].Signature+`"},
				{"type":"text","text":"Answer."}
			]},
			{"role":"user","content":"again"}
		]
	}`)
	if second.Code != http.StatusOK {
		t.Fatalf("replayed thinking was rejected: %d %s", second.Code, second.Body.String())
	}
	if reply := decodeMessagesBody(t, second.Body.Bytes()); len(reply.Content) != 1 || reply.Content[0].Text != "Again." {
		t.Fatalf("unexpected follow-up reply: %s", second.Body.String())
	}
}

func TestMessagesOmitThinkingUnlessRequested(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		gatewayFrame(ws, "thinking_delta", map[string]any{"delta": "Plan."})
		gatewayFrame(ws, "text_delta", map[string]any{"delta": "Answer."})
		complete(ws, "Answer.")
	}

	stream := postJSONTo(t, srv, "/v1/messages", `{
		"model":"quick-opus-5.5","max_tokens":64,"stream":true,
		"messages":[{"role":"user","content":"hi"}]
	}`)
	if stream.Code != http.StatusOK {
		t.Fatalf("messages stream failed: %d %s", stream.Code, stream.Body.String())
	}
	want := []string{"message_start", "start:0:text", "delta:0:text_delta", "stop:0", "message_delta", "message_stop"}
	if got := messagesShape(namedFrames(stream.Body.String())); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("thinking leaked into an unrequested stream:\n got %v\nwant %v", got, want)
	}

	plain := postJSONTo(t, srv, "/v1/messages", `{
		"model":"quick-opus-5.5","max_tokens":64,
		"thinking":{"type":"disabled"},
		"messages":[{"role":"user","content":"hello"}]
	}`)
	if plain.Code != http.StatusOK {
		t.Fatalf("messages failed: %d %s", plain.Code, plain.Body.String())
	}
	if body := decodeMessagesBody(t, plain.Body.Bytes()); len(body.Content) != 1 || body.Content[0].Type != "text" {
		t.Fatalf("thinking leaked into a disabled reply: %s", plain.Body.String())
	}
}

// responsesShape renders the item structure of a Responses stream and checks
// that sequence numbers count up from one.
func responsesShape(t *testing.T, frames []namedFrame) []string {
	t.Helper()
	var shape []string
	for position, frame := range frames {
		if sequence, _ := frame.data["sequence_number"].(float64); int(sequence) != position+1 {
			t.Fatalf("event %d (%s) has sequence_number %v", position, frame.event, frame.data["sequence_number"])
		}
		if frame.data["type"] != frame.event {
			t.Fatalf("event %s carries type %v", frame.event, frame.data["type"])
		}
		entry := frame.event
		if index, ok := frame.data["output_index"]; ok {
			entry += fmt.Sprintf("@%v", index)
		}
		if item, ok := frame.data["item"].(map[string]any); ok {
			entry += fmt.Sprintf(":%v", item["type"])
		}
		shape = append(shape, entry)
	}
	return shape
}

func reasoningEvents(at int) []string {
	return []string{
		fmt.Sprintf("response.output_item.added@%d:reasoning", at),
		fmt.Sprintf("response.reasoning_summary_part.added@%d", at),
		fmt.Sprintf("response.reasoning_summary_text.delta@%d", at),
		fmt.Sprintf("response.reasoning_summary_text.done@%d", at),
		fmt.Sprintf("response.reasoning_summary_part.done@%d", at),
		fmt.Sprintf("response.output_item.done@%d:reasoning", at),
	}
}

func TestResponsesStreamEmitsReasoningItems(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	reply := interleavedReply(stub)
	done := func(ws *websocket.Conn, payload map[string]any) {
		gatewayFrame(ws, "text_delta", map[string]any{"delta": "Done."})
		complete(ws, "Done.")
	}
	// Codex replays the message and function_call as separate items; they
	// must still continue the pooled session, delivering a tool result.
	stub.onUser = reply
	var toolReplies atomic.Int32
	stub.onToolReply = func(ws *websocket.Conn, payload map[string]any) {
		toolReplies.Add(1)
		done(ws, payload)
	}

	response := postJSONTo(t, srv, "/v1/responses", `{
		"model":"quick-opus-5.5","stream":true,
		"reasoning":{"effort":"high","summary":"auto"},
		"include":["reasoning.encrypted_content"],
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"read a.go"}]}],
		"tools":`+responsesThinkingTools+`
	}`)
	if response.Code != http.StatusOK {
		t.Fatalf("responses stream failed: %d %s", response.Code, response.Body.String())
	}
	frames := namedFrames(response.Body.String())
	want := []string{"response.created"}
	want = append(want, reasoningEvents(0)...)
	want = append(want,
		"response.output_item.added@1:message", "response.content_part.added@1", "response.output_text.delta@1",
		"response.output_text.done@1", "response.content_part.done@1", "response.output_item.done@1:message",
	)
	want = append(want, reasoningEvents(2)...)
	want = append(want,
		"response.output_item.added@3:function_call", "response.function_call_arguments.delta@3",
		"response.function_call_arguments.done@3", "response.output_item.done@3:function_call",
		"response.completed",
	)
	if got := responsesShape(t, frames); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("unexpected item structure:\n got %v\nwant %v", got, want)
	}

	var itemID string
	summaries := map[float64]string{}
	var completed []any
	for _, frame := range frames {
		index, _ := frame.data["output_index"].(float64)
		switch frame.event {
		case "response.output_item.added":
			item, _ := frame.data["item"].(map[string]any)
			if item["type"] == "reasoning" {
				itemID, _ = item["id"].(string)
				if summary, _ := item["summary"].([]any); !strings.HasPrefix(itemID, "rs_") || summary == nil || len(summary) != 0 {
					t.Fatalf("unexpected reasoning item start: %v", item)
				}
			}
		case "response.reasoning_summary_part.added":
			part, _ := frame.data["part"].(map[string]any)
			if frame.data["item_id"] != itemID || frame.data["summary_index"] != float64(0) || part["type"] != "summary_text" || part["text"] != "" {
				t.Fatalf("unexpected summary part start: %v", frame.data)
			}
		case "response.reasoning_summary_text.delta":
			if frame.data["item_id"] != itemID || frame.data["summary_index"] != float64(0) {
				t.Fatalf("unexpected summary delta: %v", frame.data)
			}
			summaries[index] += frame.data["delta"].(string)
		case "response.reasoning_summary_text.done":
			if frame.data["text"] != summaries[index] {
				t.Fatalf("summary done text %v does not match deltas %q", frame.data["text"], summaries[index])
			}
		case "response.reasoning_summary_part.done":
			part, _ := frame.data["part"].(map[string]any)
			if part["type"] != "summary_text" || part["text"] != summaries[index] {
				t.Fatalf("unexpected summary part done: %v", frame.data)
			}
		case "response.output_item.done":
			item, _ := frame.data["item"].(map[string]any)
			if item["type"] != "reasoning" {
				continue
			}
			summary, _ := item["summary"].([]any)
			if item["id"] != itemID || len(summary) != 1 || item["encrypted_content"] != unsignedReasoningMarker {
				t.Fatalf("unexpected reasoning item: %v", item)
			}
			if part, _ := summary[0].(map[string]any); part["type"] != "summary_text" || part["text"] != summaries[index] {
				t.Fatalf("unexpected reasoning summary: %v", summary)
			}
		case "response.completed":
			body, _ := frame.data["response"].(map[string]any)
			completed, _ = body["output"].([]any)
		}
	}
	if summaries[0] != "Plan." || summaries[2] != "More." {
		t.Fatalf("unexpected reasoning summaries: %v", summaries)
	}
	var types []string
	for _, item := range completed {
		object, _ := item.(map[string]any)
		types = append(types, fmt.Sprint(object["type"]))
	}
	if strings.Join(types, ",") != "reasoning,message,reasoning,function_call" {
		t.Fatalf("unexpected completed output: %v", types)
	}

	// Codex replays every output item, reasoning included, with the result.
	input := []any{map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "read a.go"}}}}
	input = append(input, completed...)
	input = append(input, map[string]any{"type": "function_call_output", "call_id": "tc1", "output": "package main"})
	encoded, _ := json.Marshal(input)
	second := postJSONTo(t, srv, "/v1/responses", `{
		"model":"quick-opus-5.5",
		"reasoning":{"effort":"high","summary":"auto"},
		"include":["reasoning.encrypted_content"],
		"input":`+string(encoded)+`,
		"tools":`+responsesThinkingTools+`
	}`)
	if second.Code != http.StatusOK {
		t.Fatalf("replayed reasoning was rejected: %d %s", second.Code, second.Body.String())
	}
	if !strings.Contains(second.Body.String(), `"text":"Done."`) {
		t.Fatalf("unexpected follow-up reply: %s", second.Body.String())
	}
	stub.mu.Lock()
	dials := stub.dials
	stub.mu.Unlock()
	if dials != 1 || toolReplies.Load() != 1 {
		t.Fatalf("the Codex follow-up must reuse the pooled session as a tool result: dials=%d tool_results=%d", dials, toolReplies.Load())
	}
}

type responsesBody struct {
	Output []struct {
		Type             string  `json:"type"`
		ID               string  `json:"id"`
		EncryptedContent *string `json:"encrypted_content"`
		Summary          []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"summary"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"output"`
}

func decodeResponsesBody(t *testing.T, raw []byte) responsesBody {
	t.Helper()
	var body responsesBody
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("invalid responses body: %v\n%s", err, raw)
	}
	return body
}

func TestResponsesJSONIncludesReasoningItem(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = thinkThenAnswer()

	first := postJSONTo(t, srv, "/v1/responses", `{
		"model":"quick-opus-5.5",
		"reasoning":{"effort":"medium","summary":"detailed"},
		"input":"hi"
	}`)
	if first.Code != http.StatusOK {
		t.Fatalf("responses failed: %d %s", first.Code, first.Body.String())
	}
	body := decodeResponsesBody(t, first.Body.Bytes())
	if len(body.Output) != 2 || body.Output[0].Type != "reasoning" || !strings.HasPrefix(body.Output[0].ID, "rs_") ||
		len(body.Output[0].Summary) != 1 || body.Output[0].Summary[0].Type != "summary_text" || body.Output[0].Summary[0].Text != "Plan it." ||
		body.Output[1].Type != "message" || len(body.Output[1].Content) != 1 || body.Output[1].Content[0].Text != "Answer." {
		t.Fatalf("unexpected output: %s", first.Body.String())
	}
	if body.Output[0].EncryptedContent != nil {
		t.Fatalf("encrypted_content was not requested: %s", first.Body.String())
	}

	second := postJSONTo(t, srv, "/v1/responses", `{
		"model":"quick-opus-5.5",
		"reasoning":{"effort":"medium","summary":"detailed"},
		"input":[
			{"type":"message","role":"user","content":"hi"},
			{"type":"reasoning","id":"`+body.Output[0].ID+`","summary":[{"type":"summary_text","text":"Plan it."}],"encrypted_content":"`+unsignedReasoningMarker+`"},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Answer."}]},
			{"type":"message","role":"user","content":"again"}
		]
	}`)
	if second.Code != http.StatusOK {
		t.Fatalf("replayed reasoning was rejected: %d %s", second.Code, second.Body.String())
	}
	if reply := decodeResponsesBody(t, second.Body.Bytes()); len(reply.Output) != 1 || reply.Output[0].Type != "message" || reply.Output[0].Content[0].Text != "Again." {
		t.Fatalf("unexpected follow-up reply: %s", second.Body.String())
	}
}

func TestResponsesOmitReasoningUnlessRequested(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		gatewayFrame(ws, "thinking_delta", map[string]any{"delta": "Plan."})
		gatewayFrame(ws, "text_delta", map[string]any{"delta": "Answer."})
		complete(ws, "Answer.")
	}

	stream := postJSONTo(t, srv, "/v1/responses", `{
		"model":"quick-opus-5.5","stream":true,
		"reasoning":{"effort":"high"},
		"include":["reasoning.encrypted_content"],
		"input":"hi"
	}`)
	if stream.Code != http.StatusOK {
		t.Fatalf("responses stream failed: %d %s", stream.Code, stream.Body.String())
	}
	want := []string{
		"response.created",
		"response.output_item.added@0:message", "response.content_part.added@0", "response.output_text.delta@0",
		"response.output_text.done@0", "response.content_part.done@0", "response.output_item.done@0:message",
		"response.completed",
	}
	if got := responsesShape(t, namedFrames(stream.Body.String())); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("reasoning leaked into an unrequested stream:\n got %v\nwant %v", got, want)
	}

	plain := postJSONTo(t, srv, "/v1/responses", `{
		"model":"quick-opus-5.5",
		"reasoning":{"effort":"high","summary":"none"},
		"input":"hello"
	}`)
	if plain.Code != http.StatusOK {
		t.Fatalf("responses failed: %d %s", plain.Code, plain.Body.String())
	}
	if body := decodeResponsesBody(t, plain.Body.Bytes()); len(body.Output) != 1 || body.Output[0].Type != "message" {
		t.Fatalf("reasoning leaked into a summary-less reply: %s", plain.Body.String())
	}
}

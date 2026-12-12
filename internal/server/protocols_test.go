package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
	"quick2api/internal/prompt"
)

type namedFrame struct {
	event string
	data  map[string]any
}

func namedFrames(body string) []namedFrame {
	var frames []namedFrame
	for _, block := range strings.Split(strings.TrimSpace(body), "\n\n") {
		var name, data string
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(line, "event: ") {
				name = strings.TrimPrefix(line, "event: ")
			}
			if strings.HasPrefix(line, "data: ") {
				data = strings.TrimPrefix(line, "data: ")
			}
		}
		if data == "" || data == "[DONE]" {
			continue
		}
		var value map[string]any
		if err := json.Unmarshal([]byte(data), &value); err != nil {
			continue
		}
		frames = append(frames, namedFrame{event: name, data: value})
	}
	return frames
}

func postJSONTo(t *testing.T, srv *Server, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer sk-test")
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, request)
	return recorder
}

func TestMessagesEndpointNativeToolAndReuse(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)

	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{
			"type":    "text_delta",
			"payload": map[string]any{"delta": "Reading."},
		})
		stub.mu.Lock()
		alias := stub.toolAlias
		stub.mu.Unlock()
		_ = emitGatewayFrame(ws, map[string]any{
			"type": "tool_call",
			"payload": map[string]any{
				"tool_call_id": "tc1",
				"tool_name":    alias,
				"arguments":    map[string]any{"params": map[string]any{"path": "a.go"}},
			},
		})
	}
	stub.onToolReply = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{
			"type":    "message_complete",
			"payload": map[string]any{"text": "Done."},
		})
	}

	tools := `[{"name":"read_file","description":"Read","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`
	first := postJSONTo(t, srv, "/v1/messages", `{
		"model":"quick-opus-5.5","max_tokens":1024,"stream":true,
		"temperature":0.3,"top_k":40,
		"messages":[{"role":"user","content":"read a.go"}],
		"tools":`+tools+`
	}`)
	if first.Code != http.StatusOK {
		t.Fatalf("messages request failed: %d %s", first.Code, first.Body.String())
	}
	frames := namedFrames(first.Body.String())
	var text, toolName, toolInput, stop string
	sawStart := false
	for _, frame := range frames {
		switch frame.data["type"] {
		case "message_start":
			sawStart = true
		case "content_block_delta":
			delta, _ := frame.data["delta"].(map[string]any)
			switch delta["type"] {
			case "text_delta":
				text += delta["text"].(string)
			case "input_json_delta":
				toolInput += delta["partial_json"].(string)
			}
		case "content_block_start":
			block, _ := frame.data["content_block"].(map[string]any)
			if block["type"] == "tool_use" {
				toolName, _ = block["name"].(string)
			}
		case "message_delta":
			delta, _ := frame.data["delta"].(map[string]any)
			stop, _ = delta["stop_reason"].(string)
		}
	}
	if !sawStart || text != "Reading." || toolName != "read_file" || toolInput != `{"path":"a.go"}` || stop != "tool_use" {
		t.Fatalf("unexpected messages stream: start=%v text=%q tool=%q input=%q stop=%q", sawStart, text, toolName, toolInput, stop)
	}

	second := postJSONTo(t, srv, "/v1/messages", `{
		"model":"quick-opus-5.5","max_tokens":1024,"stream":true,
		"messages":[
			{"role":"user","content":"read a.go"},
			{"role":"assistant","content":[
				{"type":"text","text":"Reading."},
				{"type":"tool_use","id":"tc1","name":"read_file","input":{"path":"a.go"}}
			]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"tc1","content":"package main"}]}
		],
		"tools":`+tools+`
	}`)
	if second.Code != http.StatusOK {
		t.Fatalf("second messages request failed: %d %s", second.Code, second.Body.String())
	}
	text, stop = "", ""
	for _, frame := range namedFrames(second.Body.String()) {
		switch frame.data["type"] {
		case "content_block_delta":
			delta, _ := frame.data["delta"].(map[string]any)
			if delta["type"] == "text_delta" {
				text += delta["text"].(string)
			}
		case "message_delta":
			delta, _ := frame.data["delta"].(map[string]any)
			stop, _ = delta["stop_reason"].(string)
		}
	}
	if text != "Done." || stop != "end_turn" {
		t.Fatalf("unexpected second messages reply: text=%q stop=%q", text, stop)
	}
	stub.mu.Lock()
	defer stub.mu.Unlock()
	if stub.dials != 1 {
		t.Fatalf("messages conversations must be reused, dials=%d", stub.dials)
	}
}

func TestMessagesEndpointNonStreaming(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{
			"type":    "text_delta",
			"payload": map[string]any{"delta": "Hello."},
		})
		_ = emitGatewayFrame(ws, map[string]any{
			"type":    "turn_usage",
			"payload": map[string]any{"input_tokens": 11, "cache_read_tokens": 5, "output_tokens": 3},
		})
		_ = emitGatewayFrame(ws, map[string]any{
			"type":    "message_complete",
			"payload": map[string]any{"text": "Hello."},
		})
	}
	response := postJSONTo(t, srv, "/v1/messages", `{
		"model":"quick-opus-5.5","max_tokens":64,
		"messages":[{"role":"user","content":"hi"}]
	}`)
	if response.Code != http.StatusOK {
		t.Fatalf("messages failed: %d %s", response.Code, response.Body.String())
	}
	var body struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
		Usage      struct {
			Input  int `json:"input_tokens"`
			Output int `json:"output_tokens"`
			Cache  int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Type != "message" || body.Role != "assistant" || len(body.Content) != 1 ||
		body.Content[0].Text != "Hello." || body.StopReason != "end_turn" {
		t.Fatalf("unexpected message body: %s", response.Body.String())
	}
	if body.Usage.Input != 11 || body.Usage.Output != 3 || body.Usage.Cache != 5 {
		t.Fatalf("unexpected usage: %+v", body.Usage)
	}
}

// A prompt too large for one frame goes out as several user messages, each a
// billed model call; the reply's usage counts all of them.
func TestMessagesUsageCountsStagedPrompt(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	calls := 0
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		stub.mu.Lock()
		calls++
		call := calls
		stub.mu.Unlock()
		_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "Hello."}})
		// Each call reads the cache the one before it wrote, as Quick's do.
		_ = emitGatewayFrame(ws, map[string]any{
			"type":    "turn_usage",
			"payload": map[string]any{"input_tokens": 2, "cache_read_tokens": 100 * call, "cache_write_tokens": 40, "output_tokens": 3},
		})
		_ = emitGatewayFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Hello."}})
	}
	system, _ := json.Marshal(strings.Repeat("Reference note line for the staging test.\n", 4000))
	response := postJSONTo(t, srv, "/v1/messages", `{"model":"quick-opus-5.5","max_tokens":64,"system":`+string(system)+`,
		"messages":[{"role":"user","content":"hi"}]}`)
	if response.Code != http.StatusOK {
		t.Fatalf("messages failed: %d %s", response.Code, response.Body.String())
	}
	var body struct {
		Usage struct {
			Input      int `json:"input_tokens"`
			Output     int `json:"output_tokens"`
			CacheRead  int `json:"cache_read_input_tokens"`
			CacheWrite int `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	stub.mu.Lock()
	n := calls
	stub.mu.Unlock()
	if n < 2 {
		t.Fatalf("expected the prompt staged across several messages, got %d", n)
	}
	if u := body.Usage; u.Input != 2*n || u.CacheRead != 100*n*(n+1)/2 || u.CacheWrite != 40*n || u.Output != 3*n {
		t.Fatalf("usage of %d model calls: got %+v", n, u)
	}
}

func TestResponsesEndpointFunctionCall(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		stub.mu.Lock()
		alias := stub.toolAlias
		stub.mu.Unlock()
		_ = emitGatewayFrame(ws, map[string]any{
			"type": "tool_call",
			"payload": map[string]any{
				"tool_call_id": "call_9",
				"tool_name":    alias,
				"arguments":    map[string]any{"params": map[string]any{"path": "b.go"}},
			},
		})
	}
	response := postJSONTo(t, srv, "/v1/responses", `{
		"model":"quick-opus-5.5",
		"instructions":"be brief",
		"input":"read b.go",
		"tools":[{"type":"function","name":"read_file","description":"Read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]
	}`)
	if response.Code != http.StatusOK {
		t.Fatalf("responses failed: %d %s", response.Code, response.Body.String())
	}
	var body struct {
		Object string `json:"object"`
		Status string `json:"status"`
		Output []struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Status    string `json:"status"`
		} `json:"output"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Object != "response" || body.Status != "completed" || len(body.Output) != 1 {
		t.Fatalf("unexpected response object: %s", response.Body.String())
	}
	call := body.Output[0]
	if call.Type != "function_call" || call.CallID != "call_9" || call.Name != "read_file" ||
		call.Arguments != `{"path":"b.go"}` || call.Status != "completed" {
		t.Fatalf("unexpected function call item: %+v", call)
	}
}

func TestResponsesEndpointStreamAndCustomToolHistory(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitGatewayFrame(ws, map[string]any{
			"type":    "text_delta",
			"payload": map[string]any{"delta": "Hi there"},
		})
		_ = emitGatewayFrame(ws, map[string]any{
			"type":    "message_complete",
			"payload": map[string]any{"text": "Hi there"},
		})
	}
	response := postJSONTo(t, srv, "/v1/responses", `{
		"model":"quick-opus-5.5","stream":true,
		"input":[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},
			{"type":"reasoning","id":"r1","summary":[]},
			{"type":"function_call","call_id":"c1","name":"read_file","arguments":"{\"path\":\"a\"}"},
			{"type":"function_call_output","call_id":"c1","output":"done"}
		],
		"tools":[{"type":"function","name":"read_file","parameters":{"type":"object"}}]
	}`)
	if response.Code != http.StatusOK {
		t.Fatalf("responses stream failed: %d %s", response.Code, response.Body.String())
	}
	var created, delta, completed bool
	for _, frame := range namedFrames(response.Body.String()) {
		switch frame.event {
		case "response.created":
			created = true
		case "response.output_text.delta":
			delta = frame.data["delta"] == "Hi there"
		case "response.completed":
			completed = true
		}
	}
	if !created || !delta || !completed {
		t.Fatalf("missing Responses events: created=%v delta=%v completed=%v\n%s", created, delta, completed, response.Body.String())
	}
}

// A Responses stream that fails after output started ends with the terminal
// response.failed, carrying the error and the output produced so far.
func TestResponsesStreamFailureEndsWithResponseFailed(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		gatewayFrame(ws, "text_delta", map[string]any{"delta": "Partial."})
		gatewayFrame(ws, "stream_ended", map[string]any{})
	}
	response := postJSONTo(t, srv, "/v1/responses", `{"model":"quick-opus-5.5","stream":true,"input":"hi"}`)
	frames := namedFrames(response.Body.String())
	if response.Code != http.StatusOK || len(frames) == 0 {
		t.Fatalf("responses stream: %d %s", response.Code, response.Body.String())
	}
	last := frames[len(frames)-1]
	failed, _ := last.data["response"].(map[string]any)
	apiErr, _ := failed["error"].(map[string]any)
	output, _ := failed["output"].([]any)
	if last.event != "response.failed" || failed["status"] != "failed" || apiErr["code"] == nil || len(output) != 1 {
		t.Fatalf("terminal event %q: %v", last.event, last.data)
	}
}

// A content filter that stops a reply mid-stream must end it as filtered, not
// as a normal stop or as a length cap without usage.
func TestStreamedContentFilterEndsFiltered(t *testing.T) {
	blocked := func(t *testing.T, path, body string) []namedFrame {
		stub := newGatewayStub(t)
		srv := newGatewayServer(t, stub.srv.URL)
		stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
			gatewayFrame(ws, "text_delta", map[string]any{"delta": "Partial."})
			gatewayFrame(ws, "turn_usage", map[string]any{"input_tokens": 10, "output_tokens": 7})
			gatewayFrame(ws, "guardrail_blocked", map[string]any{"message": "The model's content filter stopped this reply."})
		}
		response := postJSONTo(t, srv, path, body)
		frames := namedFrames(response.Body.String())
		if response.Code != http.StatusOK || len(frames) == 0 {
			t.Fatalf("%s failed: %d %s", path, response.Code, response.Body.String())
		}
		return frames
	}

	t.Run("responses", func(t *testing.T) {
		frames := blocked(t, "/v1/responses", `{"model":"quick-opus-5.5","stream":true,"input":"hi"}`)
		last := frames[len(frames)-1]
		response, _ := last.data["response"].(map[string]any)
		details, _ := response["incomplete_details"].(map[string]any)
		usage, _ := response["usage"].(map[string]any)
		if last.event != "response.incomplete" || response["status"] != "incomplete" ||
			details["reason"] != "content_filter" || usage["output_tokens"] != float64(7) {
			t.Fatalf("unexpected terminal event %q: %v", last.event, last.data)
		}
	})
	t.Run("messages", func(t *testing.T) {
		frames := blocked(t, "/v1/messages", `{"model":"quick-opus-5.5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		var stop string
		for _, frame := range frames {
			if frame.data["type"] == "message_delta" {
				delta, _ := frame.data["delta"].(map[string]any)
				stop, _ = delta["stop_reason"].(string)
			}
		}
		if stop != "refusal" {
			t.Fatalf("stop_reason = %q, want refusal", stop)
		}
		if text := messagesText(frames); !strings.HasPrefix(text, "Partial.\n\n[content filtered] The request was blocked by the content filter. (request id: msg_") {
			t.Fatalf("reply text = %q, want the partial text and the filter notice", text)
		}
	})
}

// A reply the content filter stops after only reasoning went out still says
// why in a text block: otherwise the client shows an empty reply.
func TestContentFilterAfterThinkingShowsNotice(t *testing.T) {
	const message = "The model's content filter stopped this reply. Rephrase, or start a new chat."
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		gatewayFrame(ws, "thinking_delta", map[string]any{"delta": "Plan."})
		gatewayFrame(ws, "turn_usage", map[string]any{"input_tokens": 10, "output_tokens": 7})
		// The shape Quick sends: an error frame carrying content_filtered.
		gatewayFrame(ws, "error", map[string]any{"error": message, "error_code": "content_filtered", "initiator": "user"})
	}
	response := postJSONTo(t, srv, "/v1/messages", `{
		"model":"quick-opus-5.5","max_tokens":4096,"stream":true,
		"thinking":{"type":"enabled","budget_tokens":2048},
		"messages":[{"role":"user","content":"hi"}]
	}`)
	if response.Code != http.StatusOK {
		t.Fatalf("messages request failed: %d %s", response.Code, response.Body.String())
	}
	frames := namedFrames(response.Body.String())
	var stop string
	for _, frame := range frames {
		if frame.data["type"] == "message_delta" {
			delta, _ := frame.data["delta"].(map[string]any)
			stop, _ = delta["stop_reason"].(string)
		}
	}
	if stop != "refusal" {
		t.Fatalf("stop_reason = %q, want refusal\n%s", stop, response.Body.String())
	}
	if text := messagesText(frames); !strings.HasPrefix(text, "[content filtered] The request was blocked by the content filter. (request id: msg_") {
		t.Fatalf("reply text = %q, want the neutral filter notice\n%s", text, response.Body.String())
	}
}

// messagesText joins the text deltas of an Anthropic stream.
func messagesText(frames []namedFrame) string {
	var text strings.Builder
	for _, frame := range frames {
		if frame.data["type"] != "content_block_delta" {
			continue
		}
		delta, _ := frame.data["delta"].(map[string]any)
		if delta["type"] == "text_delta" {
			s, _ := delta["text"].(string)
			text.WriteString(s)
		}
	}
	return text.String()
}

func TestAnthropicRequestLeniency(t *testing.T) {
	request := anthropicRequest{
		Model: "quick-opus-5.5",
		Messages: []anthropicMessage{{
			Role: "user",
			Content: json.RawMessage(`[
				{"type":"text","text":"look"},
				{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGVsbG8="}}
			]`),
		}},
		Thinking:      json.RawMessage(`{"type":"enabled","budget_tokens":32768}`),
		ToolChoice:    json.RawMessage(`{"type":"any"}`),
		Temperature:   json.RawMessage(`0.9`),
		StopSequences: []string{"STOP"},
		Tools: []anthropicTool{{
			Name:        "read_file",
			InputSchema: json.RawMessage(`{"type":"object"}`),
		}},
	}
	converted, err := parseAnthropicRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	if len(converted.Images) != 1 || string(converted.Images[0].Data) != "hello" {
		t.Fatalf("expected the final-turn image, got %+v", converted.Images)
	}
	if converted.Choice.Mode != chat.ChoiceRequired {
		t.Fatalf("expected required tool choice, got %+v", converted.Choice)
	}
	if anthropicEffort(request) != "high" {
		t.Fatalf("expected high effort from thinking budget, got %q", anthropicEffort(request))
	}
}

// Claude Code's billing header block is not part of the instructions Quick
// receives; the rest of the system prompt is kept as sent.
func TestAnthropicSystemDropsBillingHeader(t *testing.T) {
	converted, err := parseAnthropicRequest(anthropicRequest{
		Model: "quick-opus-5.5",
		System: json.RawMessage(`[
			{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.332.972; cc_entrypoint=cli;"},
			{"type":"text","text":"You are a security monitor."},
			{"type":"text","text":"Quote x-anthropic-billing-header: only when asked."}
		]`),
		Messages: []anthropicMessage{{Role: "user", Content: json.RawMessage(`"check"`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "You are a security monitor.\n\nQuote x-anthropic-billing-header: only when asked."; converted.System != want {
		t.Fatalf("system = %q, want %q", converted.System, want)
	}
}

// A message image the gateway cannot read fails the request in every
// protocol, instead of being dropped so the model answers without it.
func TestUnreadableMessageImageFailsRequest(t *testing.T) {
	const bad = `"data:image/png;base64,***not base64***"`
	_, anthropicErr := parseAnthropicRequest(anthropicRequest{
		Model: "quick-opus-5.5",
		Messages: []anthropicMessage{{Role: "user", Content: json.RawMessage(
			`[{"type":"text","text":"what is this?"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"***"}}]`)}},
	})
	_, openaiErr := prompt.Build(prompt.ChatCompletionRequest{
		Model: "quick-opus-5.5",
		Messages: []prompt.Message{{Role: "user", Content: json.RawMessage(
			`[{"type":"text","text":"what is this?"},{"type":"image_url","image_url":{"url":` + bad + `}}]`)}},
	})
	_, responsesErr := parseResponsesRequest(responsesRequest{
		Model: "quick-opus-5.5",
		Input: json.RawMessage(`[{"type":"message","role":"user","content":[{"type":"input_text","text":"what is this?"},{"type":"input_image","image_url":` + bad + `}]}]`),
	})
	for name, err := range map[string]error{"anthropic": anthropicErr, "openai": openaiErr, "responses": responsesErr} {
		if !errors.Is(err, chat.ErrUnreadableImage) {
			t.Errorf("%s: err = %v, want ErrUnreadableImage", name, err)
		}
	}
}

// parallel_tool_calls: false and Anthropic's disable_parallel_tool_use ask
// for one tool call per reply; leaving them out, or allowing parallel calls,
// does not.
func TestParallelToolCallsOptOut(t *testing.T) {
	const (
		openaiTools    = `"messages":[{"role":"user","content":"read"}],"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}]`
		anthropicTools = `"max_tokens":64,"messages":[{"role":"user","content":"read"}],"tools":[{"name":"read","input_schema":{"type":"object"}}]`
		responsesTools = `"input":[{"type":"message","role":"user","content":"read"}],"tools":[{"type":"function","name":"read","parameters":{"type":"object"}}]`
	)
	parse := map[string]func(body []byte) (chat.Request, error){
		"openai": func(body []byte) (chat.Request, error) {
			var request prompt.ChatCompletionRequest
			if err := json.Unmarshal(body, &request); err != nil {
				return chat.Request{}, err
			}
			return prompt.Build(request)
		},
		"anthropic": func(body []byte) (chat.Request, error) {
			var request anthropicRequest
			if err := json.Unmarshal(body, &request); err != nil {
				return chat.Request{}, err
			}
			return parseAnthropicRequest(request)
		},
		"responses": func(body []byte) (chat.Request, error) {
			var request responsesRequest
			if err := json.Unmarshal(body, &request); err != nil {
				return chat.Request{}, err
			}
			parsed, err := parseResponsesRequest(request)
			return parsed.request, err
		},
	}
	cases := []struct {
		protocol, body string
		want           bool
	}{
		{"openai", `{"model":"quick-fast",` + openaiTools + `,"parallel_tool_calls":false}`, true},
		{"openai", `{"model":"quick-fast",` + openaiTools + `,"parallel_tool_calls":true}`, false},
		{"openai", `{"model":"quick-fast",` + openaiTools + `}`, false},
		{"anthropic", `{"model":"quick-fast",` + anthropicTools + `,"tool_choice":{"type":"auto","disable_parallel_tool_use":true}}`, true},
		{"anthropic", `{"model":"quick-fast",` + anthropicTools + `,"tool_choice":{"type":"any","disable_parallel_tool_use":true}}`, true},
		{"anthropic", `{"model":"quick-fast",` + anthropicTools + `,"tool_choice":{"type":"auto"}}`, false},
		{"anthropic", `{"model":"quick-fast",` + anthropicTools + `}`, false},
		{"responses", `{"model":"quick-fast",` + responsesTools + `,"parallel_tool_calls":false}`, true},
		{"responses", `{"model":"quick-fast",` + responsesTools + `}`, false},
	}
	for _, tc := range cases {
		converted, err := parse[tc.protocol]([]byte(tc.body))
		if err != nil {
			t.Fatalf("%s %s: %v", tc.protocol, tc.body, err)
		}
		if converted.NoParallelTools != tc.want {
			t.Errorf("%s %s: NoParallelTools = %v, want %v", tc.protocol, tc.body, converted.NoParallelTools, tc.want)
		}
	}
}

func TestToolResultImagesSurviveParsing(t *testing.T) {
	anthropic, err := parseAnthropicRequest(anthropicRequest{
		Model: "quick-opus-5.5",
		Messages: []anthropicMessage{
			{Role: "user", Content: json.RawMessage(`"read it"`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"t1","name":"read","input":{}}]`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"t1","content":[
				{"type":"text","text":"Read image file"},
				{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"aGVsbG8="}}
			]}]`)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	responses, _, err := responsesInput(json.RawMessage(`[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"see"},{"type":"input_image","image_url":"data:image/png;base64,b2xk"}]},
		{"type":"function_call","call_id":"t1","name":"read","arguments":"{}"},
		{"type":"function_call_output","call_id":"t1","output":[{"type":"input_image","image_url":"data:image/jpeg;base64,aGVsbG8="}]}
	]`), func([]json.RawMessage) error { return nil }, responsesToolNames{})
	if err != nil {
		t.Fatal(err)
	}
	_, staleImages, _ := responsesInput(json.RawMessage(`[
		{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,b2xk"}]},
		{"type":"function_call","call_id":"t1","name":"read","arguments":"{}"},
		{"type":"function_call_output","call_id":"t1","output":"done"}
	]`), func([]json.RawMessage) error { return nil }, responsesToolNames{})
	if len(staleImages) != 0 {
		t.Fatalf("an already-answered user image must not upload again: %+v", staleImages)
	}

	for name, last := range map[string]chat.Message{
		"anthropic": anthropic.Messages[len(anthropic.Messages)-1],
		"responses": responses[len(responses)-1],
	} {
		images := last.ResultImages()
		if len(images) != 1 || string(images[0].Data) != "hello" || images[0].MimeType != "image/jpeg" {
			t.Fatalf("%s: tool_result image lost: %+v", name, last)
		}
	}
	if len(anthropic.Images) != 0 {
		t.Fatalf("tool_result images are not user attachments: %+v", anthropic.Images)
	}
}

func TestResponsesRequestLeniency(t *testing.T) {
	parsed, err := parseResponsesRequest(responsesRequest{
		Model: "quick-opus-5.5",
		Input: json.RawMessage(`[
			{"type":"message","role":"developer","content":[{"type":"input_text","text":"note"}]},
			{"type":"message","role":"user","content":"hi"},
			{"type":"additional_tools","tools":[{"type":"custom","name":"apply_patch","description":"Patch files"}]},
			{"type":"custom_tool_call","call_id":"c2","name":"apply_patch","input":"*** Begin Patch"}
		]`),
		Text: &struct {
			Format json.RawMessage `json:"format"`
		}{Format: json.RawMessage(`{"type":"json_object"}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.request.Tools) != 1 || !parsed.tools["apply_patch"].custom {
		t.Fatalf("expected the custom tool to be registered, got %+v tools=%v", parsed.request.Tools, parsed.tools)
	}
	if !strings.Contains(parsed.request.Directive, "[Output Format]") || strings.Contains(parsed.request.System, "[Output Format]") {
		t.Fatalf("expected the output-format directive outside the system prompt, got system=%q directive=%q", parsed.request.System, parsed.request.Directive)
	}
	var sawToolUse bool
	for _, message := range parsed.request.Messages {
		for _, block := range message.Blocks {
			if block.Type == "tool_use" && block.Name == "apply_patch" {
				sawToolUse = string(block.Input) == `{"input":"*** Begin Patch"}`
			}
		}
	}
	if !sawToolUse {
		t.Fatalf("custom tool call was not converted: %+v", parsed.request.Messages)
	}
}

func TestResponsesNamespaceToolRoundTrip(t *testing.T) {
	tools := `[
		{"type":"namespace","name":"mcp__fs__","description":"Filesystem","tools":[
			{"type":"function","name":"read_file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}},
			{"type":"custom","name":"patch","description":"Patch files"}
		]},
		{"type":"namespace","name":"docs.v2","tools":[{"type":"function","name":"search"}]},
		{"type":"web_search"}
	]`
	request := `{"model":"quick-opus-5.5","tools":` + tools + `,"input":[
		{"type":"message","role":"user","content":"read a.go"},
		{"type":"function_call","call_id":"c1","namespace":"mcp__fs__","name":"read_file","arguments":"{\"path\":\"a.go\"}"},
		{"type":"function_call_output","call_id":"c1","output":"package a"}
	]}`
	var decoded responsesRequest
	if err := json.Unmarshal([]byte(request), &decoded); err != nil {
		t.Fatal(err)
	}
	parsed, err := parseResponsesRequest(decoded)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range parsed.request.Tools {
		names = append(names, tool.Name)
	}
	if len(names) != 3 || names[0] != "mcp__fs__read_file" || names[1] != "mcp__fs__patch" {
		t.Fatalf("namespace tools must register flat and hosted tools stay out, got %v", names)
	}
	docs := parsed.tools.original(names[2])
	if docs.namespace != "docs.v2" || docs.name != "search" || strings.ContainsAny(names[2], ".") || len(names[2]) > 64 {
		t.Fatalf("unsafe namespace must flatten to a valid name that maps back, got %q -> %+v", names[2], docs)
	}
	if replay := parsed.request.Messages[1].Blocks[0]; replay.Type != "tool_use" || replay.Name != "mcp__fs__read_file" {
		t.Fatalf("replayed namespaced call must use the flat name, got %+v", replay)
	}

	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) {
		stub.mu.Lock()
		alias := stub.toolAlias
		stub.mu.Unlock()
		_ = emitGatewayFrame(ws, map[string]any{
			"type": "tool_call",
			"payload": map[string]any{
				"tool_call_id": "call_2",
				"tool_name":    alias,
				"arguments":    map[string]any{"params": map[string]any{"path": "b.go"}},
			},
		})
	}
	response := postJSONTo(t, srv, "/v1/responses", `{"model":"quick-opus-5.5","input":"read b.go","tools":`+tools+`}`)
	if response.Code != http.StatusOK {
		t.Fatalf("responses failed: %d %s", response.Code, response.Body.String())
	}
	var body struct {
		Output []map[string]any `json:"output"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Output) != 1 {
		t.Fatalf("expected one call item: %s", response.Body.String())
	}
	call := body.Output[0]
	if call["type"] != "function_call" || call["name"] != "read_file" || call["namespace"] != "mcp__fs__" ||
		call["call_id"] != "call_2" || call["arguments"] != `{"path":"b.go"}` {
		t.Fatalf("call must carry the namespaced identity, got %+v", call)
	}
}

func TestResponsesCustomToolGrammarInDescription(t *testing.T) {
	parsed, err := parseResponsesRequest(responsesRequest{
		Model: "quick-opus-5.5",
		Input: json.RawMessage(`"edit"`),
		Tools: []json.RawMessage{json.RawMessage(`{"type":"custom","name":"apply_patch","description":"Patch files",
			"format":{"type":"grammar","syntax":"lark","definition":"start: \"*** Begin Patch\" /.+/"}}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.request.Tools) != 1 {
		t.Fatalf("expected one tool, got %+v", parsed.request.Tools)
	}
	description := parsed.request.Tools[0].Description
	if !strings.Contains(description, "lark grammar") || !strings.Contains(description, `start: "*** Begin Patch" /.+/`) ||
		!strings.HasPrefix(description, "Patch files") {
		t.Fatalf("grammar missing from the registered description: %q", description)
	}
}

func TestAnthropicSystemTurnsFoldIntoUserTurns(t *testing.T) {
	var request anthropicRequest
	if err := json.Unmarshal([]byte(`{
		"model":"quick-opus-5.5","max_tokens":100,
		"context_management":{"edits":[]},"mcp_servers":[],"container":"c1","diagnostics":{},
		"system":[{"type":"text","text":"base","cache_control":{"type":"ephemeral"}}],
		"tools":[{"name":"read","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"},"defer_loading":true}],
		"messages":[
			{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]},
			{"role":"system","content":"stale","clear_at":"next_user_message"},
			{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"read","input":{},"cache_control":{"type":"ephemeral"}}]},
			{"role":"system","content":[
				{"type":"text","text":"note","cache_control":{"type":"ephemeral"}},
				{"type":"text","text":"<total_tokens>900 tokens left</total_tokens>"},
				{"type":"tool_addition","tool":{"definition":{"name":"grep","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"t1","content":"ok","cache_control":{"type":"ephemeral"}},
				{"type":"text","text":"go on"},
				{"type":"document","title":"spec","source":{"type":"text","media_type":"text/plain","data":"be exact"}}
			]},
			{"role":"system","content":"after"}
		]
	}`), &request); err != nil {
		t.Fatal(err)
	}
	converted, err := parseAnthropicRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	if converted.System != "base" {
		t.Fatalf("system turns must not change the system prompt, got %q", converted.System)
	}
	if len(converted.Tools) != 2 || converted.Tools[0].Name != "read" || converted.Tools[1].Name != "grep" {
		t.Fatalf("expected declared and announced tools, got %+v", converted.Tools)
	}
	if len(converted.Messages) != 3 || converted.Messages[0].Text() != "hi" {
		t.Fatalf("a cleared system turn must disappear, got %+v", converted.Messages)
	}
	var got []string
	for _, block := range converted.Messages[2].Blocks {
		if block.Type == "tool_result" {
			got = append(got, "result:"+block.ToolUseID)
			continue
		}
		got = append(got, block.Text)
	}
	want := []string{
		"result:t1",
		"<system-reminder>\nnote\n</system-reminder>",
		"go on[document: spec]\nbe exact",
		"<system-reminder>\nafter\n</system-reminder>",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("unexpected folded user turn:\n got %q\nwant %q", got, want)
	}
}

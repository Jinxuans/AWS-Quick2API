package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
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
	if body.Usage.Input != 16 || body.Usage.Output != 3 || body.Usage.Cache != 5 {
		t.Fatalf("unexpected usage: %+v", body.Usage)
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
	]`), func([]json.RawMessage) {}, map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	_, staleImages, _ := responsesInput(json.RawMessage(`[
		{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,b2xk"}]},
		{"type":"function_call","call_id":"t1","name":"read","arguments":"{}"},
		{"type":"function_call_output","call_id":"t1","output":"done"}
	]`), func([]json.RawMessage) {}, map[string]bool{})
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
	if len(parsed.request.Tools) != 1 || !parsed.custom["apply_patch"] {
		t.Fatalf("expected the custom tool to be registered, got %+v custom=%v", parsed.request.Tools, parsed.custom)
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

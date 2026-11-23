package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"quick2api/internal/chat"
	"quick2api/internal/models"
	"quick2api/internal/quick"
)

// anthropicRequest is the tolerant view of an Anthropic Messages request.
// Sampling options Quick cannot honour are accepted and ignored.
type anthropicRequest struct {
	Model         string             `json:"model"`
	MaxTokens     int                `json:"max_tokens"`
	Messages      []anthropicMessage `json:"messages"`
	System        json.RawMessage    `json:"system"`
	Tools         []anthropicTool    `json:"tools"`
	ToolChoice    json.RawMessage    `json:"tool_choice"`
	Stream        bool               `json:"stream"`
	StopSequences []string           `json:"stop_sequences"`
	Thinking      json.RawMessage    `json:"thinking"`
	OutputConfig  json.RawMessage    `json:"output_config"`
	Temperature   json.RawMessage    `json:"temperature"`
	TopP          json.RawMessage    `json:"top_p"`
	TopK          json.RawMessage    `json:"top_k"`
}

type anthropicMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type anthropicTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAnthropicError(w, http.StatusMethodNotAllowed, "invalid_request_error", "Only POST is allowed.")
		return
	}
	var request anthropicRequest
	if err := decodeJSONBody(r, s.cfg.MaxBodyBytes(), &request); err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	converted, err := parseAnthropicRequest(request)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	target, ok := models.Resolve(request.Model, anthropicEffort(request))
	if !ok {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", fmt.Sprintf("Unsupported model %q.", request.Model))
		return
	}
	modelEcho := target.RequestedModel
	if modelEcho == "" {
		modelEcho = request.Model
	}
	thinking := anthropicThinkingEnabled(request.Thinking)
	s.serveCompletion(w, r, completionOptions{
		protocol:  "anthropic",
		idPrefix:  "msg_",
		modelEcho: modelEcho,
		stream:    request.Stream,
		target:    target,
		request:   converted,
		stops:     request.StopSequences,
		newSink: func(out *sseWriter, id string, created int64, model string) turnSink {
			if request.Stream {
				return newMessagesStreamSink(out, id, model, thinking)
			}
			return newMessagesJSONSink(out.w, id, model, thinking)
		},
	})
}

// handleCountTokens estimates Anthropic's CountTokens operation. Quick's
// inspected proxy has no CountTokens endpoint, so the estimate is deliberately
// conservative and flagged in a header.
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAnthropicError(w, http.StatusMethodNotAllowed, "invalid_request_error", "Only POST is allowed.")
		return
	}
	body, err := readBody(r, s.cfg.MaxBodyBytes())
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	tokens := (len(body) + 2) / 3
	if tokens < 1 {
		tokens = 1
	}
	w.Header().Set("x-quick2api-token-count", "estimated")
	writeJSON(w, http.StatusOK, map[string]any{"input_tokens": tokens})
}

func parseAnthropicRequest(request anthropicRequest) (chat.Request, error) {
	if len(request.Messages) == 0 {
		return chat.Request{}, fmt.Errorf("messages must be a non-empty array")
	}
	out := chat.Request{
		Model:     strings.TrimSpace(request.Model),
		MaxTokens: request.MaxTokens,
		System:    anthropicSystem(request.System),
		Choice:    anthropicToolChoice(request.ToolChoice),
	}
	for _, tool := range request.Tools {
		if tool.Name == "" {
			continue
		}
		if tool.Type != "" && tool.Type != "custom" {
			// Quick's server-side tools (web search and friends) cannot be
			// executed by this client; leave them out.
			continue
		}
		schema := tool.InputSchema
		if len(schema) == 0 || !json.Valid(schema) {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out.Tools = append(out.Tools, chat.Tool{Name: tool.Name, Description: tool.Description, Schema: schema})
	}
	if len(out.Tools) == 0 && (out.Choice.Mode == chat.ChoiceRequired || out.Choice.Mode == chat.ChoiceNamed) {
		out.Choice = chat.ToolChoice{Mode: chat.ChoiceAuto}
	}
	if out.Choice.Mode == chat.ChoiceNone {
		out.Tools = nil
	}

	imageIndex := 0
	for position, message := range request.Messages {
		role := strings.ToLower(strings.TrimSpace(message.Role))
		if role != "user" && role != "assistant" {
			return chat.Request{}, fmt.Errorf("invalid message role %q", message.Role)
		}
		blocks, images, err := anthropicBlocks(role, message.Content, &imageIndex)
		if err != nil {
			return chat.Request{}, err
		}
		if position == len(request.Messages)-1 && role == "user" {
			out.Images = images
		}
		if len(blocks) == 0 {
			continue
		}
		out.Messages = append(out.Messages, chat.Message{Role: role, Blocks: blocks})
	}
	out.Messages = chat.Normalize(out.Messages)
	if len(out.Messages) == 0 {
		return chat.Request{}, fmt.Errorf("messages must contain text, images or tool results")
	}
	return out, nil
}

func anthropicSystem(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return ""
	}
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == "text" && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func anthropicBlocks(role string, raw json.RawMessage, imageIndex *int) ([]chat.Block, []chat.Image, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		if strings.TrimSpace(text) == "" {
			return nil, nil, nil
		}
		return []chat.Block{{Type: "text", Text: text}}, nil, nil
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, nil, fmt.Errorf("message content must be text or a block array")
	}
	out := make([]chat.Block, 0, len(blocks))
	var images []chat.Image
	for _, rawBlock := range blocks {
		var kind struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(rawBlock, &kind); err != nil {
			continue
		}
		switch kind.Type {
		case "text":
			var block struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(rawBlock, &block); err != nil {
				continue
			}
			if block.Text != "" {
				out = append(out, chat.Block{Type: "text", Text: block.Text})
			}
		case "image":
			image, ok := anthropicImage(rawBlock, imageIndex)
			if !ok {
				continue
			}
			images = append(images, image)
			out = append(out, chat.Block{Type: "image", Digest: chat.ImageDigest(image)})
		case "tool_use":
			if role != "assistant" {
				continue
			}
			var block struct {
				ID    string          `json:"id"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			}
			if err := json.Unmarshal(rawBlock, &block); err != nil || block.ID == "" || block.Name == "" {
				continue
			}
			input := block.Input
			if len(input) == 0 || !json.Valid(input) {
				input = json.RawMessage("{}")
			}
			out = append(out, chat.Block{Type: "tool_use", ID: block.ID, Name: block.Name, Input: input})
		case "tool_result":
			if role != "user" {
				continue
			}
			var block struct {
				ToolUseID string          `json:"tool_use_id"`
				Content   json.RawMessage `json:"content"`
				IsError   bool            `json:"is_error"`
			}
			if err := json.Unmarshal(rawBlock, &block); err != nil || block.ToolUseID == "" {
				continue
			}
			content := anthropicResultContent(block.Content, imageIndex)
			out = append(out, chat.Block{
				Type: "tool_result", ToolUseID: block.ToolUseID,
				IsError: block.IsError, Content: content,
			})
		case "thinking", "redacted_thinking":
			// Reasoning is not replayable through Quick's transport, and the
			// signatures this gateway emits carry no upstream state.
		case "document":
			out = append(out, chat.Block{Type: "text", Text: "[document omitted: Quick cloud cannot read documents]"})
		default:
			// Server-tool blocks and other first-party extensions have no
			// equivalent in this transport.
		}
	}
	return out, images, nil
}

func anthropicImage(raw json.RawMessage, index *int) (chat.Image, bool) {
	var block struct {
		Source struct {
			Type      string `json:"type"`
			MediaType string `json:"media_type"`
			Data      string `json:"data"`
			URL       string `json:"url"`
		} `json:"source"`
	}
	if err := json.Unmarshal(raw, &block); err != nil {
		return chat.Image{}, false
	}
	*index++
	switch block.Source.Type {
	case "base64":
		if block.Source.Data == "" {
			return chat.Image{}, false
		}
		data, err := base64.StdEncoding.DecodeString(block.Source.Data)
		if err != nil {
			return chat.Image{}, false
		}
		mimeType := block.Source.MediaType
		if mimeType == "" {
			mimeType = "image/png"
		}
		return chat.Image{Name: fmt.Sprintf("image-%d.png", *index), MimeType: mimeType, Data: data}, true
	case "url":
		if block.Source.URL == "" {
			return chat.Image{}, false
		}
		return chat.Image{Name: fmt.Sprintf("image-%d.png", *index), URL: block.Source.URL}, true
	default:
		return chat.Image{}, false
	}
}

// anthropicResultContent converts a tool_result's content. Images keep their
// source so the transport can upload them; other non-text blocks become a
// placeholder.
func anthropicResultContent(raw json.RawMessage, imageIndex *int) []chat.Block {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return []chat.Block{{Type: "text", Text: text}}
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil
	}
	out := make([]chat.Block, 0, len(blocks))
	for _, rawBlock := range blocks {
		var block struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(rawBlock, &block); err != nil {
			continue
		}
		switch block.Type {
		case "text":
			out = append(out, chat.Block{Type: "text", Text: block.Text})
		case "image":
			if image, ok := anthropicImage(rawBlock, imageIndex); ok {
				out = append(out, chat.Block{Type: "image", Digest: chat.ImageDigest(image), Image: &image})
				continue
			}
			out = append(out, chat.Block{Type: "text", Text: "[unreadable image omitted]"})
		default:
			out = append(out, chat.Block{Type: "text", Text: "[non-text tool output omitted]"})
		}
	}
	return out
}

func anthropicToolChoice(raw json.RawMessage) chat.ToolChoice {
	if len(raw) == 0 || string(raw) == "null" {
		return chat.ToolChoice{Mode: chat.ChoiceAuto}
	}
	var choice struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &choice); err != nil {
		return chat.ToolChoice{Mode: chat.ChoiceAuto}
	}
	switch choice.Type {
	case "none":
		return chat.ToolChoice{Mode: chat.ChoiceNone}
	case "any":
		return chat.ToolChoice{Mode: chat.ChoiceRequired}
	case "tool":
		if choice.Name != "" {
			return chat.ToolChoice{Mode: chat.ChoiceNamed, Name: choice.Name}
		}
	}
	return chat.ToolChoice{Mode: chat.ChoiceAuto}
}

func anthropicEffort(request anthropicRequest) string {
	if len(request.OutputConfig) > 0 {
		var config struct {
			Effort string `json:"effort"`
		}
		if err := json.Unmarshal(request.OutputConfig, &config); err == nil && config.Effort != "" {
			if normalized, ok := models.NormalizeReasoningEffort(config.Effort); ok {
				return normalized
			}
		}
	}
	if len(request.Thinking) > 0 {
		var thinking struct {
			BudgetTokens int `json:"budget_tokens"`
		}
		if err := json.Unmarshal(request.Thinking, &thinking); err == nil && thinking.BudgetTokens > 0 {
			return models.BudgetToEffort(thinking.BudgetTokens)
		}
	}
	return ""
}

// unsignedReasoningMarker stands in for the thinking signature (Anthropic) and
// encrypted_content (Responses) that Quick never provides. Clients store and
// replay it verbatim; it is opaque base64 so their format checks pass, and
// replayed reasoning is dropped on input either way.
const unsignedReasoningMarker = "cXVpY2syYXBpOnVuc2lnbmVkLXJlYXNvbmluZzp2MQ=="

// anthropicThinkingEnabled reports whether the request asked to see thinking;
// clients that did not ask must not receive thinking blocks they cannot parse.
func anthropicThinkingEnabled(raw json.RawMessage) bool {
	var thinking struct {
		Type string `json:"type"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &thinking) != nil {
		return false
	}
	return thinking.Type == "enabled" || thinking.Type == "adaptive"
}

// messagesStreamSink renders Anthropic Messages SSE events.
type messagesStreamSink struct {
	out          *sseWriter
	id           string
	model        string
	thinking     bool
	message      bool
	textOpen     bool
	thinkingOpen bool
	index        int
	usage        *quick.TurnUsage
	finished     bool
}

func newMessagesStreamSink(out *sseWriter, id, model string, thinking bool) *messagesStreamSink {
	return &messagesStreamSink{out: out, id: id, model: model, thinking: thinking}
}

func (m *messagesStreamSink) Emitted() bool { return m.out.emitted }

func (m *messagesStreamSink) startMessage() {
	if m.message {
		return
	}
	m.message = true
	m.out.event("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": m.id, "type": "message", "role": "assistant", "model": m.model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 0, "output_tokens": 0},
		},
	})
}

func (m *messagesStreamSink) Text(delta string) {
	m.startMessage()
	m.closeThinking()
	if !m.textOpen {
		m.textOpen = true
		m.out.event("content_block_start", map[string]any{
			"type": "content_block_start", "index": m.index,
			"content_block": map[string]any{"type": "text", "text": ""},
		})
	}
	m.out.event("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": m.index,
		"delta": map[string]any{"type": "text_delta", "text": delta},
	})
}

func (m *messagesStreamSink) Thinking(delta string) {
	if !m.thinking {
		return
	}
	m.startMessage()
	m.closeText()
	if !m.thinkingOpen {
		m.thinkingOpen = true
		m.out.event("content_block_start", map[string]any{
			"type": "content_block_start", "index": m.index,
			"content_block": map[string]any{"type": "thinking", "thinking": ""},
		})
	}
	m.out.event("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": m.index,
		"delta": map[string]any{"type": "thinking_delta", "thinking": delta},
	})
}

// closeThinking ends the open thinking block. Anthropic delivers a block's
// signature as its last delta, so it precedes the stop.
func (m *messagesStreamSink) closeThinking() {
	if !m.thinkingOpen {
		return
	}
	m.thinkingOpen = false
	m.out.event("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": m.index,
		"delta": map[string]any{"type": "signature_delta", "signature": unsignedReasoningMarker},
	})
	m.out.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": m.index})
	m.index++
}

func (m *messagesStreamSink) Tool(tool *quick.ToolUse) {
	if tool == nil {
		return
	}
	m.startMessage()
	m.closeThinking()
	m.closeText()
	index := m.index
	m.out.event("content_block_start", map[string]any{
		"type": "content_block_start", "index": index,
		"content_block": map[string]any{
			"type": "tool_use", "id": tool.ID, "name": tool.Name, "input": map[string]any{},
		},
	})
	m.out.event("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": index,
		"delta": map[string]any{"type": "input_json_delta", "partial_json": string(tool.Input)},
	})
	m.out.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": index})
	m.index++
}

func (m *messagesStreamSink) closeText() {
	if !m.textOpen {
		return
	}
	m.textOpen = false
	m.out.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": m.index})
	m.index++
}

func (m *messagesStreamSink) Usage(usage *quick.TurnUsage) { m.usage = usage }

func (m *messagesStreamSink) KeepAlive() { m.out.comment("keep-alive") }

func (m *messagesStreamSink) Finish(reason string) {
	m.startMessage()
	m.closeThinking()
	m.closeText()
	m.out.event("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": anthropicStopReason(reason), "stop_sequence": nil},
		"usage": anthropicUsage(m.usage),
	})
	m.out.event("message_stop", map[string]any{"type": "message_stop"})
}

func (m *messagesStreamSink) Fail(status int, code, message string) {
	if !m.out.started {
		writeAnthropicError(m.out.w, status, anthropicErrorType(status), message)
		return
	}
	m.out.event("error", map[string]any{
		"type":  "error",
		"error": map[string]any{"type": anthropicErrorType(status), "message": message},
	})
}

// messagesJSONSink assembles one complete Messages response.
type messagesJSONSink struct {
	w        http.ResponseWriter
	id       string
	model    string
	thinking bool
	parts    replyParts
	usage    *quick.TurnUsage
}

func newMessagesJSONSink(w http.ResponseWriter, id, model string, thinking bool) *messagesJSONSink {
	return &messagesJSONSink{w: w, id: id, model: model, thinking: thinking}
}

func (m *messagesJSONSink) Emitted() bool                { return false }
func (m *messagesJSONSink) Text(delta string)            { m.parts.text("text", delta) }
func (m *messagesJSONSink) KeepAlive()                   {}
func (m *messagesJSONSink) Usage(usage *quick.TurnUsage) { m.usage = usage }

func (m *messagesJSONSink) Thinking(delta string) {
	if m.thinking {
		m.parts.text("thinking", delta)
	}
}

func (m *messagesJSONSink) Tool(tool *quick.ToolUse) {
	if tool != nil {
		m.parts.tool(*tool)
	}
}

func (m *messagesJSONSink) Finish(reason string) {
	content := make([]any, 0, len(m.parts))
	for _, part := range m.parts {
		switch part.kind {
		case "thinking":
			content = append(content, map[string]any{
				"type": "thinking", "thinking": part.buffer.String(), "signature": unsignedReasoningMarker,
			})
		case "text":
			content = append(content, map[string]any{"type": "text", "text": part.buffer.String()})
		case "tool":
			input := part.call.Input
			if len(input) == 0 {
				input = json.RawMessage("{}")
			}
			content = append(content, map[string]any{
				"type": "tool_use", "id": part.call.ID, "name": part.call.Name, "input": input,
			})
		}
	}
	writeJSON(m.w, http.StatusOK, map[string]any{
		"id": m.id, "type": "message", "role": "assistant", "model": m.model,
		"content":       content,
		"stop_reason":   anthropicStopReason(reason),
		"stop_sequence": nil,
		"usage":         anthropicUsage(m.usage),
	})
}

func (m *messagesJSONSink) Fail(status int, code, message string) {
	writeAnthropicError(m.w, status, anthropicErrorType(status), message)
}

// replyParts keeps a non-streamed reply's text, thinking and tool calls in the
// order they arrived, so a JSON body matches what the stream would have shown.
type replyParts []*replyPart

type replyPart struct {
	kind   string // "text", "thinking" or "tool"
	buffer strings.Builder
	call   quick.ToolUse
}

// text appends a delta, extending the last part when it is of the same kind.
func (p *replyParts) text(kind, delta string) {
	if n := len(*p); n > 0 && (*p)[n-1].kind == kind {
		(*p)[n-1].buffer.WriteString(delta)
		return
	}
	part := &replyPart{kind: kind}
	part.buffer.WriteString(delta)
	*p = append(*p, part)
}

func (p *replyParts) tool(call quick.ToolUse) {
	*p = append(*p, &replyPart{kind: "tool", call: call})
}

func anthropicStopReason(reason string) string {
	switch reason {
	case "tool_calls":
		return "tool_use"
	case "stop_sequence":
		return "stop_sequence"
	default:
		return "end_turn"
	}
}

func anthropicUsage(usage *quick.TurnUsage) map[string]any {
	if usage == nil {
		return map[string]any{"input_tokens": 0, "output_tokens": 0}
	}
	report := map[string]any{
		"input_tokens":  usage.InputTokens + usage.CacheReadTokens + usage.CacheWriteTokens,
		"output_tokens": usage.OutputTokens,
	}
	if usage.CacheReadTokens > 0 {
		report["cache_read_input_tokens"] = usage.CacheReadTokens
	}
	if usage.CacheWriteTokens > 0 {
		report["cache_creation_input_tokens"] = usage.CacheWriteTokens
	}
	return report
}

func anthropicErrorType(status int) string {
	switch {
	case status == http.StatusBadRequest:
		return "invalid_request_error"
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status == http.StatusRequestEntityTooLarge:
		return "request_too_large"
	default:
		return "api_error"
	}
}

func writeAnthropicError(w http.ResponseWriter, status int, kind, message string) {
	writeJSON(w, status, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": kind, "message": message},
	})
}

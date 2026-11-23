package server

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"quick2api/internal/chat"
	"quick2api/internal/models"
	"quick2api/internal/quick"
)

// responsesRequest is the tolerant view of an OpenAI Responses request.
type responsesRequest struct {
	Model           string            `json:"model"`
	Input           json.RawMessage   `json:"input"`
	Instructions    *string           `json:"instructions"`
	Tools           []json.RawMessage `json:"tools"`
	ToolChoice      json.RawMessage   `json:"tool_choice"`
	Stream          bool              `json:"stream"`
	MaxOutputTokens *int              `json:"max_output_tokens"`
	Reasoning       *struct {
		Effort  string `json:"effort"`
		Summary string `json:"summary"`
	} `json:"reasoning"`
	Include []string `json:"include"`
	Text    *struct {
		Format json.RawMessage `json:"format"`
	} `json:"text"`
	Temperature        *float64        `json:"temperature"`
	TopP               *float64        `json:"top_p"`
	ParallelToolCalls  *bool           `json:"parallel_tool_calls"`
	Metadata           json.RawMessage `json:"metadata"`
	User               string          `json:"user"`
	PreviousResponseID string          `json:"previous_response_id"`
	Conversation       json.RawMessage `json:"conversation"`
	Prompt             json.RawMessage `json:"prompt"`
}

type responsesParsed struct {
	request chat.Request
	effort  string
	stream  bool
	custom  map[string]bool
	echo    map[string]any
	// reasoning: the client asked for reasoning summaries; encrypted: it also
	// wants encrypted_content so it can replay the items statelessly.
	reasoning bool
	encrypted bool
}

func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var request responsesRequest
	if err := decodeJSONBody(r, s.cfg.MaxBodyBytes(), &request); err != nil {
		writeBodyError(w, err)
		return
	}
	for field, value := range map[string]json.RawMessage{
		"previous_response_id": rawString(request.PreviousResponseID),
		"conversation":         request.Conversation,
		"prompt":               request.Prompt,
	} {
		if len(value) > 0 && string(value) != "null" && string(value) != `""` {
			writeOpenAIError(w, http.StatusBadRequest, "unsupported_parameter", "invalid_request_error",
				fmt.Sprintf("%s requires server-side state, which Quick2API does not store; send the full input instead", field))
			return
		}
	}
	parsed, err := parseResponsesRequest(request)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	target, ok := models.Resolve(request.Model, parsed.effort)
	if !ok {
		writeOpenAIError(w, http.StatusBadRequest, "model_not_found", "invalid_request_error", fmt.Sprintf("Unsupported model %q.", request.Model))
		return
	}
	modelEcho := target.RequestedModel
	if modelEcho == "" {
		modelEcho = request.Model
	}
	s.serveCompletion(w, r, completionOptions{
		protocol:  "responses",
		idPrefix:  "resp_",
		modelEcho: modelEcho,
		stream:    parsed.stream,
		target:    target,
		request:   parsed.request,
		stops:     nil,
		newSink: func(out *sseWriter, id string, created int64, model string) turnSink {
			if parsed.stream {
				return newResponsesStreamSink(out, id, created, model, parsed)
			}
			return newResponsesJSONSink(out.w, id, created, model, parsed)
		},
	})
}

func rawAny(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	return value
}

func rawString(value string) json.RawMessage {
	if value == "" {
		return nil
	}
	encoded, _ := json.Marshal(value)
	return encoded
}

func parseResponsesRequest(request responsesRequest) (responsesParsed, error) {
	parsed := responsesParsed{
		stream: request.Stream,
		custom: make(map[string]bool),
		echo:   map[string]any{},
	}
	if request.Reasoning != nil {
		parsed.effort = request.Reasoning.Effort
		summary := strings.TrimSpace(request.Reasoning.Summary)
		parsed.reasoning = summary != "" && summary != "none"
	}
	for _, field := range request.Include {
		if field == "reasoning.encrypted_content" {
			parsed.encrypted = parsed.reasoning
		}
	}
	parsed.request = chat.Request{Model: strings.TrimSpace(request.Model)}
	if request.MaxOutputTokens != nil && *request.MaxOutputTokens > 0 {
		parsed.request.MaxTokens = *request.MaxOutputTokens
	}

	system := ""
	if request.Instructions != nil {
		system = *request.Instructions
	}
	if request.Text != nil {
		if directive := responsesFormatDirective(request.Text.Format); directive != "" {
			system = strings.TrimSpace(system + "\n\n" + directive)
		}
	}

	var tools []chat.Tool
	seenTools := make(map[string]bool)
	addTools := func(raws []json.RawMessage) {
		for _, raw := range raws {
			tool, freeform, ok := responsesTool(raw)
			if !ok || seenTools[tool.Name] {
				continue
			}
			seenTools[tool.Name] = true
			tools = append(tools, tool)
			if freeform {
				parsed.custom[tool.Name] = true
			}
		}
	}
	addTools(request.Tools)

	messages, images, customErr := responsesInput(request.Input, addTools, parsed.custom)
	if customErr != nil {
		return responsesParsed{}, customErr
	}
	parsed.request.System = system
	parsed.request.Messages = chat.Normalize(messages)
	parsed.request.Images = images
	parsed.request.Tools = tools
	parsed.request.Choice = responsesToolChoice(request.ToolChoice)
	if len(tools) == 0 && (parsed.request.Choice.Mode == chat.ChoiceRequired || parsed.request.Choice.Mode == chat.ChoiceNamed) {
		parsed.request.Choice = chat.ToolChoice{Mode: chat.ChoiceAuto}
	}
	if parsed.request.Choice.Mode == chat.ChoiceNone {
		parsed.request.Tools = nil
	}
	if len(parsed.request.Messages) == 0 {
		return responsesParsed{}, fmt.Errorf("input must contain at least one user or assistant turn")
	}

	for key, value := range map[string]any{
		"instructions":        request.Instructions,
		"max_output_tokens":   request.MaxOutputTokens,
		"parallel_tool_calls": request.ParallelToolCalls,
		"reasoning":           request.Reasoning,
		"text":                request.Text,
		"temperature":         request.Temperature,
		"top_p":               request.TopP,
		"tool_choice":         rawAny(request.ToolChoice),
		"tools":               request.Tools,
		"metadata":            rawAny(request.Metadata),
		"user":                request.User,
	} {
		parsed.echo[key] = value
	}
	return parsed, nil
}

// responsesInput converts input items into messages. Tools delivered through an
// `additional_tools` item are registered through addTools.
func responsesInput(raw json.RawMessage, addTools func([]json.RawMessage), custom map[string]bool) ([]chat.Message, []chat.Image, error) {
	if len(raw) == 0 {
		return nil, nil, fmt.Errorf("input is required")
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		if strings.TrimSpace(text) == "" {
			return nil, nil, fmt.Errorf("input must not be empty")
		}
		return []chat.Message{{Role: "user", Blocks: []chat.Block{{Type: "text", Text: text}}}}, nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, nil, fmt.Errorf("input must be a string or an array of items")
	}
	messages := make([]chat.Message, 0, len(items))
	var lastUserImages []chat.Image
	imageIndex := 0
	for _, rawItem := range items {
		var item struct {
			Type      string            `json:"type"`
			Role      string            `json:"role"`
			Content   json.RawMessage   `json:"content"`
			Name      string            `json:"name"`
			CallID    string            `json:"call_id"`
			ID        string            `json:"id"`
			Input     json.RawMessage   `json:"input"`
			Output    json.RawMessage   `json:"output"`
			Arguments json.RawMessage   `json:"arguments"`
			Tools     []json.RawMessage `json:"tools"`
		}
		if err := json.Unmarshal(rawItem, &item); err != nil {
			continue
		}
		switch item.Type {
		case "additional_tools":
			addTools(item.Tools)
		case "message", "":
			role := strings.ToLower(strings.TrimSpace(item.Role))
			if role == "" {
				continue
			}
			blocks, images := responsesContent(item.Content, &imageIndex)
			if len(blocks) == 0 {
				continue
			}
			if role == "system" || role == "developer" {
				var parts []string
				for _, block := range blocks {
					if block.Type == "text" && block.Text != "" {
						parts = append(parts, block.Text)
					}
				}
				if len(parts) > 0 {
					messages = append(messages, chat.Message{Role: "user", Blocks: []chat.Block{{
						Type: "text", Text: "<system-reminder>\n" + strings.Join(parts, "\n\n") + "\n</system-reminder>",
					}}})
				}
				continue
			}
			if role != "user" && role != "assistant" {
				continue
			}
			messages = append(messages, chat.Message{Role: role, Blocks: blocks})
			// Only a user turn that is still the latest one uploads images; a
			// later assistant item means that turn already ran.
			if role == "assistant" {
				lastUserImages = nil
			} else if len(images) > 0 {
				lastUserImages = images
			}
		case "function_call", "custom_tool_call":
			name := strings.TrimSpace(item.Name)
			callID := firstNonEmpty(item.CallID, item.ID)
			if name == "" || callID == "" {
				continue
			}
			var input json.RawMessage
			if item.Type == "custom_tool_call" {
				var rawInput string
				if err := json.Unmarshal(item.Input, &rawInput); err != nil {
					rawInput = strings.Trim(string(item.Input), `"`)
				}
				encoded, _ := json.Marshal(map[string]any{"input": rawInput})
				input = encoded
				custom[name] = true
			} else if len(item.Arguments) > 0 && string(item.Arguments) != "null" {
				input = functionArguments(item.Arguments)
			} else {
				input = json.RawMessage("{}")
			}
			if !json.Valid(input) {
				input = json.RawMessage("{}")
			}
			messages = append(messages, chat.Message{Role: "assistant", Blocks: []chat.Block{{
				Type: "tool_use", ID: callID, Name: name, Input: input,
			}}})
			lastUserImages = nil
		case "function_call_output", "custom_tool_call_output":
			callID := firstNonEmpty(item.CallID, item.ID)
			if callID == "" {
				continue
			}
			content := responsesOutput(item.Output, &imageIndex)
			messages = append(messages, chat.Message{Role: "user", Blocks: []chat.Block{{
				Type: "tool_result", ToolUseID: callID, Content: content,
			}}})
		case "reasoning":
			// Reasoning is not replayable through Quick's transport, and the
			// encrypted_content this gateway emits carries no upstream state.
		case "item_reference":
			return nil, nil, fmt.Errorf("item_reference requires server-side state; send the full input instead")
		}
	}
	return messages, lastUserImages, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// functionArguments accepts both the string form (Responses) and a raw object.
func functionArguments(raw json.RawMessage) json.RawMessage {
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		raw = json.RawMessage(text)
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		return json.RawMessage("{}")
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		return json.RawMessage("{}")
	}
	return encoded
}

func responsesContent(raw json.RawMessage, imageIndex *int) ([]chat.Block, []chat.Image) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		if strings.TrimSpace(text) == "" {
			return nil, nil
		}
		return []chat.Block{{Type: "text", Text: text}}, nil
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, nil
	}
	blocks := make([]chat.Block, 0, len(parts))
	var images []chat.Image
	for _, rawPart := range parts {
		var part struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Refusal  string          `json:"refusal"`
			ImageURL json.RawMessage `json:"image_url"`
			URL      string          `json:"url"`
			Filename string          `json:"filename"`
		}
		if err := json.Unmarshal(rawPart, &part); err != nil {
			continue
		}
		switch part.Type {
		case "input_text", "output_text", "text", "summary_text":
			if part.Text != "" {
				blocks = append(blocks, chat.Block{Type: "text", Text: part.Text})
			}
		case "refusal":
			if part.Refusal != "" {
				blocks = append(blocks, chat.Block{Type: "text", Text: part.Refusal})
			}
		case "input_image", "image_url":
			url := responsesImageURL(part.ImageURL, part.URL)
			if image, ok := responsesImage(url, imageIndex); ok {
				images = append(images, image)
				blocks = append(blocks, chat.Block{Type: "image", Digest: chat.ImageDigest(image)})
			}
		case "input_file":
			name := part.Filename
			if name == "" {
				name = "file"
			}
			blocks = append(blocks, chat.Block{Type: "text", Text: "[file omitted: Quick cloud cannot read " + name + "]"})
		}
	}
	return blocks, images
}

func responsesImageURL(raw json.RawMessage, fallback string) string {
	if len(raw) > 0 && string(raw) != "null" {
		var value string
		if err := json.Unmarshal(raw, &value); err == nil && value != "" {
			return value
		}
		var object struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(raw, &object); err == nil && object.URL != "" {
			return object.URL
		}
	}
	return fallback
}

func responsesImage(url string, index *int) (chat.Image, bool) {
	if url == "" {
		return chat.Image{}, false
	}
	*index++
	name := fmt.Sprintf("image-%d.png", *index)
	if strings.HasPrefix(url, "data:") {
		comma := strings.IndexByte(url, ',')
		if comma < 0 {
			return chat.Image{}, false
		}
		meta := url[5:comma]
		mimeType := "image/png"
		if semi := strings.IndexByte(meta, ';'); semi > 0 {
			mimeType = meta[:semi]
		}
		data, err := base64.StdEncoding.DecodeString(url[comma+1:])
		if err != nil {
			return chat.Image{}, false
		}
		return chat.Image{Name: name, MimeType: mimeType, Data: data}, true
	}
	if strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://") {
		return chat.Image{Name: name, URL: url}, true
	}
	return chat.Image{}, false
}

// responsesOutput converts a tool call output. Images keep their source so the
// transport can upload them; other non-text parts become a placeholder.
func responsesOutput(raw json.RawMessage, imageIndex *int) []chat.Block {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return []chat.Block{{Type: "text", Text: text}}
	}
	var parts []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		ImageURL json.RawMessage `json:"image_url"`
		URL      string          `json:"url"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil
	}
	blocks := make([]chat.Block, 0, len(parts))
	for _, part := range parts {
		switch part.Type {
		case "input_text", "output_text", "text":
			blocks = append(blocks, chat.Block{Type: "text", Text: part.Text})
		case "input_image", "image_url":
			if image, ok := responsesImage(responsesImageURL(part.ImageURL, part.URL), imageIndex); ok {
				blocks = append(blocks, chat.Block{Type: "image", Digest: chat.ImageDigest(image), Image: &image})
				continue
			}
			blocks = append(blocks, chat.Block{Type: "text", Text: "[unreadable image omitted]"})
		default:
			blocks = append(blocks, chat.Block{Type: "text", Text: "[non-text tool output omitted]"})
		}
	}
	return blocks
}

func responsesTool(raw json.RawMessage) (chat.Tool, bool, bool) {
	var tool struct {
		Type        string          `json:"type"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	}
	if err := json.Unmarshal(raw, &tool); err != nil || strings.TrimSpace(tool.Name) == "" {
		return chat.Tool{}, false, false
	}
	switch tool.Type {
	case "function":
		schema := tool.Parameters
		if len(schema) == 0 || !json.Valid(schema) {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		return chat.Tool{Name: tool.Name, Description: tool.Description, Schema: schema}, false, true
	case "custom":
		schema := json.RawMessage(`{"type":"object","properties":{"input":{"type":"string","description":"Raw tool input as plain text"}},"required":["input"]}`)
		description := tool.Description
		if !strings.Contains(description, "plain text") {
			description = strings.TrimSpace(description + "\nPut the raw tool input in the `input` string as plain text, not JSON-encoded.")
		}
		return chat.Tool{Name: tool.Name, Description: description, Schema: schema}, true, true
	default:
		// Hosted tools (web search, image generation, shell, ...) are executed
		// by OpenAI, not by this gateway.
		return chat.Tool{}, false, false
	}
}

func responsesToolChoice(raw json.RawMessage) chat.ToolChoice {
	if len(raw) == 0 || string(raw) == "null" {
		return chat.ToolChoice{Mode: chat.ChoiceAuto}
	}
	var mode string
	if err := json.Unmarshal(raw, &mode); err == nil {
		switch strings.ToLower(strings.TrimSpace(mode)) {
		case "none":
			return chat.ToolChoice{Mode: chat.ChoiceNone}
		case "required":
			return chat.ToolChoice{Mode: chat.ChoiceRequired}
		default:
			return chat.ToolChoice{Mode: chat.ChoiceAuto}
		}
	}
	var object struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &object); err == nil {
		if object.Type == "function" && object.Name != "" {
			return chat.ToolChoice{Mode: chat.ChoiceNamed, Name: object.Name}
		}
		if object.Type == "custom" && object.Name != "" {
			return chat.ToolChoice{Mode: chat.ChoiceNamed, Name: object.Name}
		}
	}
	return chat.ToolChoice{Mode: chat.ChoiceAuto}
}

func responsesFormatDirective(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var format struct {
		Type   string          `json:"type"`
		Schema json.RawMessage `json:"schema"`
	}
	if err := json.Unmarshal(raw, &format); err != nil {
		return ""
	}
	switch format.Type {
	case "json_object":
		return "[Output Format] Respond with a single valid JSON object only, with no surrounding markdown code fences or extra commentary."
	case "json_schema":
		return fmt.Sprintf("[Output Format] Respond with a single valid JSON value strictly conforming to this JSON Schema, with no surrounding markdown fences or extra commentary:\n%s", string(format.Schema))
	default:
		return ""
	}
}

func responseID(prefix string) string {
	var buffer [12]byte
	_, _ = rand.Read(buffer[:])
	return prefix + hex.EncodeToString(buffer[:])
}

func responsesUsage(usage *quick.TurnUsage) map[string]any {
	if usage == nil {
		return map[string]any{
			"input_tokens": 0, "output_tokens": 0, "total_tokens": 0,
			"input_tokens_details": map[string]any{"cached_tokens": 0},
		}
	}
	input := usage.InputTokens + usage.CacheReadTokens + usage.CacheWriteTokens
	report := map[string]any{
		"input_tokens":  input,
		"output_tokens": usage.OutputTokens,
		"total_tokens":  input + usage.OutputTokens,
		"input_tokens_details": map[string]any{
			"cached_tokens": usage.CacheReadTokens,
		},
	}
	return report
}

func responsesObject(id, model string, created int64, status string, outputs []any, usage *quick.TurnUsage, echo map[string]any) map[string]any {
	response := map[string]any{
		"id":                  id,
		"object":              "response",
		"created_at":          created,
		"status":              status,
		"model":               model,
		"output":              outputs,
		"error":               nil,
		"incomplete_details":  nil,
		"parallel_tool_calls": true,
		"tool_choice":         "auto",
		"tools":               []any{},
		"instructions":        nil,
		"max_output_tokens":   nil,
		"temperature":         1.0,
		"top_p":               1.0,
		"text":                map[string]any{"format": map[string]any{"type": "text"}},
		"metadata":            map[string]any{},
		"user":                nil,
	}
	for key, value := range echo {
		response[key] = value
	}
	if status == "completed" {
		response["usage"] = responsesUsage(usage)
	}
	return response
}

// responsesStreamSink renders the Responses event stream.
type responsesStreamSink struct {
	out         *sseWriter
	id          string
	created     int64
	model       string
	custom      map[string]bool
	echo        map[string]any
	reasoning   bool
	encrypted   bool
	started     bool
	messageID   string
	messageAt   int
	messageOpen bool
	text        strings.Builder
	thinkID     string
	thinkAt     int
	thinkOpen   bool
	thinkText   strings.Builder
	outputs     []any
	outputIndex int
	usage       *quick.TurnUsage
	sequence    int
}

// emit writes one Responses event with the sequence number the protocol
// expects; every streamed payload carries it.
func (r *responsesStreamSink) emit(name string, payload map[string]any) {
	r.sequence++
	payload["type"] = name
	payload["sequence_number"] = r.sequence
	r.out.event(name, payload)
}

func newResponsesStreamSink(out *sseWriter, id string, created int64, model string, parsed responsesParsed) *responsesStreamSink {
	return &responsesStreamSink{
		out: out, id: id, created: created, model: model, custom: parsed.custom, echo: parsed.echo,
		reasoning: parsed.reasoning, encrypted: parsed.encrypted,
	}
}

func (r *responsesStreamSink) Emitted() bool { return r.out.emitted }

func (r *responsesStreamSink) ensure() {
	if r.started {
		return
	}
	r.started = true
	r.emit("response.created", map[string]any{
		"type":     "response.created",
		"response": responsesObject(r.id, r.model, r.created, "in_progress", []any{}, nil, r.echo),
	})
}

func (r *responsesStreamSink) openMessage() {
	if r.messageOpen {
		return
	}
	r.messageOpen = true
	r.messageID = responseID("msg_")
	r.messageAt = r.outputIndex
	r.text.Reset()
	r.emit("response.output_item.added", map[string]any{
		"type": "response.output_item.added", "output_index": r.messageAt,
		"item": map[string]any{
			"type": "message", "id": r.messageID, "status": "in_progress",
			"role": "assistant", "content": []any{},
		},
	})
	r.emit("response.content_part.added", map[string]any{
		"type": "response.content_part.added", "item_id": r.messageID,
		"output_index": r.messageAt, "content_index": 0,
		"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
	})
}

func (r *responsesStreamSink) closeMessage() {
	if !r.messageOpen {
		return
	}
	r.messageOpen = false
	text := r.text.String()
	r.emit("response.output_text.done", map[string]any{
		"type": "response.output_text.done", "item_id": r.messageID,
		"output_index": r.messageAt, "content_index": 0, "text": text,
	})
	r.emit("response.content_part.done", map[string]any{
		"type": "response.content_part.done", "item_id": r.messageID,
		"output_index": r.messageAt, "content_index": 0,
		"part": map[string]any{"type": "output_text", "text": text, "annotations": []any{}},
	})
	r.emit("response.output_item.done", map[string]any{
		"type": "response.output_item.done", "output_index": r.messageAt,
		"item": map[string]any{
			"type": "message", "id": r.messageID, "status": "completed",
			"role":    "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}},
		},
	})
	r.outputs = append(r.outputs, map[string]any{
		"type": "message", "id": r.messageID, "status": "completed",
		"role":    "assistant",
		"content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}},
	})
	r.outputIndex = r.messageAt + 1
}

func (r *responsesStreamSink) Text(delta string) {
	r.ensure()
	r.closeReasoning()
	r.openMessage()
	r.text.WriteString(delta)
	r.emit("response.output_text.delta", map[string]any{
		"type": "response.output_text.delta", "item_id": r.messageID,
		"output_index": r.messageAt, "content_index": 0, "delta": delta,
	})
}

// Thinking streams reasoning as a summary_text part: Quick's thinking is
// plain text, which is what Codex renders from reasoning summaries.
func (r *responsesStreamSink) Thinking(delta string) {
	if !r.reasoning {
		return
	}
	r.ensure()
	r.closeMessage()
	if !r.thinkOpen {
		r.thinkOpen = true
		r.thinkID = responseID("rs_")
		r.thinkAt = r.outputIndex
		r.thinkText.Reset()
		r.emit("response.output_item.added", map[string]any{
			"output_index": r.thinkAt,
			"item":         map[string]any{"type": "reasoning", "id": r.thinkID, "summary": []any{}},
		})
		r.emit("response.reasoning_summary_part.added", map[string]any{
			"item_id": r.thinkID, "output_index": r.thinkAt, "summary_index": 0,
			"part": map[string]any{"type": "summary_text", "text": ""},
		})
	}
	r.thinkText.WriteString(delta)
	r.emit("response.reasoning_summary_text.delta", map[string]any{
		"item_id": r.thinkID, "output_index": r.thinkAt, "summary_index": 0, "delta": delta,
	})
}

func (r *responsesStreamSink) closeReasoning() {
	if !r.thinkOpen {
		return
	}
	r.thinkOpen = false
	text := r.thinkText.String()
	r.emit("response.reasoning_summary_text.done", map[string]any{
		"item_id": r.thinkID, "output_index": r.thinkAt, "summary_index": 0, "text": text,
	})
	r.emit("response.reasoning_summary_part.done", map[string]any{
		"item_id": r.thinkID, "output_index": r.thinkAt, "summary_index": 0,
		"part": map[string]any{"type": "summary_text", "text": text},
	})
	item := reasoningItem(r.thinkID, text, r.encrypted)
	r.emit("response.output_item.done", map[string]any{"output_index": r.thinkAt, "item": item})
	r.outputs = append(r.outputs, item)
	r.outputIndex = r.thinkAt + 1
}

func reasoningItem(id, text string, encrypted bool) map[string]any {
	item := map[string]any{
		"type": "reasoning", "id": id,
		"summary": []any{map[string]any{"type": "summary_text", "text": text}},
	}
	if encrypted {
		item["encrypted_content"] = unsignedReasoningMarker
	}
	return item
}

func (r *responsesStreamSink) Tool(tool *quick.ToolUse) {
	if tool == nil {
		return
	}
	r.ensure()
	r.closeReasoning()
	r.closeMessage()
	index := r.outputIndex
	if r.custom[tool.Name] {
		input := customToolInput(tool.Input)
		itemID := responseID("ctc_")
		item := map[string]any{
			"type": "custom_tool_call", "id": itemID, "call_id": tool.ID,
			"name": tool.Name, "input": input, "status": "in_progress",
		}
		r.emit("response.output_item.added", map[string]any{
			"type": "response.output_item.added", "output_index": index, "item": item,
		})
		item["status"] = "completed"
		r.emit("response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": index, "item": item,
		})
		r.outputs = append(r.outputs, item)
		r.outputIndex = index + 1
		return
	}
	itemID := responseID("fc_")
	arguments := string(tool.Input)
	if arguments == "" {
		arguments = "{}"
	}
	item := map[string]any{
		"type": "function_call", "id": itemID, "call_id": tool.ID,
		"name": tool.Name, "arguments": "", "status": "in_progress",
	}
	r.emit("response.output_item.added", map[string]any{
		"type": "response.output_item.added", "output_index": index, "item": item,
	})
	r.emit("response.function_call_arguments.delta", map[string]any{
		"type": "response.function_call_arguments.delta", "item_id": itemID,
		"output_index": index, "delta": arguments,
	})
	r.emit("response.function_call_arguments.done", map[string]any{
		"type": "response.function_call_arguments.done", "item_id": itemID,
		"output_index": index, "arguments": arguments,
	})
	item["arguments"] = arguments
	item["status"] = "completed"
	r.emit("response.output_item.done", map[string]any{
		"type": "response.output_item.done", "output_index": index, "item": item,
	})
	r.outputs = append(r.outputs, item)
	r.outputIndex = index + 1
}

func (r *responsesStreamSink) Usage(usage *quick.TurnUsage) { r.usage = usage }

func (r *responsesStreamSink) KeepAlive() { r.out.comment("keep-alive") }

func (r *responsesStreamSink) Finish(reason string) {
	r.ensure()
	r.closeReasoning()
	r.closeMessage()
	status := "completed"
	if reason == "content_filter" {
		status = "incomplete"
	}
	r.emit("response.completed", map[string]any{
		"type":     "response.completed",
		"response": responsesObject(r.id, r.model, r.created, status, r.outputs, r.usage, r.echo),
	})
}

func (r *responsesStreamSink) Fail(status int, code, message string) {
	if !r.out.started {
		writeOpenAIError(r.out.w, status, code, "api_error", message)
		return
	}
	r.emit("error", map[string]any{
		"type": "error", "code": code, "message": message, "param": nil,
	})
}

// responsesJSONSink assembles one complete Responses object.
type responsesJSONSink struct {
	w         http.ResponseWriter
	id        string
	created   int64
	model     string
	custom    map[string]bool
	echo      map[string]any
	reasoning bool
	encrypted bool
	parts     replyParts
	usage     *quick.TurnUsage
}

func newResponsesJSONSink(w http.ResponseWriter, id string, created int64, model string, parsed responsesParsed) *responsesJSONSink {
	return &responsesJSONSink{
		w: w, id: id, created: created, model: model, custom: parsed.custom, echo: parsed.echo,
		reasoning: parsed.reasoning, encrypted: parsed.encrypted,
	}
}

func (r *responsesJSONSink) Emitted() bool                { return false }
func (r *responsesJSONSink) Text(delta string)            { r.parts.text("text", delta) }
func (r *responsesJSONSink) KeepAlive()                   {}
func (r *responsesJSONSink) Usage(usage *quick.TurnUsage) { r.usage = usage }

func (r *responsesJSONSink) Thinking(delta string) {
	if r.reasoning {
		r.parts.text("thinking", delta)
	}
}

func (r *responsesJSONSink) Tool(tool *quick.ToolUse) {
	if tool != nil {
		r.parts.tool(*tool)
	}
}

func (r *responsesJSONSink) Finish(reason string) {
	outputs := make([]any, 0, len(r.parts))
	for _, part := range r.parts {
		switch part.kind {
		case "thinking":
			outputs = append(outputs, reasoningItem(responseID("rs_"), part.buffer.String(), r.encrypted))
		case "text":
			outputs = append(outputs, map[string]any{
				"type": "message", "id": responseID("msg_"), "status": "completed",
				"role":    "assistant",
				"content": []any{map[string]any{"type": "output_text", "text": part.buffer.String(), "annotations": []any{}}},
			})
		case "tool":
			tool := part.call
			if r.custom[tool.Name] {
				outputs = append(outputs, map[string]any{
					"type": "custom_tool_call", "id": responseID("ctc_"), "call_id": tool.ID,
					"name": tool.Name, "input": customToolInput(tool.Input), "status": "completed",
				})
				continue
			}
			arguments := string(tool.Input)
			if arguments == "" {
				arguments = "{}"
			}
			outputs = append(outputs, map[string]any{
				"type": "function_call", "id": responseID("fc_"), "call_id": tool.ID,
				"name": tool.Name, "arguments": arguments, "status": "completed",
			})
		}
	}
	status := "completed"
	if reason == "content_filter" {
		status = "incomplete"
	}
	writeJSON(r.w, http.StatusOK, responsesObject(r.id, r.model, r.created, status, outputs, r.usage, r.echo))
}

func (r *responsesJSONSink) Fail(status int, code, message string) {
	writeOpenAIError(r.w, status, code, "api_error", message)
}

func customToolInput(raw json.RawMessage) string {
	var value struct {
		Input string `json:"input"`
	}
	if err := json.Unmarshal(raw, &value); err == nil {
		return value.Input
	}
	return string(raw)
}

package server

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"quick2api/internal/chat"
	"quick2api/internal/models"
	"quick2api/internal/prompts"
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
	Store              *bool           `json:"store"`
	Conversation       json.RawMessage `json:"conversation"`
	Prompt             json.RawMessage `json:"prompt"`
}

type responsesParsed struct {
	request chat.Request
	effort  string
	stream  bool
	tools   responsesToolNames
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
	if err := decodeJSONBody(w, r, s.maxBody, &request); err != nil {
		writeBodyError(w, err)
		return
	}
	for field, value := range map[string]json.RawMessage{
		"conversation": request.Conversation,
		"prompt":       request.Prompt,
	} {
		if len(value) > 0 && string(value) != "null" && string(value) != `""` {
			writeOpenAIError(w, http.StatusBadRequest, "unsupported_parameter", "invalid_request_error",
				fmt.Sprintf("%s requires server-side state, which this gateway does not store; send the full input instead", field))
			return
		}
	}
	// A chained turn carries the whole conversation in the stored entry, so the
	// client sends only what is new. The key's hash scopes the lookup: another
	// customer's id is indistinguishable from an unknown one.
	keyHash := requestKeyHash(r.Context())
	parentID := strings.TrimSpace(request.PreviousResponseID)
	ownInput := responseInputItems(request.Input)
	effectiveInput := request.Input
	if parentID != "" {
		_, chain, ok := s.responses.get(parentID, keyHash)
		if !ok {
			writeOpenAIError(w, http.StatusBadRequest, "previous_response_not_found", "invalid_request_error",
				fmt.Sprintf("Previous response with id '%s' not found.", parentID))
			return
		}
		chained, err := appendResponseInput(chain, request.Input)
		if err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
			return
		}
		effectiveInput = chained
	}
	request.Input = effectiveInput
	parsed, err := parseResponsesRequest(request)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	parsed.request.Continued = parentID != ""
	target, ok := models.Resolve(request.Model, parsed.effort)
	if !ok {
		writeOpenAIError(w, http.StatusBadRequest, "model_not_found", "invalid_request_error", fmt.Sprintf("Unsupported model %q.", request.Model))
		return
	}
	if !s.keyAllowsTarget(r, request.Model, target) {
		writeOpenAIError(w, http.StatusForbidden, "model_not_allowed", "permission_error", modelNotAllowed(request.Model))
		return
	}
	modelEcho := target.RequestedModel
	if modelEcho == "" {
		modelEcho = request.Model
	}
	var sink turnSink
	var sinkID string
	s.serveCompletion(w, r, completionOptions{
		protocol:  "responses",
		idPrefix:  "resp_",
		modelEcho: modelEcho,
		stream:    parsed.stream,
		target:    target,
		request:   parsed.request,
		stops:     nil,
		newSink: func(out *sseWriter, id string, created int64, model string) turnSink {
			sinkID = id
			if parsed.stream {
				sink = newResponsesStreamSink(out, id, created, model, parsed)
			} else {
				sink = newResponsesJSONSink(out.w, id, created, model, parsed)
			}
			return sink
		},
	})
	// OpenAI stores a response unless the caller says otherwise, which is what
	// makes it chainable and fetchable later.
	if request.Store == nil || *request.Store {
		if recorder, ok := sink.(responseRecorder); ok {
			if object, _, done := recorder.ResponseRecord(); done {
				// Only this turn's new items are stored; the chain is rebuilt
				// from parent ids, so a long conversation stays linear.
				s.putResponse(sinkID, keyHash, parentID, object, ownInput)
			}
		}
	}
}

// responseRecorder is implemented by the Responses sinks: a finished turn
// hands back the object the client received and the items it may chain from.
type responseRecorder interface {
	ResponseRecord() (map[string]any, []any, bool)
}

// handleResponseItem serves GET and DELETE /v1/responses/{id} from the store.
func (s *Server) handleResponseItem(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/v1/responses/")
	if id == "" || strings.Contains(id, "/") {
		writeOpenAIError(w, http.StatusNotFound, "not_found", "invalid_request_error", "Unknown request URL.")
		return
	}
	keyHash := requestKeyHash(r.Context())
	switch r.Method {
	case http.MethodGet:
		entry, _, ok := s.responses.get(id, keyHash)
		if !ok {
			writeResponseNotFound(w, id)
			return
		}
		writeJSON(w, http.StatusOK, entry.object)
	case http.MethodDelete:
		if !s.responses.delete(id, keyHash) {
			writeResponseNotFound(w, id)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "object": "response.deleted", "deleted": true})
	default:
		w.Header().Set("Allow", "GET, DELETE")
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET and DELETE are allowed.")
	}
}

func writeResponseNotFound(w http.ResponseWriter, id string) {
	writeOpenAIError(w, http.StatusNotFound, "not_found", "invalid_request_error",
		fmt.Sprintf("Response with id '%s' not found.", id))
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

// responsesThinkingRequested reports whether the request explicitly asked for
// reasoning, even when only a summary or an unrecognised effort was supplied
// and the resolved effort stayed off/empty.
func responsesThinkingRequested(request responsesRequest) bool {
	if request.Reasoning == nil {
		return false
	}
	effort := strings.TrimSpace(request.Reasoning.Effort)
	summary := strings.TrimSpace(request.Reasoning.Summary)
	if effort != "" {
		if norm, ok := models.NormalizeReasoningEffort(effort); ok && norm == "off" {
			return summary != "" && !strings.EqualFold(summary, "none")
		}
		return true
	}
	return true
}

func parseResponsesRequest(request responsesRequest) (responsesParsed, error) {
	parsed := responsesParsed{
		stream: request.Stream,
		tools:  make(responsesToolNames),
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
	parsed.request.ThinkingRequested = responsesThinkingRequested(request)

	system := ""
	if request.Instructions != nil {
		system = *request.Instructions
	}
	if request.Text != nil {
		parsed.request.Directive = responsesFormatDirective(request.Text.Format)
	}

	var tools []chat.Tool
	// declared holds the flat names already sent upstream; history items
	// register identities too, but only declarations become tools.
	declared := make(map[string]bool)
	addTools := func(raws []json.RawMessage) error {
		for _, raw := range raws {
			converted, err := responsesTool(raw, "", parsed.tools)
			if err != nil {
				return err
			}
			for _, tool := range converted {
				if declared[tool.Name] {
					continue
				}
				declared[tool.Name] = true
				tools = append(tools, tool)
			}
		}
		return nil
	}
	if err := addTools(request.Tools); err != nil {
		return responsesParsed{}, err
	}

	messages, images, err := responsesInput(request.Input, addTools, parsed.tools)
	if err != nil {
		return responsesParsed{}, err
	}
	parsed.request.System = system
	parsed.request.Messages = chat.Normalize(messages)
	parsed.request.Images = images
	parsed.request.Tools = tools
	parsed.request.Choice = responsesToolChoice(request.ToolChoice)
	parsed.request.NoParallelTools = request.ParallelToolCalls != nil && !*request.ParallelToolCalls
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
// `additional_tools` item are registered through addTools; replayed tool calls
// register their identity in names and carry its flat upstream name.
func responsesInput(raw json.RawMessage, addTools func([]json.RawMessage) error, names responsesToolNames) ([]chat.Message, []chat.Image, error) {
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
			Namespace string            `json:"namespace"`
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
			if err := addTools(item.Tools); err != nil {
				return nil, nil, err
			}
		case "message", "":
			role := strings.ToLower(strings.TrimSpace(item.Role))
			if role == "" {
				continue
			}
			blocks, images, err := responsesContent(item.Content, &imageIndex)
			if err != nil {
				return nil, nil, err
			}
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
						Type: "text", Text: prompts.Reminder(strings.Join(parts, "\n\n")),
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
			custom := item.Type == "custom_tool_call"
			flat, err := names.register(responsesToolIdentity{
				namespace: responsesNamespace(item.Namespace), name: name, custom: custom,
			})
			if err != nil {
				return nil, nil, err
			}
			var input json.RawMessage
			if custom {
				var rawInput string
				if err := json.Unmarshal(item.Input, &rawInput); err != nil {
					rawInput = strings.Trim(string(item.Input), `"`)
				}
				encoded, _ := json.Marshal(map[string]any{"input": rawInput})
				input = encoded
			} else if len(item.Arguments) > 0 && string(item.Arguments) != "null" {
				input = functionArguments(item.Arguments)
			} else {
				input = json.RawMessage("{}")
			}
			if !json.Valid(input) {
				input = json.RawMessage("{}")
			}
			messages = append(messages, chat.Message{Role: "assistant", Blocks: []chat.Block{{
				Type: "tool_use", ID: callID, Name: flat, Input: input,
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

// responsesContent converts a message's content. An image it cannot read
// fails the request: answering without it would answer a different question.
func responsesContent(raw json.RawMessage, imageIndex *int) ([]chat.Block, []chat.Image, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		if strings.TrimSpace(text) == "" {
			return nil, nil, nil
		}
		return []chat.Block{{Type: "text", Text: text}}, nil, nil
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, nil, nil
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
			FileData string          `json:"file_data"`
			FileURL  string          `json:"file_url"`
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
			image, ok := responsesImage(url, imageIndex)
			if !ok {
				return nil, nil, chat.ErrUnreadableImage
			}
			images = append(images, image)
			blocks = append(blocks, chat.Block{Type: "image", Digest: chat.ImageDigest(image)})
		case "input_file":
			file, ok := responsesFile(part.Filename, part.FileData, part.FileURL, imageIndex)
			if !ok {
				return nil, nil, chat.ErrUnreadableFile
			}
			images = append(images, file)
			blocks = append(blocks, chat.Block{Type: "image", Digest: chat.ImageDigest(file)})
		}
	}
	return blocks, images, nil
}

// responsesFile reads an input_file part: file_data (a data URL or bare base64)
// or file_url. A file_id names a file uploaded to OpenAI, which cannot be read.
func responsesFile(name, fileData, fileURL string, index *int) (chat.Image, bool) {
	*index++
	if fileData != "" {
		return chat.FileFromData(*index, name, fileData)
	}
	return chat.FileFromURL(*index, name, fileURL)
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
		Filename string          `json:"filename"`
		FileData string          `json:"file_data"`
		FileURL  string          `json:"file_url"`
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
			blocks = append(blocks, chat.Block{Type: "text", Text: prompts.UnreadableImage})
		case "input_file":
			if file, ok := responsesFile(part.Filename, part.FileData, part.FileURL, imageIndex); ok {
				blocks = append(blocks, chat.Block{Type: "image", Digest: chat.ImageDigest(file), Image: &file})
				continue
			}
			blocks = append(blocks, chat.Block{Type: "text", Text: prompts.UnreadableFile})
		default:
			blocks = append(blocks, chat.Block{Type: "text", Text: prompts.NonTextToolOutput})
		}
	}
	return blocks
}

// responsesToolIdentity is a tool as the Responses client declared it.
type responsesToolIdentity struct {
	namespace string
	name      string
	custom    bool
}

// responsesToolNames maps each flat upstream tool name to the Responses
// identity it stands for. Quick only takes plain functions with simple names,
// so namespaced and freeform tools are flattened on the way in and their calls
// restored to the client's name, namespace and item type on the way out.
type responsesToolNames map[string]responsesToolIdentity

func (n responsesToolNames) register(identity responsesToolIdentity) (string, error) {
	flat := responsesFlatName(identity.namespace, identity.name)
	if existing, ok := n[flat]; ok {
		if existing != identity {
			return "", fmt.Errorf("tool names collide after conversion: %s", flat)
		}
		return flat, nil
	}
	n[flat] = identity
	return flat, nil
}

// original returns the client identity for an upstream tool name; names this
// request never declared pass through as plain functions.
func (n responsesToolNames) original(flat string) responsesToolIdentity {
	if identity, ok := n[flat]; ok {
		return identity
	}
	return responsesToolIdentity{name: flat}
}

// responsesTopLevelNamespace is the namespace OpenAI uses for ordinary
// top-level tools; calls in it are plain function calls.
const responsesTopLevelNamespace = "functions"

func responsesNamespace(namespace string) string {
	namespace = strings.TrimSpace(namespace)
	if namespace == responsesTopLevelNamespace {
		return ""
	}
	return namespace
}

// responsesFlatName builds an upstream tool name matching
// ^[a-zA-Z0-9_-]{1,64}$. Lossy rewrites get a hash suffix so distinct
// identities stay distinct. Naming follows QuickWay (MIT) so both gateways
// expose the same names.
func responsesFlatName(namespace, name string) string {
	joined := name
	if namespace != "" {
		if strings.HasSuffix(namespace, "_") {
			joined = namespace + name
		} else {
			joined = namespace + "__" + name
		}
	}
	clean := strings.Map(func(c rune) rune {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			return c
		}
		return '_'
	}, joined)
	if clean == joined && clean != "" && len(clean) <= 64 {
		return clean
	}
	sum := sha256.Sum256([]byte(joined))
	return clean[:min(len(clean), 55)] + "_" + hex.EncodeToString(sum[:])[:8]
}

const customToolInputHint = "Put the raw tool input in the `input` string as plain text, not JSON-encoded."

// responsesTool converts one Responses tool definition into flat upstream
// tools, registering each identity in names. Hosted tools (web search, image
// generation, shell, ...) are executed by OpenAI, not by this gateway, and are
// left out.
func responsesTool(raw json.RawMessage, namespace string, names responsesToolNames) ([]chat.Tool, error) {
	var tool struct {
		Type        string            `json:"type"`
		Name        string            `json:"name"`
		Description string            `json:"description"`
		Parameters  json.RawMessage   `json:"parameters"`
		Format      json.RawMessage   `json:"format"`
		Tools       []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(raw, &tool); err != nil || strings.TrimSpace(tool.Name) == "" {
		return nil, nil
	}
	name := strings.TrimSpace(tool.Name)
	switch tool.Type {
	case "function":
		flat, err := names.register(responsesToolIdentity{namespace: namespace, name: name})
		if err != nil {
			return nil, err
		}
		schema := tool.Parameters
		if len(schema) == 0 || !json.Valid(schema) {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		return []chat.Tool{{Name: flat, Description: tool.Description, Schema: schema}}, nil
	case "custom":
		flat, err := names.register(responsesToolIdentity{namespace: namespace, name: name, custom: true})
		if err != nil {
			return nil, err
		}
		schema := json.RawMessage(`{"type":"object","properties":{"input":{"type":"string","description":"Raw tool input as plain text"}},"required":["input"]}`)
		description := tool.Description
		if !strings.Contains(description, "plain text") {
			description = strings.TrimSpace(description + "\n" + customToolInputHint)
		}
		// Quick cannot constrain decoding, so a grammar is the model's to follow.
		var format struct {
			Type       string `json:"type"`
			Syntax     string `json:"syntax"`
			Definition string `json:"definition"`
		}
		if json.Unmarshal(tool.Format, &format) == nil && format.Type == "grammar" {
			syntax := format.Syntax
			if syntax == "" {
				syntax = "lark"
			}
			description += fmt.Sprintf("\nThe input must match this %s grammar exactly:\n```\n%s\n```", syntax, format.Definition)
		}
		return []chat.Tool{{Name: flat, Description: description, Schema: schema}}, nil
	case "namespace":
		if namespace != "" {
			return nil, fmt.Errorf("namespaces cannot be nested")
		}
		inner := responsesNamespace(name)
		var out []chat.Tool
		for _, nested := range tool.Tools {
			converted, err := responsesTool(nested, inner, names)
			if err != nil {
				return nil, err
			}
			out = append(out, converted...)
		}
		return out, nil
	default:
		return nil, nil
	}
}

// responsesToolChoice names tools by their flat upstream name, the name they
// were registered under.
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
		Type      string `json:"type"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	}
	if err := json.Unmarshal(raw, &object); err == nil {
		name := strings.TrimSpace(object.Name)
		if (object.Type == "function" || object.Type == "custom") && name != "" {
			return chat.ToolChoice{Mode: chat.ChoiceNamed, Name: responsesFlatName(responsesNamespace(object.Namespace), name)}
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
		return prompts.OutputFormatJSONObject
	case "json_schema":
		return prompts.OutputFormatJSONSchema(string(format.Schema))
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
	details := map[string]any{"cached_tokens": usage.CacheReadTokens}
	if usage.CacheWriteTokens > 0 {
		// Where OpenAI-format billing reads the cache write; the prompt total
		// above already includes it. cache_write_tokens is OpenAI's native
		// name, next to the cache_creation_input_tokens new-api reads.
		details["cache_creation_input_tokens"] = usage.CacheWriteTokens
		details["cache_write_tokens"] = usage.CacheWriteTokens
	}
	return map[string]any{
		"input_tokens":         input,
		"output_tokens":        usage.OutputTokens,
		"total_tokens":         input + usage.OutputTokens,
		"input_tokens_details": details,
	}
}

// responsesStatus maps a turn's finish reason onto the final Responses status
// and, for an incomplete one, its incomplete_details reason.
func responsesStatus(reason string) (status, incomplete string) {
	switch reason {
	case "content_filter":
		return "incomplete", "content_filter"
	case "length":
		return "incomplete", "max_output_tokens"
	}
	return "completed", ""
}

func responsesObject(id, model string, created int64, status, incomplete string, outputs []any, usage *quick.TurnUsage, echo map[string]any) map[string]any {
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
	if incomplete != "" {
		response["incomplete_details"] = map[string]any{"reason": incomplete}
	}
	if status != "in_progress" {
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
	tools       responsesToolNames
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
	// object is the terminal response, kept for the response store.
	object map[string]any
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
		out: out, id: id, created: created, model: model, tools: parsed.tools, echo: parsed.echo,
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
		"response": responsesObject(r.id, r.model, r.created, "in_progress", "", []any{}, nil, r.echo),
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
func (r *responsesStreamSink) Thinking(delta string) bool {
	if !r.reasoning {
		return false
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
	return true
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
	item := responsesCallItem(*tool, r.tools)
	item["status"] = "in_progress"
	if item["type"] == "function_call" {
		arguments := item["arguments"]
		item["arguments"] = ""
		r.emit("response.output_item.added", map[string]any{
			"type": "response.output_item.added", "output_index": index, "item": item,
		})
		r.emit("response.function_call_arguments.delta", map[string]any{
			"type": "response.function_call_arguments.delta", "item_id": item["id"],
			"output_index": index, "delta": arguments,
		})
		r.emit("response.function_call_arguments.done", map[string]any{
			"type": "response.function_call_arguments.done", "item_id": item["id"],
			"output_index": index, "arguments": arguments,
		})
		item["arguments"] = arguments
	} else {
		r.emit("response.output_item.added", map[string]any{
			"type": "response.output_item.added", "output_index": index, "item": item,
		})
	}
	item["status"] = "completed"
	r.emit("response.output_item.done", map[string]any{
		"type": "response.output_item.done", "output_index": index, "item": item,
	})
	r.outputs = append(r.outputs, item)
	r.outputIndex = index + 1
}

// responsesCallItem renders an upstream tool call under the identity the
// client declared: a custom_tool_call carries the raw text input, a
// function_call its JSON arguments, and either keeps its namespace.
func responsesCallItem(tool quick.ToolUse, names responsesToolNames) map[string]any {
	identity := names.original(tool.Name)
	var item map[string]any
	if identity.custom {
		item = map[string]any{
			"type": "custom_tool_call", "id": responseID("ctc_"), "call_id": tool.ID,
			"name": identity.name, "input": customToolInput(tool.Input), "status": "completed",
		}
	} else {
		arguments := string(tool.Input)
		if arguments == "" {
			arguments = "{}"
		}
		item = map[string]any{
			"type": "function_call", "id": responseID("fc_"), "call_id": tool.ID,
			"name": identity.name, "arguments": arguments, "status": "completed",
		}
	}
	if identity.namespace != "" {
		item["namespace"] = identity.namespace
	}
	return item
}

func (r *responsesStreamSink) Usage(usage *quick.TurnUsage) { r.usage = usage }

// finalModel is the model the terminal response names. The stream began with
// the model Quick last served this mode with; by the end this turn's own
// report is in, and the terminal response is the object clients keep.
func (r *responsesStreamSink) finalModel() string {
	if served := servedModel(r.usage); served != "" {
		return served
	}
	return r.model
}

func (r *responsesStreamSink) KeepAlive() { r.out.comment("keep-alive") }

func (r *responsesStreamSink) Finish(reason string) {
	r.ensure()
	r.closeReasoning()
	r.closeMessage()
	status, incomplete := responsesStatus(reason)
	// The terminal event is named for its status: response.completed or
	// response.incomplete.
	event := "response." + status
	object := responsesObject(r.id, r.finalModel(), r.created, status, incomplete, r.outputs, r.usage, r.echo)
	r.object = object
	r.emit(event, map[string]any{
		"type":     event,
		"response": object,
	})
}

// ResponseRecord hands a finished stream to the response store.
func (r *responsesStreamSink) ResponseRecord() (map[string]any, []any, bool) {
	if r.object == nil {
		return nil, nil, false
	}
	return r.object, r.outputs, true
}

func (r *responsesStreamSink) Fail(status int, code, message string) {
	if !r.out.started {
		writeOpenAIError(r.out.w, status, code, openAIErrorType(status), message)
		return
	}
	r.emit("error", map[string]any{
		"type": "error", "code": code, "message": message, "param": nil,
	})
	// Clients wait for a terminal response.* event; the stream's own failure
	// is response.failed, carrying the output produced before it.
	r.closeReasoning()
	r.closeMessage()
	response := responsesObject(r.id, r.finalModel(), r.created, "failed", "", r.outputs, r.usage, r.echo)
	response["error"] = map[string]any{"code": code, "message": message}
	r.emit("response.failed", map[string]any{"type": "response.failed", "response": response})
}

// responsesJSONSink assembles one complete Responses object.
type responsesJSONSink struct {
	w         http.ResponseWriter
	id        string
	created   int64
	model     string
	tools     responsesToolNames
	echo      map[string]any
	reasoning bool
	encrypted bool
	parts     replyParts
	usage     *quick.TurnUsage
	// outputs and object are the finished response, kept for the store.
	outputs []any
	object  map[string]any
}

func newResponsesJSONSink(w http.ResponseWriter, id string, created int64, model string, parsed responsesParsed) *responsesJSONSink {
	return &responsesJSONSink{
		w: w, id: id, created: created, model: model, tools: parsed.tools, echo: parsed.echo,
		reasoning: parsed.reasoning, encrypted: parsed.encrypted,
	}
}

func (r *responsesJSONSink) Emitted() bool     { return false }
func (r *responsesJSONSink) Text(delta string) { r.parts.text("text", delta) }
func (r *responsesJSONSink) KeepAlive()        {}
func (r *responsesJSONSink) Usage(usage *quick.TurnUsage) {
	r.usage = usage
	if served := servedModel(usage); served != "" {
		r.model = served
	}
}

func (r *responsesJSONSink) Thinking(delta string) bool {
	if !r.reasoning {
		return false
	}
	r.parts.text("thinking", delta)
	return true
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
			outputs = append(outputs, responsesCallItem(part.call, r.tools))
		}
	}
	status, incomplete := responsesStatus(reason)
	r.outputs = outputs
	r.object = responsesObject(r.id, r.model, r.created, status, incomplete, outputs, r.usage, r.echo)
	writeJSON(r.w, http.StatusOK, r.object)
}

// ResponseRecord hands a finished buffered turn to the response store.
func (r *responsesJSONSink) ResponseRecord() (map[string]any, []any, bool) {
	if r.object == nil {
		return nil, nil, false
	}
	return r.object, r.outputs, true
}

func (r *responsesJSONSink) Fail(status int, code, message string) {
	writeOpenAIError(r.w, status, code, openAIErrorType(status), message)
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

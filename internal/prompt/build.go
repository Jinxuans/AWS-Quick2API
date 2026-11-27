package prompt

import (
	"encoding/json"
	"fmt"
	"strings"

	"quick2api/internal/chat"
)

// DefaultMaxTokens mirrors the caller-visible default. Quick's cloud agent
// owns the real generation limit; the value is kept for diagnostics.
const DefaultMaxTokens = 32000

// Build converts an OpenAI Chat Completions request into the protocol-neutral
// conversation model.
//
// Lenient by design: sampling options Quick cannot honour (temperature, top_p,
// top_k) are ignored, tool_choice is expressed as a prompt directive because
// Quick's cloud agent only supports automatic tool selection, and
// response_format becomes an output-format instruction.
func Build(req ChatCompletionRequest) (chat.Request, error) {
	if len(req.Messages) == 0 {
		return chat.Request{}, fmt.Errorf("messages must be a non-empty array")
	}
	out := chat.Request{
		Model:     strings.TrimSpace(req.Model),
		MaxTokens: maxTokens(req),
		Choice:    parseToolChoice(req.ToolChoice, req.FunctionCall),
	}
	tools := collectTools(req)
	if out.Choice.Mode == chat.ChoiceNone {
		tools = nil
	}
	if len(tools) == 0 && (out.Choice.Mode == chat.ChoiceRequired || out.Choice.Mode == chat.ChoiceNamed) {
		// Nothing to call: honouring the directive would invent a tool.
		out.Choice = chat.ToolChoice{Mode: chat.ChoiceAuto}
	}
	out.Tools = tools

	var leading []string
	index := 0
	for ; index < len(req.Messages); index++ {
		role := strings.ToLower(strings.TrimSpace(req.Messages[index].Role))
		if role != "system" && role != "developer" {
			break
		}
		text, _, err := ExtractMessageContent(req.Messages[index].Content)
		if err != nil {
			return chat.Request{}, err
		}
		if strings.TrimSpace(text) != "" {
			leading = append(leading, text)
		}
	}
	out.System = strings.Join(leading, "\n\n")
	out.Directive = directives(out.Choice, req.ResponseFormat)

	rest := req.Messages[index:]
	for position, message := range rest {
		if err := appendMessage(&out, message, position == len(rest)-1); err != nil {
			return chat.Request{}, err
		}
	}
	if len(out.Messages) == 0 {
		return chat.Request{}, fmt.Errorf("messages must contain at least one user or assistant turn")
	}
	out.Messages = chat.Normalize(out.Messages)
	if len(out.Messages) == 0 {
		return chat.Request{}, fmt.Errorf("messages must contain at least one user or assistant turn")
	}
	return out, nil
}

func appendMessage(out *chat.Request, message Message, final bool) error {
	role := strings.ToLower(strings.TrimSpace(message.Role))
	text, images, err := ExtractMessageContent(message.Content)
	if err != nil {
		return err
	}
	blocks := make([]chat.Block, 0, 2+len(images))
	if strings.TrimSpace(text) != "" {
		blocks = append(blocks, chat.Block{Type: "text", Text: text})
	}
	for _, image := range images {
		blocks = append(blocks, chat.Block{Type: "image", Digest: chat.ImageDigest(image)})
	}
	switch role {
	case "system", "developer":
		// A mid-conversation instruction has no system slot in Quick's
		// transport; keep it in-order as the old Claude Code reminder form.
		if strings.TrimSpace(text) == "" {
			return nil
		}
		out.Messages = append(out.Messages, chat.Message{
			Role: "user",
			Blocks: []chat.Block{{
				Type: "text",
				Text: "<system-reminder>\n" + text + "\n</system-reminder>",
			}},
		})
		return nil
	case "user":
		// Attachments only exist for the current turn: history images cannot
		// be replayed into a fresh cloud session, so only the final user turn
		// contributes uploadable bytes.
		if len(images) > 0 && final {
			out.Images = images
		}
		if len(blocks) == 0 {
			blocks = append(blocks, chat.Block{Type: "text", Text: ""})
		}
		hasText := false
		for _, block := range blocks {
			if block.Type == "text" && strings.TrimSpace(block.Text) != "" {
				hasText = true
				break
			}
		}
		if !hasText && len(images) > 0 {
			placeholder := "[image attached earlier in this conversation]"
			if final {
				placeholder = "Continue."
			}
			blocks = append([]chat.Block{{Type: "text", Text: placeholder}}, blocks...)
		}
		out.Messages = append(out.Messages, chat.Message{Role: "user", Blocks: blocks})
		return nil
	case "assistant":
		for _, call := range message.ToolCalls {
			name := strings.TrimSpace(call.Function.Name)
			if name == "" {
				continue
			}
			input := json.RawMessage(strings.TrimSpace(call.Function.Arguments))
			if len(input) == 0 || !json.Valid(input) {
				input = json.RawMessage("{}")
			}
			blocks = append(blocks, chat.Block{
				Type:  "tool_use",
				ID:    strings.TrimSpace(call.ID),
				Name:  name,
				Input: input,
			})
		}
		if len(blocks) == 0 {
			// An assistant turn with neither text nor calls carries no
			// information for the model.
			return nil
		}
		out.Messages = append(out.Messages, chat.Message{Role: "assistant", Blocks: blocks})
		return nil
	case "tool", "function":
		id := strings.TrimSpace(message.ToolCallID)
		if id == "" {
			return fmt.Errorf("tool message requires tool_call_id")
		}
		content := []chat.Block{{Type: "text", Text: text}}
		for index := range images {
			image := images[index]
			content = append(content, chat.Block{Type: "image", Digest: chat.ImageDigest(image), Image: &image})
		}
		out.Messages = append(out.Messages, chat.Message{
			Role: "user",
			Blocks: []chat.Block{{
				Type:      "tool_result",
				ToolUseID: id,
				Content:   content,
			}},
		})
		return nil
	default:
		return fmt.Errorf("unsupported message role %q", message.Role)
	}
}

func maxTokens(req ChatCompletionRequest) int {
	for _, value := range []*int{req.MaxCompletionTokens, req.MaxTokens} {
		if value != nil && *value > 0 {
			return *value
		}
	}
	return DefaultMaxTokens
}

func collectTools(req ChatCompletionRequest) []chat.Tool {
	out := make([]chat.Tool, 0, len(req.Tools)+len(req.Functions))
	seen := make(map[string]bool, len(req.Tools)+len(req.Functions))
	add := func(function FunctionDef) {
		name := strings.TrimSpace(function.Name)
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		schema := function.Parameters
		if len(schema) == 0 || string(schema) == "null" || !json.Valid(schema) {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, chat.Tool{Name: name, Description: function.Description, Schema: schema})
	}
	for _, tool := range req.Tools {
		if tool.Function != nil && strings.TrimSpace(tool.Function.Name) != "" {
			add(*tool.Function)
			continue
		}
		if strings.TrimSpace(tool.Name) != "" {
			add(FunctionDef{Name: tool.Name, Description: tool.Description, Parameters: tool.Parameters})
		}
	}
	for _, function := range req.Functions {
		add(function)
	}
	return out
}

func parseToolChoice(raw, legacy json.RawMessage) chat.ToolChoice {
	src := raw
	if len(src) == 0 || string(src) == "null" {
		src = legacy
	}
	if len(src) == 0 || string(src) == "null" {
		return chat.ToolChoice{Mode: chat.ChoiceAuto}
	}
	var mode string
	if err := json.Unmarshal(src, &mode); err == nil {
		switch strings.ToLower(strings.TrimSpace(mode)) {
		case "none":
			return chat.ToolChoice{Mode: chat.ChoiceNone}
		case "required", "any":
			return chat.ToolChoice{Mode: chat.ChoiceRequired}
		default:
			return chat.ToolChoice{Mode: chat.ChoiceAuto}
		}
	}
	var object struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
		AllowedTools *struct {
			Mode  string `json:"mode"`
			Tools []struct {
				Name     string `json:"name"`
				Function *struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		} `json:"allowed_tools"`
	}
	if err := json.Unmarshal(src, &object); err != nil {
		return chat.ToolChoice{Mode: chat.ChoiceAuto}
	}
	switch strings.ToLower(strings.TrimSpace(object.Type)) {
	case "none":
		return chat.ToolChoice{Mode: chat.ChoiceNone}
	case "required", "any":
		return chat.ToolChoice{Mode: chat.ChoiceRequired}
	case "allowed_tools":
		return chat.ToolChoice{Mode: chat.ChoiceAuto}
	}
	if object.Function != nil && strings.TrimSpace(object.Function.Name) != "" {
		return chat.ToolChoice{Mode: chat.ChoiceNamed, Name: strings.TrimSpace(object.Function.Name)}
	}
	if strings.TrimSpace(object.Name) != "" {
		return chat.ToolChoice{Mode: chat.ChoiceNamed, Name: strings.TrimSpace(object.Name)}
	}
	return chat.ToolChoice{Mode: chat.ChoiceAuto}
}

// directives are the per-turn instructions that Quick's cloud agent cannot
// express as request options.
func directives(choice chat.ToolChoice, format json.RawMessage) string {
	var parts []string
	switch choice.Mode {
	case chat.ChoiceRequired:
		parts = append(parts, "[Tool Choice = REQUIRED] You MUST call at least one of the declared caller tools in this turn.")
	case chat.ChoiceNamed:
		parts = append(parts, fmt.Sprintf("[Tool Choice = FORCED] You MUST call the declared tool named %q in this turn.", choice.Name))
	}
	if directive := responseFormatDirective(format); directive != "" {
		parts = append(parts, directive)
	}
	return strings.Join(parts, "\n\n")
}

func responseFormatDirective(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var format struct {
		Type       string          `json:"type"`
		JSONSchema json.RawMessage `json:"json_schema,omitempty"`
	}
	if err := json.Unmarshal(raw, &format); err != nil {
		return ""
	}
	switch format.Type {
	case "json_object":
		return "[Output Format] Respond with a single valid JSON object only, with no surrounding markdown code fences or extra commentary."
	case "json_schema":
		return fmt.Sprintf("[Output Format] Respond with a single valid JSON value strictly conforming to this JSON Schema, with no surrounding markdown fences or extra commentary:\n%s", string(format.JSONSchema))
	default:
		return ""
	}
}

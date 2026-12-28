package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"quick2api/internal/models"
	"quick2api/internal/prompt"
	"quick2api/internal/quick"
)

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var request prompt.ChatCompletionRequest
	if err := decodeJSONBody(w, r, s.maxBody, &request); err != nil {
		writeBodyError(w, err)
		return
	}
	if len(request.Messages) == 0 {
		writeOpenAIError(w, http.StatusBadRequest, "missing_messages", "invalid_request_error", "`messages` must be a non-empty array.")
		return
	}
	converted, err := prompt.Build(request)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request", "invalid_request_error", err.Error())
		return
	}
	converted.ThinkingRequested = openAIChatThinkingRequested(request)
	target, ok := models.Resolve(request.Model, request.EffectiveReasoningEffort(models.BudgetToEffort))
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
		modelEcho = target.CanonicalID
	}
	includeUsage := request.StreamOptions != nil && request.StreamOptions.IncludeUsage
	s.serveCompletion(w, r, completionOptions{
		protocol:  "openai_chat",
		idPrefix:  "chatcmpl-",
		modelEcho: modelEcho,
		stream:    request.Stream,
		target:    target,
		request:   converted,
		stops:     prompt.ParseStopSequences(request.Stop),
		newSink: func(out *sseWriter, id string, created int64, model string) turnSink {
			if request.Stream {
				return newChatStreamSink(out, id, created, model, includeUsage)
			}
			return newChatJSONSink(out.w, id, created, model)
		},
	})
}

// openAIChatThinkingRequested reports whether the OpenAI Chat request
// explicitly carried a reasoning/thinking option. It inspects the raw fields
// so explicit requests such as thinking:{type:"enabled",budget_tokens:0} or
// reasoning:{enabled:true,max_tokens:0} are not lost when the parsed effort
// maps to off.
func openAIChatThinkingRequested(request prompt.ChatCompletionRequest) bool {
	if openAIEffortRequested(request.ReasoningEffort) || openAIEffortRequested(request.ReasoningEffortCamel) {
		return true
	}
	if openAIReasoningRawRequested(request.Reasoning) || openAIThinkingRawRequested(request.Thinking) {
		return true
	}
	if request.ExtraBody != nil {
		for _, key := range []string{"reasoning_effort", "reasoningEffort"} {
			if openAIEffortRawRequested(request.ExtraBody[key]) {
				return true
			}
		}
		if openAIReasoningRawRequested(request.ExtraBody["reasoning"]) ||
			openAIThinkingRawRequested(request.ExtraBody["thinking"]) {
			return true
		}
	}
	return false
}

func openAIEffortRequested(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	if norm, ok := models.NormalizeReasoningEffort(raw); ok {
		return norm != "off"
	}
	return true
}

func openAIEffortRawRequested(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return false
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return openAIEffortRequested(s)
	}
	return true
}

func openAIReasoningRawRequested(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return false
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "", "disabled", "none", "off", "false":
			return false
		default:
			return true
		}
	}
	var rc struct {
		Effort    string `json:"effort"`
		Enabled   *bool  `json:"enabled"`
		MaxTokens *int   `json:"max_tokens"`
	}
	if json.Unmarshal(raw, &rc) == nil {
		if rc.Enabled != nil {
			return *rc.Enabled
		}
		if effort := strings.TrimSpace(rc.Effort); effort != "" {
			return openAIEffortRequested(effort)
		}
		return rc.MaxTokens != nil && *rc.MaxTokens > 0
	}
	return true
}

func openAIThinkingRawRequested(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return false
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "", "disabled", "none", "off", "false":
			return false
		case "enabled", "adaptive", "true":
			return true
		default:
			return true
		}
	}
	var tc struct {
		Type         string `json:"type"`
		BudgetTokens *int   `json:"budget_tokens"`
	}
	if json.Unmarshal(raw, &tc) == nil {
		switch strings.ToLower(strings.TrimSpace(tc.Type)) {
		case "enabled", "adaptive":
			return true
		case "disabled", "none", "off":
			return false
		case "":
			return tc.BudgetTokens != nil && *tc.BudgetTokens > 0
		default:
			return true
		}
	}
	return true
}

// chatStreamSink renders OpenAI chat.completion.chunk frames.
type chatStreamSink struct {
	out          *sseWriter
	id           string
	created      int64
	model        string
	includeUsage bool
	sentRole     bool
	tools        int
	usage        *quick.TurnUsage
}

func newChatStreamSink(out *sseWriter, id string, created int64, model string, includeUsage bool) *chatStreamSink {
	return &chatStreamSink{out: out, id: id, created: created, model: model, includeUsage: includeUsage}
}

func (c *chatStreamSink) Emitted() bool { return c.out.emitted }

func (c *chatStreamSink) chunk(delta map[string]any, finishReason *string, usage *openAIUsage) {
	choices := []map[string]any{}
	if delta != nil || finishReason != nil {
		d := delta
		if d == nil {
			d = map[string]any{}
		}
		if !c.sentRole && finishReason == nil {
			d["role"] = "assistant"
			c.sentRole = true
		}
		choices = append(choices, map[string]any{
			"index":         0,
			"delta":         d,
			"logprobs":      nil,
			"finish_reason": finishReason,
		})
	}
	chunk := map[string]any{
		"id":      c.id,
		"object":  "chat.completion.chunk",
		"created": c.created,
		"model":   c.model,
		"choices": choices,
	}
	if usage != nil {
		chunk["usage"] = usage
	} else if c.includeUsage {
		chunk["usage"] = nil
	}
	c.out.data(chunk)
}

func (c *chatStreamSink) Text(delta string) {
	c.chunk(map[string]any{"content": delta}, nil, nil)
}

func (c *chatStreamSink) Thinking(delta string) bool {
	c.chunk(map[string]any{"reasoning_content": delta}, nil, nil)
	return true
}

func (c *chatStreamSink) Tool(tool *quick.ToolUse) {
	index := c.tools
	c.tools++
	c.chunk(map[string]any{
		"tool_calls": []map[string]any{{
			"index": index,
			"id":    tool.ID,
			"type":  "function",
			"function": map[string]any{
				"name":      tool.Name,
				"arguments": string(tool.Input),
			},
		}},
	}, nil, nil)
}

func (c *chatStreamSink) Usage(usage *quick.TurnUsage) { c.usage = usage }

func (c *chatStreamSink) KeepAlive() {
	c.out.comment("keep-alive")
}

func (c *chatStreamSink) Finish(reason string) {
	if !c.sentRole {
		c.chunk(map[string]any{"content": ""}, nil, nil)
	}
	finish := openAIFinishReason(reason)
	c.chunk(nil, &finish, nil)
	if c.includeUsage {
		if usage := toOpenAIUsage(c.usage); usage != nil {
			c.chunk(nil, nil, usage)
		}
	}
	c.out.done()
}

func (c *chatStreamSink) Fail(status int, code, message string) {
	if !c.out.started {
		writeOpenAIError(c.out.w, status, code, openAIErrorType(status), message)
		return
	}
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{"message": message, "type": openAIErrorType(status), "code": code},
	})
	c.out.dataRaw(string(body))
	c.out.done()
}

// chatJSONSink assembles one chat.completion response.
type chatJSONSink struct {
	w       http.ResponseWriter
	id      string
	created int64
	model   string
	text    strings.Builder
	think   strings.Builder
	tools   []quick.ToolUse
	usage   *quick.TurnUsage
}

func newChatJSONSink(w http.ResponseWriter, id string, created int64, model string) *chatJSONSink {
	return &chatJSONSink{w: w, id: id, created: created, model: model}
}

func (c *chatJSONSink) Emitted() bool { return false }

func (c *chatJSONSink) Text(delta string) { c.text.WriteString(delta) }
func (c *chatJSONSink) Thinking(delta string) bool {
	c.think.WriteString(delta)
	return true
}
func (c *chatJSONSink) Tool(tool *quick.ToolUse) {
	if tool != nil {
		c.tools = append(c.tools, *tool)
	}
}
func (c *chatJSONSink) Usage(usage *quick.TurnUsage) {
	c.usage = usage
	if served := servedModel(usage); served != "" {
		c.model = served
	}
}
func (c *chatJSONSink) KeepAlive() {}

func (c *chatJSONSink) Finish(reason string) {
	calls := make([]map[string]any, 0, len(c.tools))
	for _, tool := range c.tools {
		calls = append(calls, map[string]any{
			"id":   tool.ID,
			"type": "function",
			"function": map[string]any{
				"name":      tool.Name,
				"arguments": string(tool.Input),
			},
		})
	}
	message := map[string]any{"role": "assistant", "refusal": nil}
	if len(calls) > 0 && strings.TrimSpace(c.text.String()) == "" {
		message["content"] = nil
	} else {
		message["content"] = c.text.String()
	}
	if c.think.Len() > 0 {
		message["reasoning_content"] = c.think.String()
	}
	if len(calls) > 0 {
		message["tool_calls"] = calls
	}
	finish := openAIFinishReason(reason)
	response := map[string]any{
		"id":      c.id,
		"object":  "chat.completion",
		"created": c.created,
		"model":   c.model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       message,
			"logprobs":      nil,
			"finish_reason": finish,
		}},
	}
	if usage := toOpenAIUsage(c.usage); usage != nil {
		response["usage"] = usage
	}
	writeJSON(c.w, http.StatusOK, response)
}

func (c *chatJSONSink) Fail(status int, code, message string) {
	writeOpenAIError(c.w, status, code, openAIErrorType(status), message)
}

func openAIFinishReason(reason string) string {
	switch reason {
	case "tool_calls":
		return "tool_calls"
	case "length":
		return "length"
	case "content_filter":
		return "content_filter"
	default:
		return "stop"
	}
}

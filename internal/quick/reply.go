package quick

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"quick2api/internal/chat"
)

const usageLimitNotice = "You've reached your usage limit. Check your profile for details."

// replyTranslator turns Quick cloud frames into the events the HTTP layer
// renders. Tool calls arrive structured, so nothing is ever parsed out of the
// assistant's text.
type replyTranslator struct {
	model      string
	registry   *toolRegistry
	textPrefix string
	text       string // raw upstream text, for snapshot reconciliation
	visible    string // filtered text the client received, for history
	filter     *clientText
	tools      []chat.Block

	contextUsage *TurnUsage
	totalOutput  int
	hasUsage     bool

	finished     bool
	sawThinking  bool
	textReleased bool
}

func newReplyTranslator(model, textPrefix string, registry *toolRegistry) *replyTranslator {
	return &replyTranslator{model: model, registry: registry, textPrefix: textPrefix, filter: newClientText()}
}

func (t *replyTranslator) textSeen() string {
	return t.textPrefix + t.text
}

func (t *replyTranslator) ingest(event inbound) ([]StreamEvent, bool, error) {
	payload := event.payload
	switch event.kind {
	case "message_start":
		return nil, false, nil
	case "text_delta":
		delta := stringField(payload, "delta")
		if delta == "" {
			return nil, false, nil
		}
		t.text += delta
		return t.emit(delta, false), false, nil
	case "text_complete":
		snapshot := stringField(payload, "text")
		if snapshot == "" {
			return nil, false, nil
		}
		suffix, err := t.reconcile(snapshot)
		if err != nil {
			return nil, false, err
		}
		if suffix == "" {
			return nil, false, nil
		}
		t.text += suffix
		return t.emit(suffix, false), false, nil
	case "thinking_delta":
		delta := stringField(payload, "delta", "text")
		if delta == "" {
			return nil, false, nil
		}
		t.sawThinking = true
		return []StreamEvent{{Kind: "thinking_delta", Text: delta}}, false, nil
	case "turn_usage":
		usage := parseUsage(payload)
		if usage == nil {
			return nil, false, nil
		}
		t.addUsage(*usage)
		return []StreamEvent{{Kind: "turn_usage", Usage: usage}}, false, nil
	case "tool_call":
		block, err := t.decodeTool(payload)
		if err != nil {
			return nil, false, err
		}
		t.tools = append(t.tools, block)
		encoded := block.Input
		if len(encoded) == 0 {
			encoded = json.RawMessage("{}")
		}
		// Text the filter still holds belongs before this call.
		return append(t.emit("", true), StreamEvent{
			Kind: "tool_use",
			Tool: &ToolUse{ID: block.ID, Name: block.Name, Input: encoded},
		}), false, nil
	case "message_complete":
		if len(t.tools) > 0 {
			return nil, false, errors.New("Quick cloud completed while client tools are awaiting results")
		}
		suffix := ""
		if snapshot := stringField(payload, "text"); snapshot != "" {
			var err error
			if suffix, err = t.reconcile(snapshot); err != nil {
				return nil, false, err
			}
			t.text += suffix
		}
		if !t.textReleased && !t.hasUsage && strings.TrimSpace(t.text) == usageLimitNotice {
			return nil, false, &UpstreamError{Kind: "usage_blocked", Code: "usage_blocked", Msg: usageLimitNotice}
		}
		t.finished = true
		return t.emit(suffix, true), true, nil
	case "stream_ended":
		return nil, false, errors.New("Quick cloud stream ended without message_complete")
	case "guardrail_blocked":
		message := stringField(payload, "message", "error")
		if message == "" {
			message = "Content blocked by AWS Quick's automated guardrail."
		}
		return nil, false, &UpstreamError{Kind: "guardrail_blocked", Code: stringField(payload, "reason", "code"), Msg: message}
	case "usage_blocked":
		message := stringField(payload, "message", "error")
		if message == "" {
			message = "Amazon Quick usage limit reached."
		}
		return nil, false, &UpstreamError{Kind: "usage_blocked", Code: "usage_blocked", Msg: message}
	case "rate_limited":
		message := stringField(payload, "message", "error")
		if message == "" {
			message = "Amazon Quick rate limit reached."
		}
		return nil, false, &UpstreamError{Kind: "rate_limited", Code: "rate_limited", Msg: message}
	case "error":
		return nil, false, event.failure()
	case "tool_start", "tool_arguments", "tool_result", "tool_result_projection":
		// Quick's own workspace tools are not caller tools.
		return nil, false, nil
	default:
		return nil, false, nil
	}
}

func (t *replyTranslator) decodeTool(payload map[string]any) (chat.Block, error) {
	id := stringField(payload, "tool_call_id")
	if id == "" || len(id) > 256 || strings.ContainsAny(id, "\r\n\x00") {
		return chat.Block{}, errors.New("Quick cloud tool call has an invalid ID")
	}
	name := stringField(payload, "tool_name")
	if name == "" {
		return chat.Block{}, errors.New("Quick cloud tool call has no name")
	}
	raw, err := json.Marshal(payload["arguments"])
	if err != nil {
		return chat.Block{}, fmt.Errorf("Quick cloud tool call arguments are invalid")
	}
	if payload["arguments"] == nil {
		raw = json.RawMessage("{}")
	}
	block, err := t.registry.decodeToolCall(name, raw)
	if err != nil {
		return chat.Block{}, err
	}
	block.ID = id
	return block, nil
}

// reconcile turns a cumulative text snapshot into the not-yet-emitted suffix.
func (t *replyTranslator) reconcile(snapshot string) (string, error) {
	if suffix, ok := strings.CutPrefix(snapshot, t.text); ok {
		return suffix, nil
	}
	if t.textPrefix != "" {
		if rest, ok := strings.CutPrefix(snapshot, t.textPrefix); ok {
			if suffix, ok := strings.CutPrefix(rest, t.text); ok {
				return suffix, nil
			}
			if t.text == "" {
				return rest, nil
			}
		}
	}
	if strings.HasPrefix(t.text, snapshot) {
		return "", nil
	}
	return "", errors.New("Quick cloud text snapshot conflicts with streamed text")
}

func (t *replyTranslator) addUsage(usage TurnUsage) {
	t.contextUsage = &usage
	t.totalOutput += usage.OutputTokens
	t.hasUsage = true
}

func (t *replyTranslator) usage() *TurnUsage {
	if !t.hasUsage {
		return nil
	}
	report := *t.contextUsage
	report.OutputTokens = t.totalOutput
	return &report
}

func (t *replyTranslator) finishTools() { t.finished = true }

func (t *replyTranslator) blocks() []chat.Block {
	blocks := make([]chat.Block, 0, 1+len(t.tools))
	if t.visible != "" {
		blocks = append(blocks, chat.Block{Type: "text", Text: t.visible})
	}
	blocks = append(blocks, t.tools...)
	return blocks
}

// emit filters newly streamed raw text for the client and records exactly
// what the client receives, so the history it replays matches the pooled
// session key.
func (t *replyTranslator) emit(raw string, finish bool) []StreamEvent {
	// Quick can deliver its quota notice as ordinary text without token usage.
	// Hold a matching prefix so the server can switch accounts before sending it.
	if !t.textReleased {
		if !finish && !t.hasUsage && strings.HasPrefix(usageLimitNotice, strings.TrimSpace(t.text)) {
			return nil
		}
		t.textReleased = true
		raw = t.text
	}
	text := t.filter.push(raw, finish)
	if text == "" {
		return nil
	}
	t.visible += text
	return []StreamEvent{{Kind: "text_delta", Text: text}}
}

func parseUsage(payload map[string]any) *TurnUsage {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	var usage TurnUsage
	if err := json.Unmarshal(encoded, &usage); err != nil {
		return nil
	}
	if usage.InputTokens == 0 && usage.OutputTokens == 0 && usage.TotalTokens == 0 && usage.CacheReadTokens == 0 {
		return nil
	}
	return &usage
}

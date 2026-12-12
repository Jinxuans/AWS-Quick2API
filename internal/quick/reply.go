package quick

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"quick2api/internal/chat"
)

const usageLimitNotice = "You've reached your usage limit. Check your profile for details."

// replyTranslator turns Quick cloud frames into the events the HTTP layer
// renders. Tool calls arrive structured, so nothing is ever parsed out of the
// assistant's text.
type replyTranslator struct {
	model    string
	registry *toolRegistry
	// owns reports a session this conversation answers for (ownsThread), so a
	// tool call another conversation made on its device is not delivered;
	// nil when the translator speaks for no conversation.
	owns       func(string) bool
	textPrefix string
	text       string // raw upstream text, for snapshot reconciliation
	visible    string // filtered text the client received, for history
	filter     *clientText
	tools      []chat.Block
	// redact replaces the serving account's identity in what the client
	// receives (redact.go); nil when it is kept. textRedact and
	// thinkingRedact hold back the end of the text and of the reasoning
	// while it could still begin a secret.
	redact         *redactor
	textRedact     *redactStream
	thinkingRedact *redactStream
	// refusal holds back the opening of the text while the reply could be
	// a soft refusal of the client tools (refusal.go); nil unless the turn
	// may fail for one. shown is set once reasoning or text went to the
	// client: a refusal after that passes on.
	refusal *refusalCheck
	shown   bool

	hasUsage bool

	finished     bool
	sawThinking  bool
	textReleased bool
	// held is the client text kept back while the reply could still be the
	// usage-limit notice; emit releases it whole.
	held string
	// toolGap is set when Quick ran one of its own tools after text of this
	// turn: the text that follows gets a paragraph break (see addText).
	toolGap bool
	// blank is client text with nothing visible in it (spaces, zero-width
	// and other format characters) held until visible text follows, so a
	// reply made only of it ends as an empty reply instead of a blank one.
	blank string

	// A multi-step turn sends one message_start…message_complete per step;
	// every message_complete but the last carries continuation_expected.
	// Text snapshots cover only their own message, so reconciliation runs
	// from messageFrom, where the current message's text starts.
	messageID   string
	messageFrom int
	continuing  bool // the last message_complete announced another message
	later       bool // past the turn's first message, so textPrefix is spent
	// active is set by the first frame of this turn; terminal frames before
	// it can only be the tail of an earlier turn on the same socket.
	active bool
}

func newReplyTranslator(model, textPrefix string, registry *toolRegistry, redact *redactor, owns func(string) bool) *replyTranslator {
	return &replyTranslator{
		model: model, registry: registry, textPrefix: textPrefix, filter: newClientText(),
		redact: redact, textRedact: redact.stream(), thinkingRedact: redact.stream(),
		owns: owns,
	}
}

// offloadSession names the conversation a tool call was made in: Quick puts it
// in the arguments' _quickwork block, which sits beside the dispatch
// envelope's params, so both places are read.
func offloadSession(payload map[string]any) string {
	args, _ := payload["arguments"].(map[string]any)
	inner, _ := args["params"].(map[string]any)
	for _, holder := range []map[string]any{args, inner} {
		meta, ok := holder["_quickwork"].(map[string]any)
		if !ok {
			continue
		}
		if id, _ := meta["offload_session_id"].(string); id != "" {
			return id
		}
	}
	return ""
}

func (t *replyTranslator) textSeen() string {
	return t.textPrefix + t.text
}

func (t *replyTranslator) ingest(event inbound) ([]StreamEvent, bool, error) {
	payload := event.payload
	switch event.kind {
	case "message_start":
		t.active = true
		if t.continuing || (event.messageID != "" && t.messageID != "" && event.messageID != t.messageID) {
			events := t.nextMessage()
			t.messageID = event.messageID
			return events, false, nil
		}
		if t.messageID == "" {
			t.messageID = event.messageID
		}
		return nil, false, nil
	case "text_delta":
		t.active = true
		delta := stringField(payload, "delta")
		if delta == "" {
			return nil, false, nil
		}
		return t.emit(t.addText(delta), false), false, nil
	case "text_complete":
		t.active = true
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
		return t.emit(t.addText(suffix), false), false, nil
	case "thinking_delta":
		t.active = true
		delta := stringField(payload, "delta", "text")
		if delta == "" {
			return nil, false, nil
		}
		t.sawThinking = true
		return t.thinking(t.thinkingRedact.push(delta, false)), false, nil
	case "turn_usage":
		usage := parseUsage(payload)
		if usage == nil {
			return nil, false, nil
		}
		t.hasUsage = true
		return []StreamEvent{{Kind: "turn_usage", Usage: usage}}, false, nil
	case "tool_call":
		t.active = true
		// Quick routes a client tool call by the device that offers the
		// tool, and a pool device serves several conversations in turn:
		// the frame names the conversation that made the call, and another
		// conversation's call is not this client's to answer.
		if session := offloadSession(payload); session != "" && t.owns != nil && !t.owns(session) {
			return []StreamEvent{{Kind: "diagnostic", Diag: &Diagnostic{
				Event: "tool_call",
				Detail: map[string]any{
					"reason":  "another conversation made this call",
					"tool":    stringField(payload, "tool_name"),
					"call":    stringField(payload, "tool_call_id"),
					"session": truncateBytes(session, maxDiagString),
				},
			}}}, false, nil
		}
		block, err := t.decodeTool(payload)
		if err != nil {
			return nil, false, err
		}
		block.Input = t.redact.json(block.Input)
		t.tools = append(t.tools, block)
		t.refusal.standDown()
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
		t.active = true
		more := payload["continuation_expected"] == true
		if len(t.tools) > 0 && !more {
			return nil, false, errors.New("Quick cloud completed while client tools are awaiting results")
		}
		suffix := ""
		if snapshot := stringField(payload, "text"); snapshot != "" {
			var err error
			if suffix, err = t.reconcile(snapshot); err != nil {
				return nil, false, err
			}
		}
		out := t.addText(suffix)
		if more {
			t.continuing = true
			return t.emit(out, false), false, nil
		}
		if !t.textReleased && !t.hasUsage && strings.TrimSpace(t.text) == usageLimitNotice {
			return nil, false, &UpstreamError{Kind: "usage_blocked", Code: "usage_blocked", Msg: usageLimitNotice}
		}
		events := t.emit(out, true)
		if t.refusal != nil && t.refusal.failed {
			return nil, false, softRefusalFailure()
		}
		t.finished = true
		return events, true, nil
	case "stream_ended", "turn_ended", "turn_completed", "chat_complete":
		if event.kind != "stream_ended" && !t.active {
			// Names other clients treat as terminal; at the start of a turn
			// such a frame can only close the previous one.
			return nil, false, nil
		}
		return nil, false, errors.New("Quick cloud stream ended without message_complete")
	case "turn_aborted", "stream_truncated", "turn_failed", "session_error", "stream_error":
		// Quick ended the turn without a reply; a fresh session may not.
		message := stringField(payload, "message", "error", "reason")
		if message == "" {
			message = "Quick cloud ended the turn: " + event.kind
		}
		return nil, false, &UpstreamError{Kind: "error", Code: event.kind, Msg: message, Retryable: true}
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
	case "tool_start":
		// Quick runs its own workspace tools inside a message and resumes
		// its text without a break; official clients show a tool card there.
		t.active = true
		if strings.TrimSpace(t.text) != "" {
			t.toolGap = true
		}
		return nil, false, nil
	case "tool_arguments", "tool_result", "tool_result_projection":
		// Quick's own workspace tools are not caller tools.
		t.active = true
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

// reconcile turns the current message's cumulative text snapshot into the
// not-yet-emitted suffix.
func (t *replyTranslator) reconcile(snapshot string) (string, error) {
	current := t.text[t.messageFrom:]
	if suffix, ok := strings.CutPrefix(snapshot, current); ok {
		return suffix, nil
	}
	if t.textPrefix != "" && !t.later {
		if rest, ok := strings.CutPrefix(snapshot, t.textPrefix); ok {
			if suffix, ok := strings.CutPrefix(rest, current); ok {
				return suffix, nil
			}
			if current == "" {
				return rest, nil
			}
		}
	}
	if strings.HasPrefix(current, snapshot) {
		return "", nil
	}
	return "", errors.New("Quick cloud text snapshot conflicts with streamed text")
}

// nextMessage opens the next message of a multi-step turn. Its text follows
// the previous message's after a blank line, as separate bubbles would read.
func (t *replyTranslator) nextMessage() []StreamEvent {
	t.continuing = false
	t.later = true
	var events []StreamEvent
	if strings.TrimSpace(t.text) != "" && !strings.HasSuffix(t.text, "\n\n") {
		separator := "\n\n"
		if strings.HasSuffix(t.text, "\n") {
			separator = "\n"
		}
		t.text += separator
		events = t.emit(separator, false)
	}
	t.messageFrom = len(t.text)
	return events
}

// addText appends upstream text to the reply and returns the text the client
// gets for it: the same, preceded by a paragraph break when Quick ran one of
// its own tools since the previous text. The break goes to the client only;
// t.text stays exactly what Quick sent, as snapshot reconciliation needs.
func (t *replyTranslator) addText(text string) string {
	gap := ""
	if t.toolGap && strings.TrimSpace(text) != "" {
		t.toolGap = false
		gap = paragraphBreak(t.text, text)
	}
	t.text += text
	return gap + text
}

// paragraphBreak is what puts a blank line between prev and next, counting
// the newlines they already end and start with.
func paragraphBreak(prev, next string) string {
	newlines := len(prev) - len(strings.TrimRight(prev, "\n"))
	newlines += len(next) - len(strings.TrimLeft(next, "\n"))
	switch {
	case newlines >= 2:
		return ""
	case newlines == 1:
		return "\n"
	}
	return "\n\n"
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
// session key. Reasoning still held back goes first: the text ends it.
func (t *replyTranslator) emit(raw string, finish bool) []StreamEvent {
	events := t.thinking(t.thinkingRedact.push("", true))
	// Quick can deliver its quota notice as ordinary text without token usage.
	// Hold a matching prefix so the server can switch accounts before sending it.
	if !t.textReleased {
		t.held += raw
		if !finish && !t.hasUsage && strings.HasPrefix(usageLimitNotice, strings.TrimSpace(t.text)) {
			return events
		}
		t.textReleased = true
		raw, t.held = t.held, ""
	}
	text, refused := t.refusal.push(t.textRedact.push(t.filter.push(raw, finish), finish), finish)
	if refused && !t.shown {
		// The turn fails for a retry; the client saw nothing of it.
		t.refusal.failed = true
		return events
	}
	if text == "" {
		return events
	}
	if t.visible == "" {
		if invisible(text) {
			t.blank += text
			return events
		}
		text, t.blank = t.blank+text, ""
	}
	t.visible += text
	t.shown = true
	return append(events, StreamEvent{Kind: "text_delta", Text: text})
}

// thinking is the event carrying reasoning for the client, if any.
func (t *replyTranslator) thinking(text string) []StreamEvent {
	if text == "" {
		return nil
	}
	t.shown = true
	return []StreamEvent{{Kind: "thinking_delta", Text: text}}
}

// invisible reports text that shows nothing: whitespace, NUL and format
// characters such as zero-width spaces.
func invisible(text string) bool {
	for _, r := range text {
		if r != 0 && !unicode.IsSpace(r) && !unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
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

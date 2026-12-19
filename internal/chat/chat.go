// Package chat holds the protocol-neutral conversation model shared by the
// HTTP layer, the OpenAI converter and the Quick transport.
//
// Messages are Anthropic-shaped: an assistant turn carries text and tool_use
// blocks, a user turn carries text and tool_result blocks. This matches the
// shape Quick keeps on the wire, so tool calls stay structured end to end
// instead of being re-parsed out of assistant text.
package chat

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

// Block is one content block of a message.
type Block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	Content   []Block         `json:"content,omitempty"`
	// Digest identifies an image without carrying its bytes. It participates in
	// the conversation key only; Quick's history import has no image blocks.
	Digest string `json:"digest,omitempty"`
	// Image holds the bytes or URL of an image inside a tool result, which the
	// transport uploads as an attachment. Never serialized: keys and logs see
	// only Digest.
	Image *Image `json:"-"`
	// Cache is the prompt-cache breakpoint the client put on the block
	// (Anthropic's cache_control): how long the prompt up to it stays
	// cached, "5m" or "1h", or "" for none. Only billing reads it: it is not
	// part of the conversation key, and Quick caches on its own.
	Cache string `json:"-"`
}

// Message is one conversation turn.
type Message struct {
	Role   string  `json:"role"`
	Blocks []Block `json:"blocks"`
	// Thinking is the reasoning an assistant turn came back with (Anthropic's
	// thinking blocks, joined). Quick's transport cannot replay it, so only
	// billing reads it: Anthropic keeps it in the prompt of every request
	// that sends it back (Claude Opus 4.5 and later).
	Thinking string `json:"-"`
}

// Tool is a caller-declared function.
type Tool struct {
	Name        string
	Description string
	Schema      json.RawMessage
	// Cache is the tool's prompt-cache breakpoint, as on a Block.
	Cache string `json:"-"`
}

// ToolChoice modes. Quick's cloud agent only chooses tools automatically, so
// Required and Named become a prompt directive instead of an upstream option.
const (
	ChoiceAuto     = "auto"
	ChoiceNone     = "none"
	ChoiceRequired = "required"
	ChoiceNamed    = "named"
)

// ToolChoice is the caller's requested tool policy.
type ToolChoice struct {
	Mode string
	Name string
}

// Image is one attachment extracted from the current turn. File marks a
// document (PDF, text, ...) rather than a picture: it uploads as it is, and the
// image-only checks and conversions do not apply to it. The "image" message
// block that stands for it in a conversation covers both.
type Image struct {
	Name     string
	MimeType string
	Data     []byte
	URL      string
	File     bool
}

// ErrUnreadableImage is a message image that is neither base64 image data nor
// an http(s) URL. The request fails with it: a reply that never saw the image
// would answer a different question.
var ErrUnreadableImage = errors.New("an image in the messages is neither valid base64 image data nor an http(s) URL")

// ImageDigest identifies an image in a conversation key. The bytes never leave
// the upload path; only this digest is replayed.
func ImageDigest(image Image) string {
	if len(image.Data) > 0 {
		sum := sha256.Sum256(image.Data)
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	sum := sha256.Sum256([]byte(image.URL))
	return "url:" + hex.EncodeToString(sum[:])
}

// Request is one turn to run against Quick, including the full history the
// caller supplied. The transport decides whether that history is replayed,
// imported into a fresh cloud session, or already present upstream.
type Request struct {
	Model  string
	System string
	// SystemCache is the system prompt's prompt-cache breakpoint, as on a
	// Block: the one on its last block that has one.
	SystemCache string
	// CacheMarks is how many cache_control breakpoints the client's
	// Messages API request carried, on its tools, system prompt and message
	// blocks; Breakpoints is how many of them the request keeps. Only the
	// request log reads it.
	CacheMarks int
	// Directive holds instructions derived from this request's options
	// (tool_choice, response_format). Clients change them per turn, so they
	// apply to the current turn only and stay out of the conversation key.
	Directive string
	Messages  []Message
	Tools     []Tool
	Choice    ToolChoice
	// NoParallelTools is set when the client asked for at most one tool call
	// per reply (parallel_tool_calls: false, Anthropic's
	// tool_choice.disable_parallel_tool_use). The model may still call tools
	// in parallel; the gateway then hands the calls out one reply at a time.
	NoParallelTools bool
	// MaxTokens is the output limit the request set (max_tokens,
	// max_completion_tokens or max_output_tokens), 0 when it set none.
	// Quick ignores it; the gateway cuts a reply there (server/maxtokens.go).
	MaxTokens int
	Effort    string
	Images    []Image
	// Continued reports that the request continues an earlier response or
	// session that may not be fully visible in Messages (for example a
	// Responses API previous_response_id chain). The soft scheduler's simple
	// one-shot classifier conservatively treats such requests as ordinary.
	Continued bool
	// ThinkingRequested marks a request that explicitly asked for thinking
	// or reasoning in its protocol fields, even when the parsed effort ended
	// up empty or off (for example Anthropic thinking adaptive/enabled with
	// no valid budget, or Responses reasoning with only a summary). The
	// simple one-shot classifier conservatively treats it as ordinary.
	ThinkingRequested bool
}

// Breakpoints is how many prompt-cache breakpoints the request keeps for
// billing: on its tools, its system prompt and its message blocks.
func (r Request) Breakpoints() int {
	n := 0
	for _, tool := range r.Tools {
		if tool.Cache != "" {
			n++
		}
	}
	if r.System != "" && r.SystemCache != "" {
		n++
	}
	for _, message := range r.Messages {
		for _, block := range message.Blocks {
			if block.Cache != "" {
				n++
			}
		}
	}
	return n
}

// Text returns the concatenated text blocks of a message.
func (m Message) Text() string {
	var b strings.Builder
	for _, block := range m.Blocks {
		if block.Type == "text" {
			b.WriteString(block.Text)
		}
	}
	return b.String()
}

// ResultBlocks returns the tool_result blocks of a message.
func (m Message) ResultBlocks() []Block {
	out := make([]Block, 0, len(m.Blocks))
	for _, block := range m.Blocks {
		if block.Type == "tool_result" {
			out = append(out, block)
		}
	}
	return out
}

// ResultImages returns the images carried inside the message's tool results.
func (m Message) ResultImages() []Image {
	var out []Image
	for _, block := range m.Blocks {
		if block.Type != "tool_result" {
			continue
		}
		for _, part := range block.Content {
			if part.Type == "image" && part.Image != nil {
				out = append(out, *part.Image)
			}
		}
	}
	return out
}

// Normalize makes messages safe for both keying and upstream replay: adjacent
// text blocks merge, and empty text blocks are dropped. A "..." text block in
// an assistant reply that calls tools is a client's placeholder, not something
// Quick said, and is dropped too. Roles and tool payloads are preserved
// verbatim, and so are the cache markers and thinking only billing reads.
//
// Adjacent assistant messages merge into the one reply Quick produced: the
// Responses API (Codex) sends a reply's text and each tool call as separate
// items, and without merging their history never matches the pooled session.
func Normalize(messages []Message) []Message {
	out := make([]Message, 0, len(messages))
	for _, message := range messages {
		blocks := make([]Block, 0, len(message.Blocks))
		for _, block := range message.Blocks {
			if block.Type == "text" && block.Text == "" {
				continue
			}
			if block.Type == "text" && len(blocks) > 0 && blocks[len(blocks)-1].Type == "text" {
				blocks[len(blocks)-1].Text += block.Text
				if block.Cache != "" {
					// A breakpoint marks the end of what it covers.
					blocks[len(blocks)-1].Cache = block.Cache
				}
				continue
			}
			blocks = append(blocks, block)
		}
		if len(blocks) == 0 {
			continue
		}
		if n := len(out); n > 0 && out[n-1].Role == message.Role && mergeable(message.Role, out[n-1].Blocks, blocks) {
			out[n-1].Blocks = append(out[n-1].Blocks, blocks...)
			out[n-1].Thinking += message.Thinking
			continue
		}
		out = append(out, Message{Role: message.Role, Blocks: blocks, Thinking: message.Thinking})
	}
	for i := range out {
		if out[i].Role == "assistant" && hasType(out[i].Blocks, "tool_use") {
			out[i].Blocks = withoutPlaceholderText(out[i].Blocks)
		}
	}
	return out
}

// placeholderText is the text some clients put before a tool-only reply when
// they send it back; omp did on 2026-12-02, so the pooled session, keyed
// without it, never matched and every follow-up imported its history anew.
const placeholderText = "..."

// withoutPlaceholderText returns blocks without text that is exactly the
// placeholder. It never edits blocks in place: they may be the caller's.
func withoutPlaceholderText(blocks []Block) []Block {
	out := make([]Block, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == "text" && block.Text == placeholderText {
			continue
		}
		out = append(out, block)
	}
	return out
}

// mergeable reports whether next continues the same turn as prev. User turns
// always merge. An assistant reply is text followed by tool calls, so text
// after a tool call starts a new reply.
func mergeable(role string, prev, next []Block) bool {
	if role == "user" {
		return true
	}
	return !hasType(prev, "tool_use") || !hasType(next, "text")
}

func hasType(blocks []Block, kind string) bool {
	for _, block := range blocks {
		if block.Type == kind {
			return true
		}
	}
	return false
}

// Key is the identity of a replayed conversation prefix. Two requests that
// agree on account, model, system prompt and normalized history may resume the
// same cloud session; anything else starts or imports one. It is the SHA-256
// of the JSON object of the four, the history canonical (keyMemo.key).
func Key(identity, model, system string, messages []Message) string {
	return keyStates.key(identity, model, system, Normalize(messages))
}

// Chain names every prefix of an already normalized history at once:
// Chain(...)[i] identifies messages[:i] under that account, model and
// system prompt. Each entry extends the one before it (ChainNext), so a
// session that gains messages extends its chain instead of rehashing the
// whole history, unlike Key.
func Chain(identity, model, system string, messages []Message) []string {
	seed, _ := json.Marshal(map[string]any{"identity": identity, "model": model, "system": system})
	sum := sha256.Sum256(seed)
	keys := make([]string, 0, len(messages)+1)
	key := hex.EncodeToString(sum[:])
	keys = append(keys, key)
	for _, message := range messages {
		key = ChainNext(key, message)
		keys = append(keys, key)
	}
	return keys
}

// ChainNext extends a Chain key by one message, normalized as Key would.
func ChainNext(key string, message Message) string {
	normalized := Normalize([]Message{message})
	if len(normalized) == 0 {
		normalized = []Message{{Role: message.Role}}
	}
	encoded, _ := json.Marshal(canonicalMessage(normalized[0]))
	hash := sha256.New()
	hash.Write([]byte(key))
	hash.Write(encoded)
	return hex.EncodeToString(hash.Sum(nil))
}

// canonicalMessage is what a key encodes of a message. A field it reads has
// to be written by nameWriter too, or the key memo mistakes histories that
// differ in it for one another.
func canonicalMessage(message Message) any {
	blocks := make([]any, 0, len(message.Blocks))
	for _, block := range message.Blocks {
		switch block.Type {
		case "text":
			blocks = append(blocks, map[string]any{"type": "text", "text": block.Text})
		case "tool_use":
			blocks = append(blocks, map[string]any{
				"type": "tool_use", "id": ToolID(block.ID), "name": block.Name,
				"input": rawObject(block.Input),
			})
		case "tool_result":
			content := make([]any, 0, len(block.Content))
			for _, part := range block.Content {
				if part.Type == "image" {
					content = append(content, map[string]any{"type": "image", "digest": part.Digest})
					continue
				}
				content = append(content, map[string]any{"type": "text", "text": part.Text})
			}
			blocks = append(blocks, map[string]any{
				"type": "tool_result", "tool_use_id": ToolID(block.ToolUseID),
				"is_error": block.IsError, "content": content,
			})
		case "image":
			blocks = append(blocks, map[string]any{"type": "image", "digest": block.Digest})
		}
	}
	return map[string]any{"role": message.Role, "blocks": blocks}
}

// toolIDPrefixes are the tool call id prefixes of Anthropic ("toolu_"), Chat
// Completions ("call_") and Responses ("fc_"). Something in front of the
// gateway puts one in front of the ids it returned: in production on
// 2026-12-10..12, clients (claude-code, node, Codex Desktop) sent back 2,468
// ids that were "toolu_" and a UUID this gateway produced, and each of those
// conversations imported its history again on every turn.
var toolIDPrefixes = []string{"toolu_", "call_", "fc_"}

// ToolID is the id a tool call is known by in a conversation key and when a
// result is matched to its call. Quick names its calls with lowercase UUIDs,
// and clients send some back changed: under one of toolIDPrefixes, without
// their hyphens (11 a day in production), in upper case. A UUID in any of
// those forms is the call it names, written as Quick writes it; any other id
// is its own.
func ToolID(id string) string {
	for _, prefix := range toolIDPrefixes {
		if rest, ok := strings.CutPrefix(id, prefix); ok {
			if uuid, ok := canonicalUUID(rest); ok {
				return uuid
			}
		}
	}
	if uuid, ok := canonicalUUID(id); ok {
		return uuid
	}
	return id
}

// canonicalUUID writes s, a UUID in either case with or without its hyphens,
// in the lowercase 8-4-4-4-12 form.
func canonicalUUID(s string) (string, bool) {
	hexDigits := s
	if len(s) == 36 {
		if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
			return "", false
		}
		hexDigits = s[:8] + s[9:13] + s[14:18] + s[19:23] + s[24:]
	}
	if len(hexDigits) != 32 {
		return "", false
	}
	for i := range len(hexDigits) {
		if c := hexDigits[i]; !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return "", false
		}
	}
	h := strings.ToLower(hexDigits)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], true
}

func rawObject(raw json.RawMessage) any {
	if len(raw) == 0 {
		return map[string]any{}
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return string(raw)
	}
	return value
}

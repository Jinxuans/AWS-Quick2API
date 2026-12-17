package convlog

// TurnStart opens a request: what was asked for and how much history came.
type TurnStart struct {
	Parent    string `json:"parent,omitempty"`
	Model     string `json:"model"`
	Mode      string `json:"mode,omitempty"`
	Effort    string `json:"effort,omitempty"`
	Stream    bool   `json:"stream"`
	SystemSHA string `json:"system_sha,omitempty"`
	ToolsSHA  string `json:"tools_sha,omitempty"`
	Tools     int    `json:"tools"`
	Msgs      int    `json:"msgs"`
	Images    int    `json:"images,omitempty"`
	// Key is the id of the inference key the request came with, as the
	// console's key list shows it; empty for the console's playground.
	Key string `json:"key,omitempty"`
	// CacheControl counts a Messages API request's prompt-cache
	// breakpoints; nil for the other APIs, which have none.
	CacheControl *CacheMarks `json:"cache_control,omitempty"`
}

// CacheMarks are a Messages API request's prompt-cache breakpoints
// (cache_control): Sent is how many it carried, Used how many the gateway
// keeps for billing. Sent 0 means none reached the gateway: the client sent
// none, or something on the way removed them. The rest of Sent sat where the
// gateway keeps none (thinking and server-tool blocks, mid-conversation
// system turns, the blocks inside a tool result) or merged with another (the
// system prompt's blocks, adjacent text blocks).
type CacheMarks struct {
	Sent int `json:"sent"`
	Used int `json:"used"`
}

// Message is one message's shape without its content. Partial marks a reply
// that never completed: what the client was sent before it left or the
// stream failed.
type Message struct {
	Role    string  `json:"role"`
	Partial bool    `json:"partial,omitempty"`
	Blocks  []Block `json:"blocks"`
}

// ContentMessage is one message's text, written to the session's content
// file. It mirrors the request's metadata message line of the same position,
// block for block.
type ContentMessage struct {
	Role    string         `json:"role"`
	Reply   bool           `json:"reply"`
	Partial bool           `json:"partial"`
	Blocks  []ContentBlock `json:"blocks"`
}

// ContentBlock is one block's text, verbatim: the text itself, tool arguments
// as JSON, or a tool result's text. Bytes is its UTF-8 length. Media lists the
// images and files an image block or a tool result carried.
type ContentBlock struct {
	Type      string         `json:"type"`
	Text      string         `json:"text"`
	ID        string         `json:"id,omitempty"`
	Name      string         `json:"name,omitempty"`
	ToolUseID string         `json:"tool_use_id,omitempty"`
	IsError   bool           `json:"is_error,omitempty"`
	Bytes     int            `json:"bytes"`
	Media     []ContentMedia `json:"media,omitempty"`
}

// ContentMedia is one image or file of a request. Stored says its bytes are in
// the media store under Digest (the sha256 of the bytes). A URL attachment
// keeps its URL instead of bytes. Note says why nothing is stored:
// "too_large", "write_failed", or "not_available" for an attachment the
// request only referred to by digest, whose bytes no earlier request stored.
type ContentMedia struct {
	Kind   string `json:"kind"` // "image" or "file"
	Name   string `json:"name,omitempty"`
	Mime   string `json:"mime,omitempty"`
	Size   int    `json:"size,omitempty"`
	Digest string `json:"digest,omitempty"`
	Stored bool   `json:"stored"`
	URL    string `json:"url,omitempty"`
	Note   string `json:"note,omitempty"`
}

// ContentSystem is a system prompt, written once per session file and sha.
type ContentSystem struct {
	SHA   string `json:"sha"`
	Text  string `json:"text"`
	Bytes int    `json:"bytes"`
}

// Block is one content block's shape. Chars counts text and thinking
// characters; Bytes sizes tool arguments and tool output.
type Block struct {
	Type      string `json:"type"`
	Chars     int    `json:"chars,omitempty"`
	Bytes     int    `json:"bytes,omitempty"`
	ID        string `json:"id,omitempty"`
	Name      string `json:"name,omitempty"`
	ToolUseID string `json:"tool_use_id,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
}

// Attempt is one try on one account. Path is how the turn reached its cloud
// session ("reuse", "reattach", "branch", "recap", "import" or "new"); Reason
// says why a pooled session could not be reused. Thread is the cloud session,
// as runtime log lines name it.
type Attempt struct {
	N        int    `json:"n"`
	Account  string `json:"account"`
	Sticky   bool   `json:"sticky,omitempty"`
	Path     string `json:"path,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Imported int    `json:"imported,omitempty"`
	// HistoryParts counts the leading parts of the new user message imported
	// as history instead of staged.
	HistoryParts int    `json:"history_parts,omitempty"`
	Thread       string `json:"thread,omitempty"`
	// Warm marks an attempt that ran on a spare socket dialed ahead of time;
	// SpareAgeMs is how long that socket had waited for it.
	Warm       bool  `json:"warm,omitempty"`
	SpareAgeMs int64 `json:"spare_age_ms,omitempty"`
}

// AttemptEnd closes an attempt. Retry names the recovery the gateway chose
// after a failed attempt.
type AttemptEnd struct {
	N      int  `json:"n"`
	OK     bool `json:"ok"`
	Frames int  `json:"frames,omitempty"`
	// UsageFrames counts the turn_usage frames Quick sent in the attempt,
	// staged parts included; UsageRepeats those of them equal to the frame
	// before and not counted. UsageMode is how a reply's frames after its
	// first were combined: "single" (none had another), "summed",
	// "cumulative" (a frame covering the reply's usage so far replaced it)
	// or "mixed".
	UsageFrames  int    `json:"usage_frames,omitempty"`
	UsageRepeats int    `json:"usage_repeats,omitempty"`
	UsageMode    string `json:"usage_mode,omitempty"`
	// Usage is what Quick reported for this attempt, also when the attempt
	// failed and was retried; the request's turn_end usage adds all of them.
	Usage *Usage `json:"usage,omitempty"`
	Retry string `json:"retry,omitempty"`
	Error *Error `json:"error,omitempty"`
}

// Error is an error code with its upstream message.
type Error struct {
	Code string `json:"code"`
	Msg  string `json:"msg,omitempty"`
}

// Diagnostic is evidence about one attempt that its other lines do not
// carry, such as Quick's permission requests and its raw error frames.
// Detail holds sizes, ids and Quick's own fields, never conversation text.
type Diagnostic struct {
	N      int            `json:"n"`
	Event  string         `json:"event"`
	Detail map[string]any `json:"detail,omitempty"`
}

// Usage is a usage report, before any protocol conversion: Quick's own, or
// the gateway's count. CacheWrite1h is the part of CacheWrite cached for an
// hour, which only the gateway's count names.
type Usage struct {
	Input        int `json:"input"`
	CacheRead    int `json:"cache_read"`
	CacheWrite   int `json:"cache_write"`
	CacheWrite1h int `json:"cache_write_1h,omitempty"`
	Output       int `json:"output"`
}

// TurnEnd closes a request. Stop is the reply's finish reason; Close says
// what became of the cloud session.
type TurnEnd struct {
	Key       string `json:"key,omitempty"`
	Status    string `json:"status"`
	Stop      string `json:"stop,omitempty"`
	Close     string `json:"close,omitempty"`
	HTTP      int    `json:"http"`
	LatencyMs int64  `json:"latency_ms"`
	TTFTMs    int64  `json:"ttft_ms,omitempty"`
	Attempts  int    `json:"attempts"`
	Usage     *Usage `json:"usage,omitempty"`
	// Local is the gateway's own count of the client's request (billing_mode
	// local), recorded for every key next to Usage; BilledLocal says the key
	// was charged Local rather than Usage.
	Local       *Usage `json:"local,omitempty"`
	BilledLocal bool   `json:"billed_local,omitempty"`
	// ServedModel is the model Quick reported serving the reply, as Quick
	// names it (us.anthropic.claude-opus-5-5); "" when it sent no usage.
	ServedModel string `json:"served_model,omitempty"`
	Error       *Error `json:"error,omitempty"`
}

// Rejected is a request refused before it reached a conversation.
type Rejected struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	HTTP   int    `json:"http"`
	Error  *Error `json:"error,omitempty"`
	Client string `json:"client,omitempty"`
	Remote string `json:"remote,omitempty"`
}

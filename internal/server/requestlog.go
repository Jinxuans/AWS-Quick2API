package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
	"quick2api/internal/config"
	"quick2api/internal/convlog"
	"quick2api/internal/quick"
)

// SetConversationLog enables per-conversation request logging; nil disables it.
func (s *Server) SetConversationLog(l *convlog.Logger) {
	s.convlog = l
}

// conversationKey identifies a history for the conversation log. Unlike the
// session pool key it omits the account and the agent mode, so a conversation
// stays in one file when it switches model or moves to another account.
func conversationKey(system string, messages []chat.Message) string {
	if len(messages) == 0 {
		return ""
	}
	return chat.Key("", "", system, messages)
}

// requestLog records one completion request in the conversation log. A nil
// *requestLog records nothing, so call sites never check whether logging is on.
type requestLog struct {
	turn     *convlog.Turn
	system   string
	messages []chat.Message
	started  time.Time
	ended    bool

	attempts int
	account  string // the current attempt's account
	// failed is a setup failure not yet written: its recovery is known only
	// once the next attempt starts or the turn ends.
	failed   error
	frames   int
	firstOut time.Time
	thinking int
	// usageFrames and usageRepeats are the current attempt's turn_usage
	// frames and, among them, those taken for a repeat; usageMode is how
	// the others were combined.
	usageFrames  int
	usageRepeats int
	usageMode    string

	completed bool
	reply     *chat.Message
	pooled    bool
	// warm reports that the current attempt ran on a spare socket.
	warm bool

	// streamed is the current attempt's reply as it arrived, without its
	// thinking: what a reply that never completes is recorded from.
	streamed []streamedBlock

	// content is the content logging mode, "all" or "errors"; "" records no
	// text. An "errors" request keeps its text in pendingSystem and pending
	// until its outcome is known. Text is recorded verbatim: the console that
	// shows it is admin-only.
	content       string
	pendingSystem *convlog.ContentSystem
	pending       []convlog.ContentMessage
	thinkingText  strings.Builder

	// images holds the request's attachments by their digest; held, those
	// whose bytes a content line refers to, by the digest that names the stored
	// file. Bytes reach the media store together with the content they belong
	// to, so a request whose content is dropped stores none.
	images map[string]chat.Image
	held   map[string]chat.Image
}

// streamedBlock is one block of a streamed reply: a text run, or a tool call
// in block. text holds the run only when content is recorded.
type streamedBlock struct {
	block chat.Block
	text  *strings.Builder
	chars int
}

// turnOutcome is how a request finished, as the HTTP layer saw it.
type turnOutcome struct {
	status     string
	httpStatus int
	finish     string
	usage      *quick.TurnUsage
	// local is the gateway's own count of the request (billing.go);
	// billedLocal says its key was charged that, not usage.
	local       *quick.TurnUsage
	billedLocal bool
	errMsg      string
	// cached marks a reply served from the reply cache: it opened no session.
	cached bool
}

func (s *Server) beginRequestLog(r *http.Request, id string, opts completionOptions, started time.Time) *requestLog {
	if s.convlog == nil {
		return nil
	}
	if marker, ok := r.Context().Value(rejectKey{}).(*rejectMarker); ok {
		marker.logged = true
	}
	request := opts.request
	messages := chat.Normalize(request.Messages)
	parent := ""
	if len(messages) > 1 {
		parent = conversationKey(request.System, messages[:len(messages)-1])
	}
	start := convlog.TurnStart{
		Model:  opts.modelEcho,
		Mode:   opts.target.AgentMode,
		Effort: opts.target.ThinkingEffort,
		Stream: opts.stream,
		Tools:  len(request.Tools),
		Msgs:   len(messages),
		Images: len(request.Images),
	}
	if key := requestKey(r.Context()); key != "" {
		start.Key = keyID(key)
	}
	if opts.protocol == "anthropic" {
		start.CacheControl = &convlog.CacheMarks{Sent: request.CacheMarks, Used: request.Breakpoints()}
	}
	if request.System != "" {
		start.SystemSHA = shortHash([]byte(request.System))
	}
	if len(request.Tools) > 0 {
		encoded, _ := json.Marshal(request.Tools)
		start.ToolsSHA = shortHash(encoded)
	}
	turn := s.convlog.Begin(parent, id, convlog.Session{Protocol: opts.protocol, Client: clientName(r)}, start)
	// A new file gets the whole history it starts from; a continued one only
	// the message this request adds.
	logged := messages
	if !turn.New && len(messages) > 0 {
		logged = messages[len(messages)-1:]
	}
	l := &requestLog{turn: turn, system: request.System, messages: messages, started: started}
	if mode := s.contentLogMode(); mode == config.ContentAll || mode == config.ContentErrors {
		l.content = mode
		if request.System != "" {
			l.recordSystem(convlog.ContentSystem{SHA: start.SystemSHA, Text: request.System, Bytes: len(request.System)})
		}
		l.images = make(map[string]chat.Image, len(request.Images))
		for _, image := range request.Images {
			l.images[chat.ImageDigest(image)] = image
		}
		if mode == config.ContentAll {
			l.retainHistoryMedia(messages)
		}
	}
	for _, message := range logged {
		turn.Message(messageShape(message, 0))
		if l.content != "" {
			l.recordContent(l.contentMessage(message, false, false))
		}
	}
	return l
}

// sessionID is the conversation log session the request was written to; ""
// when request logging is off.
func (l *requestLog) sessionID() string {
	if l == nil {
		return ""
	}
	return l.turn.SessionID()
}

// sessionNew reports that the request started its session.
func (l *requestLog) sessionNew() bool {
	return l != nil && l.turn != nil && l.turn.New
}

// warmSpare reports that the answering attempt ran on a spare socket.
func (l *requestLog) warmSpare() bool {
	return l != nil && l.warm
}

// attempt records the account and cloud session one try used.
func (l *requestLog) attempt(account string, sticky bool, route quick.Route) {
	if l == nil {
		return
	}
	l.closeFailed(account)
	l.attempts++
	// A retry answers from scratch; the failed try's output is not the reply.
	l.streamed = nil
	l.thinking = 0
	l.thinkingText.Reset()
	l.account = account
	l.warm = route.Warm
	l.frames = 0
	l.usageFrames, l.usageRepeats, l.usageMode = 0, 0, ""
	l.turn.Attempt(convlog.Attempt{
		N:            l.attempts,
		Account:      account,
		Sticky:       sticky,
		Path:         route.Path,
		Reason:       route.Reason,
		Detail:       route.Detail,
		Imported:     route.Imported,
		HistoryParts: route.HistoryParts,
		Thread:       route.Thread,
		Warm:         route.Warm,
		SpareAgeMs:   route.SpareAge.Milliseconds(),
	})
}

// prioritySelect records the soft scheduling decision for the upcoming
// attempt (l.attempts+1, matching the attempt number rl.attempt will assign).
func (l *requestLog) prioritySelect(account, tier, fallback, via string, simple bool) {
	if l == nil || l.turn == nil {
		return
	}
	l.turn.Diagnostic(convlog.Diagnostic{N: l.attempts + 1, Event: "priority_select", Detail: map[string]any{
		"account": account, "tier": tier, "fallback": fallback, "via": via, "simple": simple,
	}})
}

// attemptFailed notes that the current attempt's session never started.
func (l *requestLog) attemptFailed(err error) {
	if l != nil && err != nil {
		l.failed = err
	}
}

// refreshRejected records the sign-in service's refusal of a token refresh the
// request needed, with its answer. Other refresh failures (the network, a
// timeout) have no answer to record.
func (l *requestLog) refreshRejected(account string, err error) {
	var refusal *auth.RefreshError
	if l == nil || !errors.As(err, &refusal) {
		return
	}
	l.turn.Diagnostic(convlog.Diagnostic{N: l.attempts, Event: "oidc_refresh_rejected", Detail: map[string]any{
		"account": account, "status": refusal.Status, "code": refusal.Code, "body": refusal.Body,
	}})
}

// queuedToolCall notes that the attempt's reply was a tool call taken from
// Quick's queue, which has no usage of its own.
func (l *requestLog) queuedToolCall() {
	if l == nil {
		return
	}
	l.turn.Diagnostic(convlog.Diagnostic{N: l.attempts, Event: "queued_tool_call"})
}

// rotationSummary records one request's account-rotation shape: how many
// attempts it made, how many different accounts it tried, and why it
// stopped rotating — "ok", "rotation_cap", "same_error", "client_gone",
// "no_account", or the specific error code for an unrelated terminal
// failure (see docs/internal/gateway-ban-hardening-plan.md task 1).
func (l *requestLog) rotationSummary(attempts, accounts int, stopReason string) {
	if l == nil {
		return
	}
	l.turn.Diagnostic(convlog.Diagnostic{N: l.attempts, Event: "rotation_summary", Detail: map[string]any{
		"attempts": attempts, "distinct_accounts": accounts, "stop_reason": stopReason,
	}})
}

// closeFailed writes the pending setup failure with the recovery that
// followed it. next is the account of the next attempt, "" when the turn ends.
func (l *requestLog) closeFailed(next string) {
	if l.failed == nil {
		return
	}
	err := l.failed
	l.failed = nil
	end := convlog.AttemptEnd{N: l.attempts, Error: logError(startErrorCode(err), err.Error())}
	var authErr *quick.AuthError
	switch {
	case next == "":
	case next != l.account:
		end.Retry = "rotate_account"
	case errors.As(err, &authErr):
		end.Retry = "auth_refresh"
	default:
		end.Retry = "retry"
	}
	l.turn.AttemptEnd(end)
}

// startErrorCode is the most specific code for a setup failure.
func startErrorCode(err error) string {
	var upstream *quick.UpstreamError
	if errors.As(err, &upstream) {
		return upstream.Code
	}
	_, code := classifyStartError(err)
	return code
}

// attemptDone closes an attempt from the directive its stream produced.
func (l *requestLog) attemptDone(d retryDirective) {
	if l == nil {
		return
	}
	end := convlog.AttemptEnd{N: l.attempts, Frames: l.frames, UsageFrames: l.usageFrames, UsageRepeats: l.usageRepeats, UsageMode: l.usageMode, Usage: logUsage(d.usage), Retry: d.kind}
	end.OK = d.kind == "" && d.status == "ok"
	if !end.OK {
		end.Error = logError(d.status, d.errMsg)
	}
	l.turn.AttemptEnd(end)
}

// observe notes the stream events the log reports on.
func (l *requestLog) observe(event quick.StreamEvent) {
	if l == nil {
		return
	}
	switch event.Kind {
	case "text_delta":
		l.output()
		l.streamText(event.Text)
	case "tool_use":
		l.output()
		if tool := event.Tool; tool != nil {
			l.streamed = append(l.streamed, streamedBlock{block: chat.Block{Type: "tool_use", ID: tool.ID, Name: tool.Name, Input: tool.Input}})
		}
	case "thinking_delta":
		l.output()
		l.thinking += utf8.RuneCountInString(event.Text)
		if l.content != "" {
			l.thinkingText.WriteString(event.Text)
		}
	case "sent":
		l.frames = event.Frames
	case "turn_usage":
		l.usageFrames, l.usageRepeats, l.usageMode = event.UsageFrames, event.UsageRepeats, event.UsageMode
	case "diagnostic":
		if event.Diag != nil {
			l.turn.Diagnostic(convlog.Diagnostic{N: l.attempts, Event: event.Diag.Event, Detail: event.Diag.Detail})
		}
	case "complete":
		l.completed = true
		l.reply = event.Reply
		l.pooled = event.Pooled
	}
}

func (l *requestLog) output() {
	if l.firstOut.IsZero() {
		l.firstOut = time.Now()
	}
}

// streamText extends the reply's current text run, or starts one after a
// tool call.
func (l *requestLog) streamText(text string) {
	if text == "" {
		return
	}
	if n := len(l.streamed); n == 0 || l.streamed[n-1].block.Type != "text" {
		run := streamedBlock{block: chat.Block{Type: "text"}}
		if l.content != "" {
			run.text = &strings.Builder{}
		}
		l.streamed = append(l.streamed, run)
	}
	run := &l.streamed[len(l.streamed)-1]
	run.chars += utf8.RuneCountInString(text)
	if run.text != nil {
		run.text.WriteString(text)
	}
}

// cutByRequest reports a reply the gateway stopped where its request asked it
// to end, at a stop sequence or at its output limit: Quick never finished it.
func cutByRequest(finish string) bool {
	return finish == "stop_sequence" || finish == "length"
}

// end writes the reply's shape and turn_end. Only the first call counts, so a
// deferred end can cover early returns.
func (l *requestLog) end(ctx context.Context, out turnOutcome) {
	if l == nil || l.ended {
		return
	}
	l.ended = true
	l.closeFailed("")
	l.writeReply()

	status := out.status
	closeReason := ""
	switch {
	case out.cached:
		closeReason = "reply_cache"
	case l.completed && l.pooled:
		closeReason = "pooled"
	case l.completed:
		closeReason = "closed"
	case cutByRequest(out.finish):
		closeReason = out.finish
	case ctx.Err() != nil:
		closeReason = "client_gone"
	case l.attempts > 0:
		closeReason = "turn_failed"
	}
	if status == "ok" && !l.completed && !cutByRequest(out.finish) {
		// The stream ended without Quick's completion: the client left.
		status = "incomplete"
		if ctx.Err() != nil {
			status = "client_gone"
		}
	}

	end := convlog.TurnEnd{
		Status:    status,
		Stop:      out.finish,
		Close:     closeReason,
		HTTP:      out.httpStatus,
		LatencyMs: time.Since(l.started).Milliseconds(),
		Attempts:  l.attempts,
	}
	if !l.firstOut.IsZero() {
		end.TTFTMs = l.firstOut.Sub(l.started).Milliseconds()
	}
	if u := out.usage; u != nil {
		end.Usage = logUsage(u)
		end.ServedModel = servedModelID(u)
	}
	if l := out.local; l != nil {
		end.Local = &convlog.Usage{Input: l.InputTokens, CacheRead: l.CacheReadTokens, CacheWrite: l.CacheWriteTokens, CacheWrite1h: l.CacheWrite1hTokens, Output: l.OutputTokens}
		end.BilledLocal = out.billedLocal
	}
	if status != "ok" {
		end.Error = logError(out.status, out.errMsg)
	}
	key := ""
	if l.completed && l.reply != nil {
		history := make([]chat.Message, 0, len(l.messages)+1)
		history = append(history, l.messages...)
		history = append(history, *l.reply)
		key = conversationKey(l.system, history)
	}
	if l.content == config.ContentErrors && status != "ok" {
		if l.pendingSystem != nil {
			l.turn.System(*l.pendingSystem)
		}
		for i := range l.pending {
			l.storeMedia(&l.pending[i])
			l.turn.Content(l.pending[i])
		}
	}
	l.pendingSystem, l.pending = nil, nil
	l.turn.End(key, end)
}

// logUsage converts Quick's usage for the request log; nil when Quick
// reported nothing.
func logUsage(u *quick.TurnUsage) *convlog.Usage {
	if u == nil {
		return nil
	}
	return &convlog.Usage{Input: u.InputTokens, CacheRead: u.CacheReadTokens, CacheWrite: u.CacheWriteTokens, Output: u.OutputTokens}
}

// writeReply writes the reply message whenever the reply produced output: the
// completed reply, or what streamed before it broke off, marked partial.
func (l *requestLog) writeReply() {
	if l.completed {
		reply := chat.Message{Role: "assistant"}
		if l.reply != nil {
			reply = *l.reply
		}
		if len(reply.Blocks) == 0 && l.thinking == 0 {
			return
		}
		l.turn.Message(messageShape(reply, l.thinking))
		if l.content != "" {
			message := l.contentMessage(reply, true, false)
			message.Blocks = append(l.thinkingContent(), message.Blocks...)
			l.recordContent(message)
		}
		return
	}
	if len(l.streamed) == 0 && l.thinking == 0 {
		return
	}
	shape := convlog.Message{Role: "assistant", Partial: true, Blocks: make([]convlog.Block, 0, len(l.streamed)+1)}
	if l.thinking > 0 {
		shape.Blocks = append(shape.Blocks, convlog.Block{Type: "thinking", Chars: l.thinking})
	}
	for _, run := range l.streamed {
		if run.block.Type == "text" {
			shape.Blocks = append(shape.Blocks, convlog.Block{Type: "text", Chars: run.chars})
			continue
		}
		shape.Blocks = append(shape.Blocks, messageShape(chat.Message{Blocks: []chat.Block{run.block}}, 0).Blocks...)
	}
	l.turn.Message(shape)
	if l.content == "" {
		return
	}
	message := convlog.ContentMessage{Role: "assistant", Reply: true, Partial: true, Blocks: l.thinkingContent()}
	for _, run := range l.streamed {
		if run.block.Type != "text" {
			message.Blocks = append(message.Blocks, l.contentBlock(run.block))
			continue
		}
		text := run.text.String()
		message.Blocks = append(message.Blocks, convlog.ContentBlock{Type: "text", Text: text, Bytes: len(text)})
	}
	l.recordContent(message)
}

// thinkingContent is the reply's thinking block, leading as in messageShape.
func (l *requestLog) thinkingContent() []convlog.ContentBlock {
	if l.thinking == 0 {
		return nil
	}
	text := l.thinkingText.String()
	return []convlog.ContentBlock{{Type: "thinking", Text: text, Bytes: len(text)}}
}

// recordSystem writes the system prompt, or holds it for an "errors" request.
func (l *requestLog) recordSystem(system convlog.ContentSystem) {
	if l.content == config.ContentAll {
		l.turn.System(system)
		return
	}
	l.pendingSystem = &system
}

// recordContent writes a message's text, or holds it for an "errors" request.
func (l *requestLog) recordContent(message convlog.ContentMessage) {
	if l.content == config.ContentAll {
		l.storeMedia(&message)
		l.turn.Content(message)
		return
	}
	l.pending = append(l.pending, message)
}

// contentMessage is message's text, block for block as messageShape.
func (l *requestLog) contentMessage(message chat.Message, reply, partial bool) convlog.ContentMessage {
	out := convlog.ContentMessage{Role: message.Role, Reply: reply, Partial: partial, Blocks: make([]convlog.ContentBlock, 0, len(message.Blocks)+1)}
	for _, block := range message.Blocks {
		out.Blocks = append(out.Blocks, l.contentBlock(block))
	}
	return out
}

func (l *requestLog) contentBlock(block chat.Block) convlog.ContentBlock {
	item := convlog.ContentBlock{Type: block.Type}
	switch block.Type {
	case "text", "thinking":
		item.Text = block.Text
	case "tool_use":
		item.ID = block.ID
		item.Name = block.Name
		item.Text = string(block.Input)
	case "tool_result":
		item.ToolUseID = block.ToolUseID
		item.IsError = block.IsError
		item.Text = resultText(block.Content)
		for _, part := range block.Content {
			if part.Type == "image" {
				item.Media = append(item.Media, l.mediaOf(part))
			}
		}
	case "image":
		item.Text = "[image]"
		item.Media = []convlog.ContentMedia{l.mediaOf(block)}
	default:
		item.Text = "[" + block.Type + "]"
	}
	item.Bytes = len(item.Text)
	return item
}

// mediaOf describes an image or file block of the request for its content
// line. The bytes are held for storeMedia, which writes them with the line.
func (l *requestLog) mediaOf(block chat.Block) convlog.ContentMedia {
	image, ok := l.images[block.Digest]
	if block.Image != nil {
		image, ok = *block.Image, true
	}
	media := convlog.ContentMedia{Kind: "image", Digest: mediaDigest(block.Digest)}
	if !ok {
		// An attachment of an earlier turn: later requests resend only its
		// digest. storeMedia finds out whether an earlier request kept it.
		return media
	}
	if image.File {
		media.Kind = "file"
	}
	media.Name = clipName(image.Name)
	media.Mime = image.MimeType
	switch {
	case len(image.Data) > 0:
		if media.Digest == "" {
			media.Digest = convlog.MediaDigest(image.Data)
		}
		if media.Mime == "" {
			media.Mime = http.DetectContentType(image.Data[:min(len(image.Data), 512)])
		}
		media.Size = len(image.Data)
		if l.held == nil {
			l.held = make(map[string]chat.Image)
		}
		l.held[media.Digest] = image
	case image.URL != "":
		media.Digest = ""
		media.URL = image.URL
	}
	return media
}

// storeMedia writes the bytes of the message's attachments to the media store
// and says on each whether they are there. An attachment whose bytes this
// request does not carry is stored when an earlier request kept it.
func (l *requestLog) storeMedia(message *convlog.ContentMessage) {
	for i := range message.Blocks {
		media := message.Blocks[i].Media
		for j := range media {
			m := &media[j]
			if m.Digest == "" {
				continue
			}
			if image, held := l.held[m.Digest]; held {
				if err := l.turn.StoreMedia(m.Digest, m.Mime, m.Name, image.Data); err != nil {
					m.Note = mediaNote(err)
				} else {
					m.Stored = true
				}
				continue
			}
			if l.turn.RetainMedia(m.Digest) {
				m.Stored = true
			} else {
				m.Note = "not_available"
			}
		}
	}
}

// retainHistoryMedia keeps the attachments of the history a request resends
// from expiring while the conversation goes on.
func (l *requestLog) retainHistoryMedia(messages []chat.Message) {
	retain := func(digest string) {
		if id := mediaDigest(digest); id != "" {
			l.turn.RetainMedia(id)
		}
	}
	for _, message := range messages {
		for _, block := range message.Blocks {
			if block.Type == "image" {
				retain(block.Digest)
			}
			for _, part := range block.Content {
				if part.Type == "image" {
					retain(part.Digest)
				}
			}
		}
	}
}

// mediaDigest is the store's name for an attachment, from the block digest
// "sha256:<hex>"; "" for an attachment known only by URL.
func mediaDigest(blockDigest string) string {
	if id, ok := strings.CutPrefix(blockDigest, "sha256:"); ok && convlog.ValidMediaDigest(id) {
		return id
	}
	return ""
}

func mediaNote(err error) string {
	if errors.Is(err, convlog.ErrMediaTooLarge) {
		return "too_large"
	}
	log.Printf("[request-log] storing an attachment failed: %v", err)
	return "write_failed"
}

// clipName keeps a client-chosen file name from bloating the log.
func clipName(name string) string {
	if utf8.RuneCountInString(name) <= 200 {
		return name
	}
	return string([]rune(name)[:200])
}

// resultText joins a tool result's text. Non-text blocks become a placeholder.
func resultText(blocks []chat.Block) string {
	var out strings.Builder
	for i, block := range blocks {
		if i > 0 {
			out.WriteByte('\n')
		}
		switch block.Type {
		case "text":
			out.WriteString(block.Text)
		case "image":
			out.WriteString("[image]")
		default:
			out.WriteString("[" + block.Type + "]")
		}
	}
	return out.String()
}

func messageShape(message chat.Message, thinking int) convlog.Message {
	shape := convlog.Message{Role: message.Role, Blocks: make([]convlog.Block, 0, len(message.Blocks)+1)}
	if thinking > 0 {
		shape.Blocks = append(shape.Blocks, convlog.Block{Type: "thinking", Chars: thinking})
	}
	for _, block := range message.Blocks {
		item := convlog.Block{Type: block.Type}
		switch block.Type {
		case "text", "thinking":
			item.Chars = utf8.RuneCountInString(block.Text)
		case "tool_use":
			item.ID = block.ID
			item.Name = block.Name
			item.Bytes = len(block.Input)
		case "tool_result":
			item.ToolUseID = block.ToolUseID
			item.IsError = block.IsError
			item.Bytes = contentBytes(block.Content)
		}
		shape.Blocks = append(shape.Blocks, item)
	}
	return shape
}

func contentBytes(blocks []chat.Block) int {
	total := 0
	for _, block := range blocks {
		total += len(block.Text) + len(block.Input) + contentBytes(block.Content)
	}
	return total
}

func logError(code, message string) *convlog.Error {
	if code == "" {
		code = "error"
	}
	return &convlog.Error{Code: code, Msg: message}
}

func shortHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

func clientName(r *http.Request) string {
	agent := r.Header.Get("User-Agent")
	if len(agent) > 120 {
		agent = agent[:120]
	}
	return agent
}

type rejectKey struct{}

// rejectMarker tells withRequestLog that the request reached the
// conversation log, so its failure is already recorded there.
type rejectMarker struct{ logged bool }

// withRequestLog records requests refused before reaching a conversation:
// bad API keys, malformed bodies, unknown models.
func (s *Server) withRequestLog(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.convlog == nil {
			next(w, r)
			return
		}
		marker := &rejectMarker{}
		r = r.WithContext(context.WithValue(r.Context(), rejectKey{}, marker))
		recorder := &statusRecorder{ResponseWriter: w}
		next(recorder, r)
		if marker.logged || recorder.status < http.StatusBadRequest {
			return
		}
		s.convlog.Reject(convlog.Rejected{
			Method: r.Method,
			Path:   r.URL.Path,
			HTTP:   recorder.status,
			Error:  rejectedError(recorder.body),
			Client: clientName(r),
			Remote: s.clientIP(r),
		})
	}
}

// rejectedError reads code and message from any of the protocols' error bodies.
func rejectedError(body []byte) *convlog.Error {
	var parsed struct {
		Error struct {
			Code    any    `json:"code"`
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return nil
	}
	code, _ := parsed.Error.Code.(string)
	if code == "" {
		code = parsed.Error.Type
	}
	if code == "" && parsed.Error.Message == "" {
		return nil
	}
	return logError(code, parsed.Error.Message)
}

const maxRecordedBody = 4096

// statusRecorder captures the status and the start of an error body. It
// forwards Flush so streaming responses keep working through it.
type statusRecorder struct {
	http.ResponseWriter
	status int
	body   []byte
}

func (r *statusRecorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(data []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if r.status >= http.StatusBadRequest && len(r.body) < maxRecordedBody {
		room := maxRecordedBody - len(r.body)
		r.body = append(r.body, data[:min(room, len(data))]...)
	}
	return r.ResponseWriter.Write(data)
}

func (r *statusRecorder) Flush() {
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// FlushError lets http.ResponseController see a failed flush.
func (r *statusRecorder) FlushError() error {
	return http.NewResponseController(r.ResponseWriter).Flush()
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

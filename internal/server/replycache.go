package server

import (
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"quick2api/internal/chat"
	"quick2api/internal/config"
	"quick2api/internal/quick"
	"quick2api/internal/replycache"
)

// The reply cache answers a repeated short request (a greeting, a one-line
// arithmetic probe) from memory, without a Quick session.
//
// What is cached is deliberately narrow: one user message of plain text, no
// tools, no images, no per-turn directive, and a reply that finished by itself
// with text only. Everything that shapes the reply is part of the key.
//
// A hit never hides an outage. It needs an account that could serve the
// request right now, and an entry older than reply_cache_probe_sec is sent to
// Quick again instead (replycache.Result.Probe); its reply refreshes the entry,
// and a failure drops it.
//
// The turn after a hit has no session to continue: the client sends the
// whole history, so it imports into a fresh session like any turn whose
// session left the pool.

// replyCacheMaxReply bounds the reply text kept per variant, in bytes.
const replyCacheMaxReply = 4096

// replyCacheChunk is the size of the pieces a cached reply is streamed in,
// in characters.
const replyCacheChunk = 12

// timeSensitive matches requests whose right answer changes with the clock,
// the weather or chance, which a cached reply would get wrong.
var timeSensitive = regexp.MustCompile(`(?i)\b(today|tonight|tomorrow|yesterday|now|current(ly)?|latest|recent(ly)?|date|time|weather|random|news|price|stock)\b|今天|今晚|明天|昨天|现在|当前|最新|最近|日期|时间|几点|天气|随机|新闻|价格|股价`)

// pointsAtAPage matches a request that names a page or file to fetch: its
// answer follows what is there, not just the words of the request.
var pointsAtAPage = regexp.MustCompile(`(?i)\b(https?|ftp|file)://|\bwww\.`)

func (s *Server) applyReplyCache(cfg config.Config) {
	s.replies.SetConfig(replycache.Config{
		TTL:      cfg.ReplyCacheTTL(),
		Probe:    cfg.ReplyCacheProbe(),
		Variants: cfg.ReplyCacheVariants,
		Entries:  cfg.ReplyCacheEntries,
	})
}

// replyCacheKey returns the key of a request the cache may serve and learn
// from, and false for every other request.
func (s *Server) replyCacheKey(opts completionOptions) (string, bool) {
	if !s.replies.Enabled() {
		return "", false
	}
	cfg := s.conf()
	req := opts.request
	if len(req.Tools) > 0 || len(req.Images) > 0 || req.Directive != "" || len(req.Messages) != 1 {
		return "", false
	}
	if mode := req.Choice.Mode; mode != "" && mode != chat.ChoiceAuto && mode != chat.ChoiceNone {
		return "", false
	}
	msg := req.Messages[0]
	if msg.Role != "user" || len(msg.Blocks) == 0 {
		return "", false
	}
	var text strings.Builder
	for _, block := range msg.Blocks {
		if block.Type != "text" {
			return "", false
		}
		text.WriteString(block.Text)
	}
	body := strings.TrimSpace(text.String())
	if body == "" || utf8.RuneCountInString(body) > cfg.ReplyCacheMaxChars || timeSensitive.MatchString(body) || pointsAtAPage.MatchString(body) {
		return "", false
	}
	return replycache.Key(
		opts.target.AgentMode, opts.target.ThinkingEffort, opts.target.CanonicalID,
		req.Model, req.Effort, req.System, body, strconv.Itoa(req.MaxTokens),
		strings.Join(opts.stops, "\x00"),
		boolText(cfg.ClaudeIdentity), boolText(cfg.RedactAccountIdentity), cfg.QuickSystemPrompt, cfg.UserLocale, cfg.UserTimezone, cfg.DefaultSurface,
	), true
}

func boolText(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// serveCachedReply writes a cached reply the way a model's would arrive: in
// pieces for a stream. The usage is the small one a locally answered reply
// carries (see localReplyUsage).
func (s *Server) serveCachedReply(w http.ResponseWriter, r *http.Request, opts completionOptions, rl *requestLog, id string, created int64, started time.Time, out *sseWriter, reply string) {
	sink := opts.newSink(out, id, created, opts.modelEcho)
	runes := []rune(reply)
	for len(runes) > 0 {
		n := min(replyCacheChunk, len(runes))
		piece := string(runes[:n])
		sink.Text(piece)
		rl.observe(quick.StreamEvent{Kind: "text_delta", Text: piece})
		runes = runes[n:]
	}
	sink.Usage(localReplyUsage(reply))
	sink.Finish("stop")
	// The request log and the console's request list record the hit like any
	// other reply: a success, with the reply that was served. It used no
	// tokens, account or session, and the log says so.
	rl.observe(quick.StreamEvent{Kind: "complete", Reply: &chat.Message{Role: "assistant", Blocks: []chat.Block{{Type: "text", Text: reply}}}})
	s.recordChatMetrics(chatMetrics{
		id: id, model: opts.modelEcho, catalogModel: opts.target.CanonicalID, stream: opts.stream, started: started,
		status: "ok", httpStatus: http.StatusOK, ttft: time.Since(started),
		sessionID: rl.sessionID(), sessionNew: rl.sessionNew(), apiKey: requestKey(r.Context()),
		cached: true,
	})
	rl.end(r.Context(), turnOutcome{status: "ok", httpStatus: http.StatusOK, finish: "stop", cached: true})
}

// replyRecorder passes a turn through to its sink and keeps what a cache entry
// needs: the reply text, and whether the turn ended in a way worth caching.
type replyRecorder struct {
	turnSink
	text    strings.Builder
	finish  string
	failed  bool
	tooled  bool
	stopped bool
}

func (r *replyRecorder) Text(delta string) {
	r.text.WriteString(delta)
	r.turnSink.Text(delta)
}

func (r *replyRecorder) Tool(tool *quick.ToolUse) {
	r.tooled = true
	r.turnSink.Tool(tool)
}

func (r *replyRecorder) Finish(reason string) {
	r.finish = reason
	r.turnSink.Finish(reason)
}

func (r *replyRecorder) Fail(status int, code, message string) {
	r.failed = true
	r.turnSink.Fail(status, code, message)
}

// StopSequence forwards the matched stop sequence to a protocol sink that
// reports it; embedding hides the sink's own method.
func (r *replyRecorder) StopSequence(sequence string) {
	r.stopped = true
	if named, ok := r.turnSink.(stopSequenceSink); ok {
		named.StopSequence(sequence)
	}
}

// reply is the text to cache, and false when the turn is not worth caching: it
// failed, called a tool, stopped on a stop sequence or a limit, or said nothing.
func (r *replyRecorder) reply() (string, bool) {
	if r.failed || r.tooled || r.stopped || r.finish != "stop" {
		return "", false
	}
	text := r.text.String()
	if strings.TrimSpace(text) == "" || len(text) > replyCacheMaxReply {
		return "", false
	}
	return text, true
}

// learnReply records the outcome of a request the cache is allowed to learn
// from: a good reply is stored and confirms the entry, a failed one drops it.
func (s *Server) learnReply(id, key string, rec *replyRecorder, status string) {
	if rec.failed {
		if s.replies.Forget(key) {
			log.Printf("[chat] reply cache entry dropped: its re-check failed req=%s", id)
		}
		return
	}
	if status != "ok" {
		return
	}
	if reply, ok := rec.reply(); ok {
		s.replies.Store(key, reply)
	}
}

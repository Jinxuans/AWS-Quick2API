package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
	"quick2api/internal/models"
	"quick2api/internal/prompt"
	"quick2api/internal/quick"
)

// turnSink renders the normalized turn events in one protocol's shape. A turn
// whose sink has emitted nothing can still be retried or moved to another
// account; keep-alive comments do not count as output.
type turnSink interface {
	// Emitted reports that reply content reached the client.
	Emitted() bool
	Text(delta string)
	Thinking(delta string)
	Tool(tool *quick.ToolUse)
	Usage(usage *quick.TurnUsage)
	KeepAlive()
	// Finish ends the reply. reason is one of "stop", "tool_calls",
	// "stop_sequence" or "content_filter".
	Finish(reason string)
	// Fail writes a protocol error: an HTTP error while headers are not yet
	// committed, a stream error event after.
	Fail(status int, code, message string)
}

// stopSequenceSink is implemented by sinks whose protocol reports which stop
// sequence ended the reply (Anthropic's stop_sequence field). It is called
// before Finish("stop_sequence").
type stopSequenceSink interface {
	StopSequence(sequence string)
}

// estimateOutputTokens approximates the tokens of text Quick never reported
// usage for (about four bytes per token).
func estimateOutputTokens(bytes int) int {
	return (bytes + 3) / 4
}

// queuedToolCallUsage is the usage reported with a tool call that came from
// Quick's queue, where no model turn ran. See localReplyUsage for why it is
// small instead of zero, and why the output is one token: the response that
// delivered the first call already counted every call's arguments.
func queuedToolCallUsage() *quick.TurnUsage {
	return &quick.TurnUsage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2}
}

// pumpTurn consumes one upstream turn and drives a protocol sink. Retry
// directives are returned to the caller so the request can be retried or
// rotated without any protocol-specific code. The directive carries when the
// first reply output reached the sink, so time to first token counts what the
// client saw rather than text the stop filter still holds back.
func (s *Server) pumpTurn(
	ctx context.Context,
	cancel context.CancelFunc,
	req string,
	acct auth.Account,
	stops []string,
	events <-chan quick.StreamEvent,
	canRetryStale bool,
	canRetryAuth bool,
	canRotate bool,
	sink turnSink,
	rl *requestLog,
) (directive retryDirective) {
	filter := prompt.NewStopFilter(stops)
	var lastUsage *quick.TurnUsage
	tools := 0
	emitted := false
	textOut := false // reply text (not reasoning or tool calls) reached the sink
	hitStop := false
	reason := "stop"
	generated := 0 // bytes of reply text and reasoning received
	var firstOut time.Time
	output := func() {
		emitted = true
		if firstOut.IsZero() {
			firstOut = time.Now()
		}
	}
	defer func() { directive.firstOut = firstOut }()

	keepAlive := s.conf().SSEKeepAliveInterval()
	var ticker *time.Ticker
	var tick <-chan time.Time
	if keepAlive > 0 {
		ticker = time.NewTicker(keepAlive)
		tick = ticker.C
		defer ticker.Stop()
	}

	for {
		select {
		case <-tick:
			sink.KeepAlive()
		case event, ok := <-events:
			if !ok {
				goto finalize
			}
			rl.observe(event)
			switch event.Kind {
			case "thinking_delta":
				generated += len(event.Text)
				if event.Text != "" {
					output()
					sink.Thinking(event.Text)
				}
			case "text_delta":
				generated += len(event.Text)
				safe, hit := filter.Feed(event.Text)
				if safe != "" {
					output()
					textOut = true
					sink.Text(safe)
				}
				if hit {
					hitStop = true
					cancel()
					goto finalize
				}
			case "tool_use":
				if event.Tool == nil {
					continue
				}
				output()
				tools++
				sink.Tool(event.Tool)
			case "turn_usage":
				if event.Usage != nil {
					lastUsage = event.Usage
					sink.Usage(event.Usage)
				}
			case "tool_start":
				if s.conf().Debug {
					log.Printf("[chat] upstream Quick invoked built-in tool=%s account=%s req=%s", event.ToolName, acct.ID, req)
				}
			case "guardrail_blocked":
				if !sink.Emitted() {
					sink.Fail(http.StatusBadRequest, "content_filter", event.ErrorMsg)
					return retryDirective{status: "content_filter", httpStatus: http.StatusBadRequest, errMsg: event.ErrorMsg, usage: lastUsage, toolCalls: tools}
				}
				// Part of the reply already went out, so the turn ends as a
				// normal filtered reply. Say why in a text block: a stop
				// reason alone is invisible to most clients, and a reply that
				// is only reasoning looks like no reply at all.
				if tail := filter.Flush(); tail != "" {
					sink.Text(tail)
					textOut = true
				}
				sink.Text(contentFilterNotice(event.ErrorMsg, textOut))
				reason = "content_filter"
				sink.Finish(reason)
				return retryDirective{status: "content_filter", httpStatus: http.StatusOK, errMsg: event.ErrorMsg, usage: lastUsage, toolCalls: tools, finish: reason}
			case "usage_blocked", "rate_limited":
				s.applyQuotaOrRateCooldown(acct, event.Kind, event.ErrorMsg, req)
				if !sink.Emitted() && canRotate {
					return retryDirective{kind: "rotate_account", status: event.Kind, errMsg: event.ErrorMsg}
				}
				sink.Fail(http.StatusTooManyRequests, "rate_limit_exceeded", event.ErrorMsg)
				return retryDirective{status: "rate_limit_exceeded", httpStatus: http.StatusTooManyRequests, errMsg: event.ErrorMsg, usage: lastUsage, toolCalls: tools}
			case "error":
				code := event.ErrorCode
				if code == "" {
					code = "upstream_error"
				}
				if code == "client_gone" {
					// Nobody is listening: no retry, no response, and no blame
					// on the account. 499 is the de facto "client closed" status.
					return retryDirective{status: code, httpStatus: 499, errMsg: event.ErrorMsg, usage: lastUsage, toolCalls: tools}
				}
				if code == "context_overflow" {
					code = "context_length_exceeded"
				}
				if !sink.Emitted() {
					if code == "auth_error" {
						if canRetryAuth {
							return retryDirective{kind: "auth_refresh", status: code, errMsg: event.ErrorMsg}
						}
						// Quick refused a token refreshed moments ago.
						s.store.NoteAuthRejected(acct.ID)
					}
					if event.Retryable {
						switch {
						case canRotate && strings.EqualFold(code, "service_overloaded"):
							return retryDirective{kind: "rotate_account", status: code, errMsg: event.ErrorMsg}
						case canRetryStale:
							// The failed conversation already closed itself, so the
							// retry runs on a fresh session. A dropped socket or an
							// undelivered frame retries at once; anything else
							// backs off briefly first.
							var backoff time.Duration
							if !immediateRetry(code) {
								backoff = 400 * time.Millisecond
							}
							return retryDirective{kind: "stale_conn", status: code, errMsg: event.ErrorMsg, backoff: backoff}
						case canRotate:
							return retryDirective{kind: "rotate_account", status: code, errMsg: event.ErrorMsg}
						}
					}
				}
				status := http.StatusBadGateway
				if code == "stream_idle_timeout" || code == "request_timeout" {
					status = http.StatusGatewayTimeout
				} else if code == "context_length_exceeded" || code == "invalid_request" {
					// The caller's request is the problem: a 400, as at session setup.
					status = http.StatusBadRequest
				}
				if !sink.Emitted() {
					sink.Fail(status, code, event.ErrorMsg)
					return retryDirective{status: code, httpStatus: status, errMsg: event.ErrorMsg, usage: lastUsage, toolCalls: tools}
				}
				log.Printf("[chat] mid-stream upstream error account=%s req=%s code=%s: %s", acct.ID, req, code, event.ErrorMsg)
				sink.Fail(status, code, event.ErrorMsg)
				return retryDirective{status: code, httpStatus: status, errMsg: event.ErrorMsg, usage: lastUsage, toolCalls: tools}
			}
		}
	}

finalize:
	if tail := filter.Flush(); tail != "" && !hitStop {
		output()
		sink.Text(tail)
	}
	if hitStop {
		reason = "stop_sequence"
		// The turn was cancelled before Quick reported its usage: without an
		// estimate the reply would count as zero tokens in the response, the
		// request log and the key's token limit.
		if lastUsage == nil {
			lastUsage = &quick.TurnUsage{OutputTokens: estimateOutputTokens(generated)}
			sink.Usage(lastUsage)
		}
		if named, ok := sink.(stopSequenceSink); ok {
			named.StopSequence(filter.Matched())
		}
	}
	if !emitted && !hitStop {
		// The turn stops sending once its context ends, sometimes before it
		// could say why: report the end of the request, not an empty reply.
		// (All 39 production empty_stream failures were clients that left.)
		switch {
		case errors.Is(ctx.Err(), context.Canceled):
			return retryDirective{status: "client_gone", httpStatus: 499, errMsg: ctx.Err().Error(), usage: lastUsage, toolCalls: tools}
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			const message = "Quick cloud reply did not finish within the request timeout"
			sink.Fail(http.StatusGatewayTimeout, "request_timeout", message)
			return retryDirective{status: "request_timeout", httpStatus: http.StatusGatewayTimeout, errMsg: message, usage: lastUsage, toolCalls: tools}
		}
		const message = "Upstream Quick completed with empty response."
		sink.Fail(http.StatusBadGateway, "empty_stream", message)
		return retryDirective{status: "empty_stream", httpStatus: http.StatusBadGateway, errMsg: message, usage: lastUsage, toolCalls: tools}
	}
	if tools > 0 && reason == "stop" {
		reason = "tool_calls"
	}
	if tools > 0 && lastUsage == nil && !textOut && !hitStop {
		// A tool call Quick handed over from its queue (the 2nd, 3rd... call
		// of a parallel turn): no model ran for it, so Quick sent no usage,
		// and its cost is already in the response that delivered the first
		// call. The client still gets an explicit small usage; none at all
		// makes a gateway in front of this one (new-api and similar) count
		// the whole request with its own tokenizer. The log and the key's
		// charge keep "no usage".
		sink.Usage(queuedToolCallUsage())
		rl.queuedToolCall()
	}
	sink.Finish(reason)
	s.store.NoteSuccess(acct.ID)
	return retryDirective{status: "ok", httpStatus: http.StatusOK, usage: lastUsage, toolCalls: tools, finish: reason}
}

func immediateRetry(code string) bool {
	switch strings.ToLower(code) {
	case "stream_closed", "delivery_failure", "internalfailure", "session_stale", "branch_failed", "skill_preload_missing":
		return true
	}
	return false
}

// contentFilterNotice is the text that closes a reply the content filter
// stopped after part of it went out. afterText separates it from reply text
// already shown.
func contentFilterNotice(message string, afterText bool) string {
	message = strings.TrimSpace(message)
	if message == "" {
		message = "The model's content filter stopped this reply."
	}
	notice := "[content filtered] " + message
	if afterText {
		notice = "\n\n" + notice
	}
	return notice
}

// retryAfterSink adds the retry hint to a turn's 429: pumpTurn fails with it
// only for an upstream rate limit or exhausted quota, after cooling the
// account down.
type retryAfterSink struct {
	turnSink
	s   *Server
	out *sseWriter
}

// StopSequence forwards the matched stop sequence to a protocol sink that
// reports it; embedding hides the sink's own method.
func (r retryAfterSink) StopSequence(sequence string) {
	if named, ok := r.turnSink.(stopSequenceSink); ok {
		named.StopSequence(sequence)
	}
}

func (r retryAfterSink) Fail(status int, code, message string) {
	if status == http.StatusTooManyRequests {
		message = r.s.announceRetryAfter(r.out, message)
	}
	r.turnSink.Fail(status, code, message)
}

// completionOptions describes one protocol request to be served.
type completionOptions struct {
	protocol  string // conversation log label: "openai_chat", "anthropic", "responses"
	idPrefix  string
	modelEcho string
	stream    bool
	target    models.ResolvedTarget
	request   chat.Request
	stops     []string
	// newSink renders one attempt. out is the response's single writer; JSON
	// sinks write to out.w.
	newSink func(out *sseWriter, id string, created int64, model string) turnSink
}

// serveCompletion runs the account-selection/retry loop shared by every
// protocol and delegates rendering to the sink.
func (s *Server) serveCompletion(w http.ResponseWriter, r *http.Request, opts completionOptions) {
	// The turn counts toward its key's daily requests; a concurrent request
	// may have used the last one since withKeyAuth checked.
	if key := requestKey(r.Context()); key != "" {
		if err := s.keys.Admit(key, true); err != nil {
			s.writeKeyLimit(w, r, err)
			return
		}
	}
	// A max_concurrent_turns change swaps the semaphore; release to the one
	// acquired.
	sem := *s.sem.Load()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-r.Context().Done():
		return
	}

	id := opts.idPrefix + strings.ReplaceAll(quick.NewUUID(), "-", "")[:24]
	w.Header().Set("X-Request-Id", id)
	created := time.Now().Unix()
	out := newSSEWriter(w)
	// A downstream write that fails or times out (the client stopped reading)
	// cancels the request: the turn stops and the slot and connection free up.
	reqCtx, reqCancel := context.WithCancel(r.Context())
	defer reqCancel()
	out.onBroken = reqCancel
	// fail renders an error outside an attempt, after an earlier attempt may
	// already have committed a stream with keep-alive comments.
	fail := func(status int, code, message string) {
		opts.newSink(out, id, created, opts.modelEcho).Fail(status, code, message)
	}
	started := time.Now()
	s.metrics.StartTurn()
	defer s.metrics.EndTurn()
	rl := s.beginRequestLog(r, id, opts, started)
	// Covers the early returns; the normal exits end the log with their outcome.
	defer rl.end(r.Context(), turnOutcome{status: "client_gone", errMsg: "the client left before the reply"})

	if reply, note, ok := localSideReply(opts.request); ok {
		// Answered here so the conversation's Quick session stays as it was
		// (see composerPrediction, suggestionMode).
		sink := opts.newSink(out, id, created, opts.modelEcho)
		if reply != "" {
			sink.Text(reply)
		}
		sink.Usage(localReplyUsage(reply))
		sink.Finish("stop")
		// The log records no usage: it holds what Quick reported, and no model
		// ran. The status and the note say why there is none.
		rl.end(r.Context(), turnOutcome{status: "side_channel", httpStatus: http.StatusOK, finish: "stop",
			errMsg: note + " answered locally, not sent to Quick"})
		return
	}

	// A repeated short request is answered from memory while an account could
	// serve it. Without one the request goes on, so its real error shows.
	cacheKey, cacheable := s.replyCacheKey(opts)
	if cacheable && s.store.HasAvailable() {
		if hit := s.replies.Lookup(cacheKey); hit.Hit {
			s.serveCachedReply(w, r, opts, rl, id, created, started, out, hit.Reply)
			return
		} else if hit.Probe {
			log.Printf("[chat] reply cache entry is due for a re-check; req=%s goes to Quick", id)
		}
	}

	tried := make(map[string]bool)
	maxRotate := s.store.AccountCount()
	if maxRotate < 1 {
		maxRotate = 1
	}
	retriedStale := false
	retriedAuth := false
	lastRotateErr := ""
	// lastRotateCause is the setup failure that sent the request to another
	// account, the failure to report when no account is left to try.
	var lastRotateCause error
	// A request finding every account's connections in use waits for one to
	// free up instead of failing, until queueDeadline.
	queueDeadline := started.Add(s.conf().QueueWait())
	keepAlive := func() { opts.newSink(out, id, created, opts.modelEcho).KeepAlive() }

	for attempt := 0; attempt < maxRotate+2; attempt++ {
		turnCtx, cancel := context.WithTimeout(withRequestID(reqCtx, id), s.conf().RequestTimeout())
		acct, events, err := s.startTurn(turnCtx, opts.target, opts.request, tried, rl)
		if err != nil {
			cancel()
			if reqCtx.Err() != nil {
				// The client left, so the failure says nothing about the
				// account: no rotation, no failure counted against it.
				s.recordChatMetrics(chatMetrics{
					id: id, model: opts.modelEcho, account: acct.ID, stream: opts.stream, started: started,
					status: "client_gone", httpStatus: 499,
					sessionID: rl.sessionID(), sessionNew: rl.sessionNew(), apiKey: requestKey(r.Context()),
				})
				rl.end(r.Context(), turnOutcome{status: "client_gone", httpStatus: 499, errMsg: "the client left before the reply"})
				return
			}
			if acct.ID != "" && rotatable(err) {
				if accountFault(upstreamCode(err)) {
					s.store.NoteFailure(acct.ID)
				}
				s.coolDownAfter(acct, err, id)
				if len(tried)+1 < maxRotate {
					tried[acct.ID] = true
					lastRotateErr = err.Error()
					lastRotateCause = err
					log.Printf("[chat] rotating away from account=%s req=%s: session setup failed: %v", acct.ID, id, err)
					continue
				}
				if !retriedStale && transient(err) {
					retriedStale = true
					log.Printf("[chat] session setup failed on account=%s req=%s; retrying once: %v", acct.ID, id, err)
					continue
				}
			}
			if quick.IsConnectionLimit(err) && s.waitForConnection(reqCtx, queueDeadline, keepAlive) {
				log.Printf("[chat] a Quick connection freed up; retrying req=%s", id)
				tried = make(map[string]bool)
				lastRotateErr = ""
				lastRotateCause = nil
				retriedStale = false
				attempt = -1
				continue
			}
			failure := err
			if errors.Is(err, auth.ErrAllCoolingDown) && lastRotateCause != nil {
				// Nothing was left to pick because the accounts not yet tried
				// are cooling down, which is not why this request failed.
				failure = lastRotateCause
			}
			status, errCode := classifyStartError(failure)
			throttled := cooledDown(failure)
			if lastRotateErr != "" {
				err = errors.New(lastRotateErr)
			}
			message := err.Error()
			if throttled {
				message = s.announceRetryAfter(out, message)
			}
			s.recordChatMetrics(chatMetrics{
				id: id, model: opts.modelEcho, account: acct.ID, stream: opts.stream, started: started,
				status: errCode, httpStatus: status,
				sessionID: rl.sessionID(), sessionNew: rl.sessionNew(), apiKey: requestKey(r.Context()),
			})
			rl.end(r.Context(), turnOutcome{status: errCode, httpStatus: status, errMsg: err.Error()})
			fail(status, errCode, message)
			return
		}

		canRetryStale := !retriedStale
		canRetryAuth := !retriedAuth
		canRotate := len(tried)+1 < maxRotate
		// A response names the model that served it (see servedModels); a
		// JSON sink replaces this with the turn's own report.
		model := s.served.lookup(acct.ID, opts.target.AgentMode, opts.modelEcho)
		var sink turnSink = retryAfterSink{turnSink: opts.newSink(out, id, created, model), s: s, out: out}
		var recorder *replyRecorder
		if cacheable {
			recorder = &replyRecorder{turnSink: sink}
			sink = recorder
		}
		directive := s.pumpTurn(turnCtx, cancel, id, acct, opts.stops, events, canRetryStale, canRetryAuth, canRotate, sink, rl)
		cancel()
		rl.attemptDone(directive)
		s.served.record(acct.ID, opts.target.AgentMode, directive.usage)
		if accountFault(directive.status) {
			s.store.NoteFailure(acct.ID)
		}

		switch directive.kind {
		case "stale_conn":
			retriedStale = true
			log.Printf("[chat] transient upstream error account=%s req=%s code=%s; retrying once on a fresh session", acct.ID, id, directive.status)
			if directive.backoff > 0 {
				select {
				case <-reqCtx.Done():
					return
				case <-time.After(directive.backoff):
				}
			}
			continue
		case "auth_refresh":
			retriedAuth = true
			s.manager.InvalidateConn(acct.ID)
			log.Printf("[chat] upstream auth error account=%s req=%s; forcing token refresh and retrying once", acct.ID, id)
			if _, refreshErr := s.store.RefreshRejected(r.Context(), acct.ID, acct.AccessToken); refreshErr != nil {
				rl.refreshRejected(acct.ID, refreshErr)
				s.store.MarkCooldown(acct.ID, 2*time.Minute, refreshErr.Error())
				tried[acct.ID] = true
				lastRotateErr = refreshErr.Error()
			}
			continue
		case "rotate_account":
			tried[acct.ID] = true
			lastRotateErr = directive.errMsg
			log.Printf("[chat] rotating away from account=%s req=%s reason=%s", acct.ID, id, directive.status)
			continue
		default:
			var ttft time.Duration
			if !directive.firstOut.IsZero() {
				ttft = directive.firstOut.Sub(started)
			}
			s.recordChatMetrics(chatMetrics{
				id: id, model: opts.modelEcho, account: acct.ID, stream: opts.stream, started: started,
				status: directive.status, httpStatus: directive.httpStatus,
				usage: directive.usage, toolCalls: directive.toolCalls, ttft: ttft,
				sessionID: rl.sessionID(), sessionNew: rl.sessionNew(), apiKey: requestKey(r.Context()), warm: rl.warmSpare(),
			})
			if recorder != nil {
				s.learnReply(id, cacheKey, recorder, directive.status)
			}
			rl.end(r.Context(), turnOutcome{status: directive.status, httpStatus: directive.httpStatus, finish: directive.finish, usage: directive.usage, errMsg: directive.errMsg})
			return
		}
	}
	// Every retry budget is spent without a final answer.
	const message = "Quick cloud did not complete the request after retries."
	rl.end(r.Context(), turnOutcome{status: "retries_exhausted", httpStatus: http.StatusBadGateway, errMsg: message})
	fail(http.StatusBadGateway, "upstream_error", message)
}

// waitForConnection blocks until any account frees a Quick connection, the
// deadline passes or the client leaves, sending keep-alives meanwhile. It also
// returns every few seconds so a release that raced the failed dial is not
// missed.
func (s *Server) waitForConnection(ctx context.Context, deadline time.Time, keepAlive func()) bool {
	wait := time.Until(deadline)
	if wait <= 0 {
		return false
	}
	freed := s.manager.SlotFreed()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	recheck := time.NewTimer(5 * time.Second)
	defer recheck.Stop()
	var tick <-chan time.Time
	if interval := s.conf().SSEKeepAliveInterval(); interval > 0 {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		tick = ticker.C
	}
	for {
		select {
		case <-freed:
			return true
		case <-recheck.C:
			return true
		case <-tick:
			keepAlive()
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

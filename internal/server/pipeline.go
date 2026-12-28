package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"strings"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
	"quick2api/internal/models"
	"quick2api/internal/prompt"
	"quick2api/internal/quick"
	"quick2api/internal/telemetry"
)

// turnSink renders the normalized turn events in one protocol's shape. A turn
// whose sink has emitted nothing can still be retried or moved to another
// account; keep-alive comments do not count as output.
type turnSink interface {
	// Emitted reports that reply content reached the client.
	Emitted() bool
	Text(delta string)
	// Thinking renders reasoning to the client and reports whether it did:
	// a sink whose protocol did not ask for reasoning drops it, and the
	// dropped text is not billed.
	Thinking(delta string) bool
	Tool(tool *quick.ToolUse)
	Usage(usage *quick.TurnUsage)
	KeepAlive()
	// Finish ends the reply. reason is one of "stop", "tool_calls",
	// "stop_sequence", "length" (the request's output limit) or
	// "content_filter".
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

// withUnreportedOutput bills output that reached the client but that Quick's
// last usage report does not cover: what it reported plus an estimate of the
// delivered bytes since.
func withUnreportedOutput(lastUsage *quick.TurnUsage, unreported int) *quick.TurnUsage {
	if unreported <= 0 {
		return lastUsage
	}
	usage := quick.TurnUsage{}
	if lastUsage != nil {
		usage = *lastUsage
	}
	estimate := estimateOutputTokens(unreported)
	usage.OutputTokens += estimate
	usage.TotalTokens += estimate
	return &usage
}

// stoppedUsage is what a reply stopped before Quick reported all of its usage
// is billed: one cut at a stop sequence or at the request's output limit, or
// one the client left. What Quick reported stays, plus an estimate of the
// reply text that reached the client since; text the gateway cut, held back
// or dropped is not billed. When it reported nothing at all the prompt is
// estimated too: the input was sent, so it is not free.
func stoppedUsage(request chat.Request, lastUsage *quick.TurnUsage, unreported int) *quick.TurnUsage {
	if lastUsage != nil {
		return withUnreportedOutput(lastUsage, unreported)
	}
	input := estimateRequestTokens(request)
	usage := &quick.TurnUsage{InputTokens: input, TotalTokens: input}
	if estimate := estimateOutputTokens(unreported); estimate > 0 {
		usage.OutputTokens = estimate
		usage.TotalTokens += estimate
	}
	return usage
}

// estimateRequestTokens prices a request the way count_tokens does
// (tokencount.go): the system prompt, the message content, tool arguments and
// tool results, and the tool definitions.
func estimateRequestTokens(request chat.Request) int {
	tokens := estimateText(request.System)
	for _, message := range request.Messages {
		tokens += estimateBlockTokens(message.Blocks)
	}
	for _, tool := range request.Tools {
		tokens += estimateText(tool.Name) + estimateText(tool.Description) + estimateText(compactJSON(tool.Schema))
	}
	return max(1, tokens)
}

// estimateBlockTokens prices content blocks by the same rule estimateContent
// prices their JSON in a Messages request.
func estimateBlockTokens(blocks []chat.Block) int {
	tokens := 0
	for _, block := range blocks {
		switch block.Type {
		case "text":
			tokens += estimateText(block.Text)
		case "image", "document":
			tokens += imageTokens
		case "tool_use":
			// The block carries no text: its content is the JSON arguments.
			tokens += estimateText(compactJSON(block.Input))
		case "tool_result":
			tokens += estimateBlockTokens(block.Content)
		}
	}
	return tokens
}

// queuedToolCallUsage is the usage reported with a tool call that came from
// Quick's queue, where no model turn ran. See localReplyUsage for why it is
// small instead of zero, and why the output is one token: the response that
// delivered the first call already counted every call's arguments.
func queuedToolCallUsage() *quick.TurnUsage {
	return &quick.TurnUsage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2}
}

// pumpTurn consumes one upstream turn and drives a protocol sink; protocol
// words the error a client sees in its own API's terms. Retry
// directives are returned to the caller so the request can be retried or
// rotated without any protocol-specific code. The directive carries when the
// first reply output reached the sink, so time to first token counts what the
// client saw rather than text the stop filter still holds back. canRetryStall
// moves a reply that stalled before any output to another account instead
// of failing it with 504. A reply ends early, the way a stop sequence ends it,
// at maxTokens tokens of output (replyCap; thinking and reply text both
// count). The client is told the usage bill gives it (nil bills what Quick
// reports); the directive carries what Quick reported.
func (s *Server) pumpTurn(
	ctx context.Context,
	cancel context.CancelFunc,
	protocol string,
	req string,
	acct auth.Account,
	request chat.Request,
	stops []string,
	maxTokens int,
	events <-chan quick.StreamEvent,
	canRetryStale bool,
	canRetryAuth bool,
	canRotate bool,
	canRetryStall bool,
	sink turnSink,
	rl *requestLog,
	bill *billing,
) (directive retryDirective) {
	filter := prompt.NewStopFilter(stops)
	limit := newReplyCap(maxTokens)
	var lastUsage *quick.TurnUsage
	tools := 0
	syntheticUsage := false
	emitted := false
	textOut := false // reply text (not reasoning or tool calls) reached the sink
	hitStop := false
	hitLimit := false
	reason := "stop"
	// unreported counts the bytes of reply text and reasoning delivered to
	// the client since Quick last reported usage: the output of a model call
	// it has not reported yet. Text the gateway truncates or holds back
	// (output limit, stop sequence) and reasoning a sink drops are not
	// delivered, so they are not counted or billed.
	unreported := 0
	var firstOut, firstText time.Time
	output := func() {
		emitted = true
		if firstOut.IsZero() {
			firstOut = time.Now()
		}
	}
	defer func() { directive.firstOut, directive.firstText = firstOut, firstText }()

	keepAlive := s.keepAlive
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
				if event.Text != "" {
					output()
					thinking, capped := event.Text, false
					if tools == 0 {
						thinking, capped = limit.take(thinking)
					}
					if thinking != "" && sink.Thinking(thinking) {
						unreported += len(thinking)
					}
					if capped {
						hitLimit = true
						cancel()
						goto finalize
					}
				}
			case "text_delta":
				if firstText.IsZero() && event.Text != "" {
					firstText = time.Now()
				}
				text, capped := event.Text, false
				if tools == 0 {
					// After a tool call nothing is cut: it ends the reply,
					// and its batch's other calls must reach the client.
					text, capped = limit.take(text)
				}
				safe, hit := filter.Feed(text)
				if safe != "" {
					output()
					textOut = true
					sink.Text(safe)
					unreported += len(safe)
				}
				if hit {
					hitStop = true
					cancel()
					goto finalize
				}
				if capped {
					hitLimit = true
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
				// The attempt's usage so far, every model call summed.
				if event.Usage != nil {
					lastUsage = event.Usage
					unreported = 0
					sink.Usage(bill.usage(event.Usage))
				}
			case "tool_start":
				if s.conf().Debug {
					log.Printf("[chat] upstream Quick invoked built-in tool=%s account=%s req=%s", event.ToolName, acct.ID, req)
				}
			case "guardrail_blocked":
				if !sink.Emitted() {
					sink.Fail(http.StatusBadRequest, "content_filter", clientErrorText("content_filter", req))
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
				sink.Text(contentFilterNotice(clientErrorText("content_filter", req), textOut))
				reason = "content_filter"
				if bill != nil && !bill.local && bill.spent != nil && lastUsage == nil {
					sink.Usage(bill.usage(nil))
				}
				sink.Finish(reason)
				return retryDirective{status: "content_filter", httpStatus: http.StatusOK, errMsg: event.ErrorMsg, usage: lastUsage, toolCalls: tools, finish: reason}
			case "usage_blocked", "rate_limited":
				s.applyQuotaOrRateCooldown(acct, event.Kind, event.ErrorMsg, req)
				if !sink.Emitted() && canRotate {
					return retryDirective{kind: "rotate_account", eventKind: event.Kind, status: event.Kind, errMsg: event.ErrorMsg, usage: lastUsage}
				}
				rotateBlocked := !sink.Emitted() && !canRotate
				sink.Fail(http.StatusTooManyRequests, "rate_limit_exceeded", clientErrorText("rate_limit_exceeded", req))
				return retryDirective{eventKind: event.Kind, status: "rate_limit_exceeded", httpStatus: http.StatusTooManyRequests, errMsg: event.ErrorMsg, usage: lastUsage, toolCalls: tools, rotateBlocked: rotateBlocked}
			case "error":
				code := event.ErrorCode
				if code == "" {
					code = "upstream_error"
				}
				if code == "client_gone" {
					if s.shutdownCancelling.Load() {
						// The gateway canceled this request at the end of its
						// grace: the client is still there and gets the
						// restarting error instead of an empty reply.
						const raw = "quick2api is restarting; retry in a few seconds."
						sink.Fail(http.StatusServiceUnavailable, "server_restarting", raw)
						return retryDirective{status: "server_restarting", httpStatus: http.StatusServiceUnavailable, errMsg: raw, usage: lastUsage, toolCalls: tools}
					}
					// Nobody is listening: no retry, no response, and no blame
					// on the account. 499 is the de facto "client closed" status.
					// The reply it read and the prompt it sent are still billed.
					return retryDirective{status: code, httpStatus: 499, errMsg: event.ErrorMsg,
						usage: stoppedUsage(request, lastUsage, unreported), toolCalls: tools}
				}
				if code == "context_overflow" {
					code = "context_length_exceeded"
				}
				if code == "upstream_error" && event.TurnFatal && !event.Retryable &&
					lastUsage != nil && lastUsage.OutputTokens >= models.MaxOutputTokens {
					// Quick's kernel ends a turn whose output reached the model's
					// ceiling with a turn_fatal error frame instead of a normal
					// length stop. The usage it just reported is the whole reply:
					// end the reply as the length cut it, not as a failed request.
					log.Printf("[chat] upstream output ceiling reached account=%s req=%s output=%d; ending reply as length",
						acct.ID, req, lastUsage.OutputTokens)
					hitLimit = true
					cancel()
					goto finalize
				}
				// A staged request that does not fit is a client mistake in
				// every protocol, but each names it differently: Anthropic's
				// exact text is what Claude Code compacts on. Every other
				// failure gets the fixed sentence for its code.
				message := clientErrorText(code, req)
				if code == "context_length_exceeded" && event.OverflowTokens > 0 {
					message = contextOverflowText(protocol, event.OverflowTokens, event.OverflowLimit)
				}
				if !sink.Emitted() {
					if code == "auth_error" {
						if canRetryAuth {
							return retryDirective{kind: "auth_refresh", status: code, errMsg: event.ErrorMsg, usage: lastUsage}
						}
						// Quick refused a token refreshed moments ago.
						s.store.NoteAuthRejected(acct.ID)
					}
					if event.Retryable {
						switch {
						// A refusal of the client tools is retried on another
						// account where there is one: an account's state, such
						// as its dead device records, makes its sessions miss
						// the tools.
						case canRotate && (strings.EqualFold(code, "service_overloaded") || code == "soft_refusal"):
							return retryDirective{kind: "rotate_account", status: code, errMsg: event.ErrorMsg, usage: lastUsage}
						case canRetryStale:
							// The failed conversation already closed itself, so the
							// retry runs on a fresh session. A dropped socket or an
							// undelivered frame retries at once; anything else
							// backs off briefly first.
							var backoff time.Duration
							if !immediateRetry(code) {
								backoff = 400 * time.Millisecond
							}
							return retryDirective{kind: "stale_conn", status: code, errMsg: event.ErrorMsg, backoff: backoff, usage: lastUsage}
						case canRotate:
							return retryDirective{kind: "rotate_account", status: code, errMsg: event.ErrorMsg, usage: lastUsage}
						}
					}
					if code == "stream_idle_timeout" && canRetryStall && tools == 0 {
						// The stalled turn was stopped and its session closed;
						// the client saw nothing of it. Quick's reported usage
						// stays billed to the request.
						return retryDirective{kind: "rotate_account", status: code, errMsg: event.ErrorMsg, usage: lastUsage}
					}
				}
				status := streamErrorStatus(code)
				if !sink.Emitted() {
					sink.Fail(status, code, message)
					// The failure was retryable/rotatable but pumpTurn was
					// not allowed to take the retry path: the rotation cap or
					// the pool size blocked it. Keep pumpTurn's own status
					// and error code; serveCompletion only uses this to
					// attribute why rotation stopped.
					rotateBlocked := !canRotate && (event.Retryable || code == "stream_idle_timeout")
					return retryDirective{status: code, httpStatus: status, errMsg: event.ErrorMsg, usage: lastUsage, toolCalls: tools, rotateBlocked: rotateBlocked}
				}
				log.Printf("[chat] mid-stream upstream error account=%s req=%s code=%s: %s", acct.ID, req, code, event.ErrorMsg)
				sink.Fail(status, code, message)
				return retryDirective{status: code, httpStatus: status, errMsg: event.ErrorMsg, usage: lastUsage, toolCalls: tools}
			}
		}
	}

finalize:
	if tail := filter.Flush(); tail != "" && !hitStop {
		output()
		sink.Text(tail)
		unreported += len(tail)
	}
	cut := hitStop || hitLimit
	if cut {
		reason = "stop_sequence"
		if hitLimit {
			reason = "length"
		}
		// The turn was cancelled before Quick reported the usage of the
		// model call the stop cut short: without an estimate the output that
		// reached the client, and the prompt when Quick reported nothing at
		// all, would count as zero tokens in the response, the request log
		// and the key's charge. What Quick did report, a staged prompt's
		// parts included, stays.
		if unreported > 0 {
			lastUsage = stoppedUsage(request, lastUsage, unreported)
			sink.Usage(bill.usage(lastUsage))
		}
		if named, ok := sink.(stopSequenceSink); ok && hitStop {
			named.StopSequence(filter.Matched())
		}
	}
	if !emitted && !cut {
		// The turn stops sending once its context ends, sometimes before it
		// could say why: report the end of the request, not an empty reply.
		// (All 39 production empty_stream failures were clients that left.)
		switch {
		case s.shutdownCancelling.Load() && errors.Is(ctx.Err(), context.Canceled):
			// The shutdown grace ran out: the client is still here, so end
			// the turn with the same 503 shape a restarting gateway answers.
			const raw = "quick2api is restarting; retry in a few seconds."
			sink.Fail(http.StatusServiceUnavailable, "server_restarting", raw)
			return retryDirective{status: "server_restarting", httpStatus: http.StatusServiceUnavailable, errMsg: raw, usage: lastUsage, toolCalls: tools}
		case errors.Is(ctx.Err(), context.Canceled):
			return retryDirective{status: "client_gone", httpStatus: 499, errMsg: ctx.Err().Error(),
				usage: stoppedUsage(request, lastUsage, unreported), toolCalls: tools}
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			const raw = "Quick cloud reply did not finish within the request timeout"
			sink.Fail(http.StatusGatewayTimeout, "request_timeout", clientErrorText("request_timeout", req))
			return retryDirective{status: "request_timeout", httpStatus: http.StatusGatewayTimeout, errMsg: raw, usage: lastUsage, toolCalls: tools}
		}
		const raw = "Upstream Quick completed with empty response."
		sink.Fail(http.StatusBadGateway, "empty_stream", clientErrorText("empty_stream", req))
		return retryDirective{status: "empty_stream", httpStatus: http.StatusBadGateway, errMsg: raw, usage: lastUsage, toolCalls: tools}
	}
	if tools > 0 && reason == "stop" {
		reason = "tool_calls"
	}
	if tools > 0 && lastUsage == nil && !textOut && !cut {
		// A tool call Quick handed over from its queue (the 2nd, 3rd... call
		// of a parallel turn): no model ran for it, so Quick sent no usage,
		// and its cost is already in the response that delivered the first
		// call. The client still gets an explicit small usage; none at all
		// makes a gateway in front of this one (new-api and similar) count
		// the whole request with its own tokenizer. The log and the key's
		// charge keep "no usage".
		usage := queuedToolCallUsage()
		if bill != nil && !bill.local {
			usage = bill.usage(usage)
		}
		sink.Usage(usage)
		syntheticUsage = true
		rl.queuedToolCall()
	}
	if !cut && errors.Is(ctx.Err(), context.Canceled) {
		if s.shutdownCancelling.Load() {
			// Part of the reply already went out; the sink writes the
			// protocol's error frame instead of finishing a truncated answer.
			const raw = "quick2api is restarting; retry in a few seconds."
			sink.Fail(http.StatusServiceUnavailable, "server_restarting", raw)
			return retryDirective{status: "server_restarting", httpStatus: http.StatusServiceUnavailable, errMsg: raw, usage: lastUsage, toolCalls: tools}
		}
		// The client cancelled the request. Its error frame races the closing
		// stream, so the status is decided here: a departed client is always
		// client_gone 499, never an ok 200 for a reply nobody read whole.
		return retryDirective{status: "client_gone", httpStatus: 499, errMsg: ctx.Err().Error(),
			usage: stoppedUsage(request, lastUsage, unreported), toolCalls: tools}
	}
	if bill != nil && !bill.local && bill.spent != nil && lastUsage == nil && !syntheticUsage {
		sink.Usage(bill.usage(nil))
	}
	sink.Finish(reason)
	s.store.NoteSuccess(acct.ID)
	return retryDirective{status: "ok", httpStatus: http.StatusOK, usage: lastUsage, toolCalls: tools, finish: reason}
}

// quotaLoadOf is what one attempt on account asked of its quota, as the
// formulas in telemetry/reconcile.go count it: the wait for the first reply
// text (the whole attempt when it had none), the rest of the reply, and the
// tokens Quick reported. The model is named as chatMetrics.modelLabel names it.
func quotaLoadOf(account, catalogModel string, start, end time.Time, d retryDirective) telemetry.QuotaLoad {
	first, stream := end.Sub(start), time.Duration(0)
	if !d.firstText.IsZero() {
		first, stream = d.firstText.Sub(start), end.Sub(d.firstText)
	}
	l := telemetry.QuotaLoad{
		Account: account, Model: chatMetrics{usage: d.usage, catalogModel: catalogModel}.modelLabel(), At: end.Unix(),
		FirstMs: first.Milliseconds(), StreamMs: stream.Milliseconds(),
	}
	if u := d.usage; u != nil {
		l.OutputTokens, l.CacheReadTokens, l.CacheWriteTokens = int64(u.OutputTokens), int64(u.CacheReadTokens), int64(u.CacheWriteTokens)
	}
	return l
}

// minStallRetry is the least time a request must have left for a reply that
// stalled before any output to be retried on another account.
const minStallRetry = 60 * time.Second

// streamErrorStatus is the HTTP status a mid-stream upstream error code ends
// a request with when nothing retries it further: pumpTurn's own terminal
// path, and the same-error fast stop in serveCompletion that answers a
// "rotate_account" directive itself instead of trying another account.
func streamErrorStatus(code string) int {
	switch code {
	case "stream_idle_timeout", "request_timeout":
		return http.StatusGatewayTimeout
	case "context_length_exceeded", "invalid_request":
		// The caller's request is the problem: a 400, as at session setup.
		return http.StatusBadRequest
	}
	return http.StatusBadGateway
}

// mayWaitForConnection reports whether a session-setup failure that hit a
// connection limit earlier in this request (hitLimit, which persists across
// attempts once set) should make the request wait for one to free up
// instead of answering now. sameErrorAbort is this attempt's own same-error
// fast-stop decision (sameErrorStreak's stop result) and must win even when
// an earlier, unrelated attempt set hitLimit, since waiting resets the
// request's tried/rotation state and would carry it on past a stop it
// already earned (docs/internal/gateway-ban-hardening-plan.md task 1).
// Reaching max_account_rotations does not forbid waiting: a connection wait
// retries only already-attempted accounts, so it cannot consume a new
// distinct account against the cap.
func mayWaitForConnection(hitLimit, wasRotatable, refusedAgain, sameErrorAbort bool) bool {
	return hitLimit && !sameErrorAbort && wasRotatable && !refusedAgain
}

// rotationStopInput is the shared stop-reason decision for setup failures,
// mid-stream terminal errors and the retry-loop exhaustion path.
type rotationStopInput struct {
	sameError     bool
	noAccount     bool
	capReached    bool
	untriedAvail  bool
	rotatableFail bool
	clientGone    bool
	code          string
}

// rotationStopReason names why rotation stopped, with the fixed priority
// same_error > rotation_cap > no_account > client_gone > the concrete code.
func rotationStopReason(in rotationStopInput) string {
	switch {
	case in.sameError:
		return "same_error"
	case in.capReached && in.untriedAvail && in.rotatableFail:
		return "rotation_cap"
	case in.noAccount:
		return "no_account"
	case in.clientGone:
		return "client_gone"
	case in.code != "":
		return in.code
	}
	return "other"
}

// hasUntriedAvailable reports whether the store still has a currently
// available account (enabled, signed in, not cooling down, not suspended)
// outside tried and attempted. Connection saturation is deliberately not
// part of this check: stop_reason distinguishes the rotation cap and pool
// exhaustion, while connection waits are handled separately.
func (s *Server) hasUntriedAvailable(tried, attempted map[string]bool, selector *auth.AccountSelector) bool {
	exclude := make(map[string]bool, len(tried)+len(attempted))
	for id := range tried {
		exclude[id] = true
	}
	for id := range attempted {
		exclude[id] = true
	}
	return s.store.HasAvailableExcludingSelector(exclude, selector)
}

// terminalDirectiveFailure maps a rotate_account/stale_conn directive that
// serveCompletion answers itself (same-error fast stop) to the client's HTTP
// status, error code and message, matching pumpTurn's own terminal mapping.
func terminalDirectiveFailure(d retryDirective, req string) (status int, code, message string) {
	if d.eventKind == "usage_blocked" || d.eventKind == "rate_limited" || d.status == "usage_blocked" || d.status == "rate_limited" {
		code = "rate_limit_exceeded"
		status = http.StatusTooManyRequests
	} else {
		code = d.status
		status = streamErrorStatus(code)
	}
	return status, code, clientErrorText(code, req)
}

// sameErrorStreak advances one request's same-error tracker with the code
// one account's attempt just failed with: tracked and seen are the request's
// running streak state (zero values start it). code "" or exempt
// (sameErrorExempt), or limit <= 0, never starts or extends a streak and
// never stops rotation. repeat reports this account is at least the second
// one the current streak has seen, so the failure must not be charged to it
// (see accountFault in the caller); stop reports the streak has now reached
// limit distinct accounts, so the request should stop rotating and answer
// with this error (same_error_stop_count, docs/internal/gateway-ban-
// hardening-plan.md task 1).
func sameErrorStreak(tracked *string, seen map[string]bool, code, account string, limit int) (repeat, stop bool) {
	code = strings.ToLower(strings.TrimSpace(code))
	if limit <= 0 || code == "" || sameErrorExempt(code) {
		*tracked = ""
		clear(seen)
		return false, false
	}
	if code != *tracked {
		*tracked = code
		clear(seen)
	}
	seen[account] = true
	return len(seen) > 1, len(seen) >= limit
}

// accountFaultRepeat reports whether the same non-exempt fault code was
// already charged to a different account in this request. It tracks the
// cross-account repeat independently of same_error_stop_count (which can be
// 0, resetting sameErrorStreak) so a repeated system error never charges
// later accounts. The same account failing again is not a cross-account
// repeat and keeps its existing failure accounting.
func accountFaultRepeat(tracked *string, seen map[string]bool, code, account string) bool {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" || sameErrorExempt(code) {
		*tracked = ""
		clear(seen)
		return false
	}
	if code != *tracked {
		*tracked = code
		clear(seen)
	}
	if seen[account] {
		return false
	}
	repeat := len(seen) > 0
	seen[account] = true
	return repeat
}

// contextOverflowText words a request too large for staging in the protocol's
// own terms. Anthropic's exact wording (and N > M) is what Claude Code
// matches to start auto-compaction; OpenAI names the model's context length.
func contextOverflowText(protocol string, tokens, limit int) string {
	if protocol == "anthropic" {
		return fmt.Sprintf("prompt is too long: %d tokens > %d maximum", tokens, limit)
	}
	return fmt.Sprintf("This model's maximum context length is %d tokens. However, your messages resulted in %d tokens.", limit, tokens)
}

func immediateRetry(code string) bool {
	switch strings.ToLower(code) {
	case "stream_closed", "delivery_failure", "internalfailure", "session_stale", "branch_failed", "skill_preload_missing", "soft_refusal":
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
	if refused := quick.CheckAttachments(opts.request); len(refused) > 0 {
		s.refuseAttachments(w, r, opts, refused)
		return
	}
	// The turn counts toward its key's daily requests, its rolling-minute
	// request rate and its concurrency; a concurrent request may have used the
	// last one since withKeyAuth checked.
	if key := requestKey(r.Context()); key != "" {
		release, err := s.keys.BeginTurn(key)
		if err != nil {
			s.writeKeyLimit(w, r, err)
			return
		}
		// One HTTP request holds one slot for its whole life: retries and
		// rotation inside it do not take another, and every exit path —
		// including a panic — gives it back.
		defer release()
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

	id := requestIDOrNew(r.Context(), opts.idPrefix)
	w.Header().Set("X-Request-Id", id)
	created := time.Now().Unix()
	out := newSSEWriter(w)
	// A downstream write that fails or times out (the client stopped reading)
	// cancels the request: the turn stops and the slot and connection free up.
	selector := s.keyAccountSelectorForModel(r.Context(), opts.target.RequestedModel, opts.target.CanonicalID)
	reqCtx, reqCancel := context.WithCancel(withKeySelector(r.Context(), selector))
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
	// Listed on the console until every exit path, a panic included, ends it.
	flight := s.trackInflight(id, started, opts, rl.sessionID())
	defer s.inflight.remove(flight)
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

	// Classify the request once for the soft scheduling policy's drain pool
	// (docs/internal/gateway-ban-hardening-plan.md task 3). Any uncertainty
	// classifies it as ordinary.
	simple := s.classifySimpleRequest(opts.target, opts.request)
	if simple {
		s.prom.countPriorityEvent("classify_simple")
	} else {
		s.prom.countPriorityEvent("classify_normal")
	}

	// A repeated short request is answered from memory while an account could
	// serve it. Without one the request goes on, so its real error shows.
	cacheKey, cacheable := s.replyCacheKey(opts)
	if cacheable && s.store.HasAvailableForSelector(selector) {
		if hit := s.replies.Lookup(cacheKey); hit.Hit {
			s.serveCachedReply(w, r, opts, rl, id, created, started, out, hit.Reply)
			return
		} else if hit.Probe {
			log.Printf("[chat] reply cache entry is due for a re-check; req=%s goes to Quick", id)
		}
	}

	// Counted once for every attempt the request makes; the count writes the
	// key's prompt cache only once the request is billed.
	bill := s.newBilling(requestKey(r.Context()), opts)

	tried := make(map[string]bool)
	poolSize := s.store.AccountCountForSelector(selector)
	if poolSize < 1 {
		poolSize = 1
	}
	rotationCap := s.conf().MaxAccountRotations
	capActive := rotationCap > 0
	maxRotate := poolSize
	if capActive && rotationCap < maxRotate {
		maxRotate = rotationCap
	}
	// sameErrorCode and sameErrorAccounts track a request-level/system error
	// repeating on different accounts: once sameErrorLimit distinct accounts
	// report the identical code in a row, the request stops rotating instead
	// of exhausting the pool (same_error_stop_count, docs/internal/
	// gateway-ban-hardening-plan.md task 1).
	sameErrorLimit := s.conf().SameErrorStopCount
	// pendingOnly names the account a same-account retry (stale connection or
	// token refresh) must stay on, so it cannot silently consume a fresh
	// distinct account against max_account_rotations.
	pendingOnly := ""
	sameErrorCode := ""
	sameErrorAccounts := make(map[string]bool)
	// faultCode and faultAccounts suppress charging the same non-exempt
	// system error to a later account even when same_error_stop_count is 0.
	faultCode := ""
	faultAccounts := make(map[string]bool)
	// attemptedAccounts counts the distinct accounts this request tried, for
	// the rotation summary logged/recorded below.
	attemptedAccounts := make(map[string]bool)
	attemptsMade := 0
	finishRotation := func(reason string) {
		s.prom.countRotationStop(reason)
		rl.rotationSummary(attemptsMade, len(attemptedAccounts), reason)
	}
	retriedStale := false
	// authRetried records accounts whose token was already refreshed once
	// for this request: a refreshed token rejected again fails that account,
	// while another account reached by rotation gets its own one refresh.
	authRetried := make(map[string]bool)
	// retriedRefusal is set once an attempt failed for a soft refusal of the
	// client tools: the next attempt passes its reply on as it is.
	retriedRefusal := false
	// retriedStall is set once a reply that stalled before any output moved
	// to another account; from then on attempts end at requestDeadline, the
	// end of the request timeout counted from the request's start.
	retriedStall := false
	// rejectedTools is set once an account refused the request's tools: a
	// second refusal fails the request as the caller's.
	rejectedTools := false
	// avoidDrain is set after a drain-pool attempt fails with usage_blocked
	// before the request really starts: the retry goes to the ordinary pool
	// instead of trying more low-balance accounts.
	avoidDrain := false
	// commitHysteresis is true only for the request's first selection
	// attempt; retries and connection-wait retries must not update the
	// global fresh-open hysteresis.
	commitHysteresis := true
	requestTimeout := s.requestTimeoutFor(opts.target.ThinkingEffort)
	requestDeadline := started.Add(requestTimeout)
	lastRotateErr := ""
	// lastRotateCause is the setup failure that sent the request to another
	// account, the failure to report when no account is left to try.
	var lastRotateCause error
	// A request finding every account's connections in use waits for one to
	// free up instead of failing, until queueDeadline. hitLimit is set once
	// an attempt hit a connection limit: from then on the request waits
	// whatever stops it, unless waiting cannot help. Waiting requests get
	// connections in arrival order (quick.Manager.QueueForConnection).
	queueDeadline := started.Add(s.queueWaitFor())
	hitLimit := false
	// unusable names the accounts that failed the request for a reason other
	// than a full account. Waiting for a connection, it does not try them
	// again, and leaves their connections to the requests behind it.
	unusable := make(map[string]bool)
	defer s.manager.LeaveConnectionQueue(id)
	keepAlive := func() { opts.newSink(out, id, created, opts.modelEcho).KeepAlive() }
	// Quick ignores the output limit the request set, so the reply is cut
	// there by an estimate of its tokens, clamped below Quick's own output
	// ceiling.
	maxTokens := effectiveOutputLimit(opts.request.MaxTokens)
	lastAccount := ""

	// loads is what each attempt that reached Quick asked of its account's
	// quota, failed and moved-on attempts included.
	var loads []telemetry.QuotaLoad
	// endFailure is the shared terminal-failure exit: metrics, rotation
	// summary, request log and the client's error frame.
	endFailure := func(acctID string, httpStatus int, errCode, stopReason, raw, message string, drainSelected bool) {
		if drainSelected && errCode != "client_gone" && errCode != "server_restarting" {
			s.prom.countPriorityEvent("drain_failure")
		}
		log.Printf("[chat] request failed req=%s account=%s code=%s stop=%s: %s", id, acctID, errCode, stopReason, raw)
		total := bill.total(nil)
		s.recordChatMetrics(chatMetrics{
			id: id, model: opts.modelEcho, catalogModel: opts.target.CanonicalID, account: acctID, stream: opts.stream, started: started,
			status: errCode, httpStatus: httpStatus,
			usage: total, billedLocal: bill.local, quotaLoads: loads,
			sessionID: rl.sessionID(), sessionNew: rl.sessionNew(), apiKey: requestKey(r.Context()),
		})
		finishRotation(stopReason)
		rl.end(r.Context(), turnOutcome{status: errCode, httpStatus: httpStatus, errMsg: raw, usage: total})
		fail(httpStatus, errCode, message)
	}
	// lastStopCode and lastStopRotatable carry the last failed attempt's
	// shape to the loop-end rotation summary if every retry budget is spent
	// without a final answer.
	lastStopCode := ""
	lastStopRotatable := false
	lastDrainSelected := false
	for attempt := 0; attempt < maxRotate+2; attempt++ {
		attemptStart := time.Now()
		attemptsMade++
		attemptDeadline := attemptStart.Add(requestTimeout)
		if retriedStall {
			attemptDeadline = requestDeadline
		}
		turnCtx, cancel := context.WithDeadline(withRequestID(reqCtx, id), attemptDeadline)
		retryRefusal := !retriedRefusal && len(opts.request.Tools) > 0 && (!retriedStale || len(tried)+1 < maxRotate)
		onlyAccount := pendingOnly
		pendingOnly = ""
		capReached := capActive && len(attemptedAccounts) >= rotationCap
		var allowed map[string]bool
		if capReached {
			// Once the distinct-account cap is reached, restrict the pick
			// inside the store lock to accounts this request already tried;
			// a concurrent Reload cannot add a selectable account outside
			// the cap. This covers main picks, bonus retries, fallbacks and
			// connection-wait retries alike.
			allowed = attemptedAccounts
		}
		acct, events, drainSelected, err := s.startTurn(turnCtx, opts.target, opts.request, tried, allowed, retryRefusal, simple, avoidDrain, commitHysteresis, onlyAccount, rl)
		commitHysteresis = false
		if acct.ID == "" && onlyAccount != "" && (errors.Is(err, auth.ErrAllCoolingDown) || quick.IsConnectionLimit(err)) && !(capActive && len(attemptedAccounts) >= rotationCap) {
			// The account a same-account retry was pinned to is no longer
			// available (cooling down or saturated); fall back to an ordinary
			// pick only while the distinct-account cap still allows another
			// account.
			acct, events, drainSelected, err = s.startTurn(turnCtx, opts.target, opts.request, tried, nil, retryRefusal, simple, avoidDrain, false, "", rl)
		}
		lastDrainSelected = drainSelected
		if acct.ID != "" {
			s.inflight.setAccount(flight, acct.ID)
			attemptedAccounts[acct.ID] = true
		}
		if err != nil {
			cancel()
			startErr := err
			if drainSelected && isUsageBlockedError(err) {
				s.prom.countPriorityEvent("drain_usage_blocked")
				avoidDrain = true
			}
			if reqCtx.Err() != nil {
				// The client left, so the failure says nothing about the
				// account: no rotation, no failure counted against it.
				total := bill.total(nil)
				s.recordChatMetrics(chatMetrics{
					id: id, model: opts.modelEcho, catalogModel: opts.target.CanonicalID, account: acct.ID, stream: opts.stream, started: started,
					status: "client_gone", httpStatus: 499,
					usage: total, billedLocal: bill.local, quotaLoads: loads,
					sessionID: rl.sessionID(), sessionNew: rl.sessionNew(), apiKey: requestKey(r.Context()),
				})
				finishRotation("client_gone")
				rl.end(r.Context(), turnOutcome{status: "client_gone", httpStatus: 499, errMsg: "the client left before the reply", usage: total})
				return
			}
			refusedAgain := rejectedTools && quick.IsToolsRejected(err)
			rejectedTools = rejectedTools || quick.IsToolsRejected(err)
			limited := quick.IsConnectionLimit(err)
			hitLimit = hitLimit || limited
			// A connection limit moves the request to another account only
			// before the queue's deadline, and only while some account is
			// not held for a request waiting ahead of it.
			rotate := !limited || (time.Now().Before(queueDeadline) && s.manager.MayTakeConnection(id))
			// wasRotatable is captured now: a cap or same-error stop below
			// reassigns err from lastRotateErr as a plain error, on which
			// rotatable would wrongly answer true.
			wasRotatable := rotatable(err)
			sameErrorAbort := false
			if acct.ID != "" && wasRotatable && !refusedAgain && rotate {
				code := upstreamCode(err)
				repeat, sameStop := sameErrorStreak(&sameErrorCode, sameErrorAccounts, code, acct.ID, sameErrorLimit)
				sameErrorAbort = sameStop
				faultRepeat := accountFaultRepeat(&faultCode, faultAccounts, code, acct.ID)
				if accountFault(code) && !repeat && !faultRepeat {
					s.store.NoteFailure(acct.ID)
				}
				s.coolDownAfter(acct, err, id)
				canRotateMore := len(tried)+1 < maxRotate
				if capActive && len(attemptedAccounts) >= rotationCap {
					canRotateMore = false
				}
				if canRotateMore && !sameStop {
					tried[acct.ID] = true
					if !limited {
						unusable[acct.ID] = true
					}
					lastRotateErr = err.Error()
					lastRotateCause = err
					lastStopCode = code
					lastStopRotatable = true
					if drainSelected {
						s.prom.countPriorityEvent("drain_retry")
					}
					log.Printf("[chat] rotating away from account=%s req=%s: session setup failed: %v", acct.ID, id, err)
					continue
				}
				// Past the rotation cap, one bonus retry is allowed only when
				// the whole pool, not just this request's configured cap, is
				// exhausted: PickAccountExcluding would otherwise be free to
				// draw a distinct account this cap was meant to refuse.
				// same_error_stop_count's early stop never gets this bonus.
				if !sameStop && !retriedStale && transient(err) && len(tried)+1 >= poolSize {
					retriedStale = true
					lastStopCode = code
					lastStopRotatable = true
					if drainSelected {
						s.prom.countPriorityEvent("drain_retry")
					}
					log.Printf("[chat] session setup failed on account=%s req=%s; retrying once: %v", acct.ID, id, err)
					continue
				}
			}
			if mayWaitForConnection(hitLimit, wasRotatable, refusedAgain, sameErrorAbort) && s.waitForConnection(reqCtx, id, unusable, queueDeadline, keepAlive) {
				if drainSelected {
					s.prom.countPriorityEvent("drain_retry")
				}
				log.Printf("[chat] a Quick connection may be free; retrying req=%s", id)
				tried = maps.Clone(unusable)
				lastRotateErr = ""
				lastRotateCause = nil
				retriedStale = false
				lastStopCode = upstreamCode(err)
				lastStopRotatable = true
				attempt = -1
				continue
			}
			failure := err
			noAccountLeft := errors.Is(startErr, auth.ErrAllCoolingDown)
			if errors.Is(err, auth.ErrAllCoolingDown) && lastRotateCause != nil {
				// Nothing was left to pick because the accounts not yet tried
				// are cooling down, which is not why this request failed.
				failure = lastRotateCause
			}
			status, errCode := classifyStartError(failure)
			throttled := cooledDown(failure)
			// raw is the final failure's own text, matching status/code and
			// the last upstream error; lastRotateErr is only a fallback when
			// the failure carries no text.
			raw := ""
			if failure != nil {
				raw = failure.Error()
			}
			if raw == "" {
				raw = lastRotateErr
			}
			// The client sees a fixed sentence per code; the raw upstream text
			// goes to the server log and the request log below.
			message := clientErrorText(errCode, id)
			var overflow *quick.ContextOverflowError
			if errors.As(failure, &overflow) && overflow.Tokens > 0 {
				message = contextOverflowText(opts.protocol, overflow.Tokens, overflow.Limit)
			}
			if quick.IsToolsRejected(failure) {
				message = clientErrorText("tools_rejected", id)
			}
			if throttled {
				message = s.announceRetryAfter(out, message)
			}
			capReached := capActive && len(attemptedAccounts) >= rotationCap
			untriedAvail := s.hasUntriedAvailable(tried, attemptedAccounts, selector)
			rotatableFail := wasRotatable && !refusedAgain
			stopReason := rotationStopReason(rotationStopInput{
				sameError:     sameErrorAbort,
				noAccount:     noAccountLeft || (rotatableFail && !untriedAvail),
				capReached:    capReached,
				untriedAvail:  untriedAvail,
				rotatableFail: rotatableFail,
				clientGone:    errCode == "client_gone",
				code:          errCode,
			})
			endFailure(acct.ID, status, errCode, stopReason, raw, message, drainSelected)
			return
		}

		// The request has its session; nobody waits behind it any longer.
		s.manager.LeaveConnectionQueue(id)
		lastAccount = acct.ID
		canRetryStale := !retriedStale
		canRetryAuth := !authRetried[acct.ID]
		capReached = capActive && len(attemptedAccounts) >= rotationCap
		canRotate := !capReached && len(tried)+1 < maxRotate
		canRetryStall := canRotate && !retriedStall && time.Until(requestDeadline) >= minStallRetry
		// A response names the model that served it (see servedModels); a
		// JSON sink replaces this with the turn's own report.
		model := s.served.lookup(acct.ID, opts.target.AgentMode, opts.modelEcho)
		var sink turnSink = retryAfterSink{turnSink: opts.newSink(out, id, created, model), s: s, out: out}
		var recorder *replyRecorder
		if cacheable {
			recorder = &replyRecorder{turnSink: sink}
			sink = recorder
		}
		directive := s.pumpTurn(turnCtx, cancel, opts.protocol, id, acct, opts.request, opts.stops, maxTokens, events, canRetryStale, canRetryAuth, canRotate, canRetryStall, sink, rl, bill)
		cancel()
		loads = append(loads, quotaLoadOf(acct.ID, opts.target.CanonicalID, attemptStart, time.Now(), directive))
		s.store.NoteQuotaActivity(acct.ID)
		rl.attemptDone(directive)
		if directive.kind != "" {
			// Quick already billed what this failed attempt reported; the
			// retry takes its place, so its usage is added to the request's.
			bill.addSpent(directive.usage)
		}
		s.recordServed(acct.ID, opts.target.AgentMode, directive.usage)
		// Track the identical request-level error across accounts even when
		// the first retry is pumpTurn's same-account stale_conn retry (the
		// first retryable mid-stream error takes that branch before
		// rotate_account), and let an exempt same-account retry (auth_error,
		// stream_closed, ...) reset the streak as the pure tracker specifies.
		// Terminal errors advance the same tracker only when pumpTurn could
		// not retry/rotate them because of the rotation cap or pool limit
		// (rotateBlocked); client, guardrail and other direct terminal
		// answers never turn into same_error, and a successful reply leaves
		// the tracker alone.
		midStreamRepeat, midStreamSameStop := false, false
		trackSameError := directive.kind == "rotate_account" || directive.kind == "stale_conn" || directive.kind == "auth_refresh" ||
			(directive.kind == "" && directive.rotateBlocked && directive.status != "ok")
		if trackSameError {
			midStreamRepeat, midStreamSameStop = sameErrorStreak(&sameErrorCode, sameErrorAccounts, directive.status, acct.ID, sameErrorLimit)
		}
		faultRepeat := accountFaultRepeat(&faultCode, faultAccounts, directive.status, acct.ID)
		if accountFault(directive.status) && !midStreamRepeat && !faultRepeat {
			s.store.NoteFailure(acct.ID)
		}

		switch directive.status {
		case "soft_refusal":
			retriedRefusal = true
		case "stream_idle_timeout":
			retriedStall = directive.kind == "rotate_account"
		}
		if midStreamSameStop && (directive.kind == "rotate_account" || directive.kind == "stale_conn") {
			// The same request-level error has now repeated on
			// sameErrorLimit different accounts: stop rotating and answer
			// with it instead of trying another account (same_error_stop_count,
			// docs/internal/gateway-ban-hardening-plan.md task 1). pumpTurn
			// left this directive unanswered on purpose, expecting a retry;
			// sink.Fail has not been called yet.
			tried[acct.ID] = true
			unusable[acct.ID] = true
			status, code, message := terminalDirectiveFailure(directive, id)
			log.Printf("[chat] request failed req=%s account=%s code=%s stop=same_error: %s", id, acct.ID, code, directive.errMsg)
			sink.Fail(status, code, message)
			directive.kind = ""
			directive.status = code
			directive.httpStatus = status
		}
		if drainSelected {
			if directive.status == "usage_blocked" || directive.eventKind == "usage_blocked" {
				s.prom.countPriorityEvent("drain_usage_blocked")
				avoidDrain = true
			}
			if directive.kind == "" && directive.status != "ok" &&
				directive.status != "client_gone" && directive.status != "server_restarting" {
				s.prom.countPriorityEvent("drain_failure")
			}
		}
		switch directive.kind {
		case "stale_conn":
			retriedStale = true
			pendingOnly = acct.ID
			lastStopCode = directive.status
			lastStopRotatable = true
			log.Printf("[chat] transient upstream error account=%s req=%s code=%s; retrying once on a fresh session", acct.ID, id, directive.status)
			if directive.backoff > 0 {
				select {
				case <-reqCtx.Done():
					return
				case <-time.After(directive.backoff):
				}
			}
			if drainSelected {
				s.prom.countPriorityEvent("drain_retry")
			}
			continue
		case "auth_refresh":
			authRetried[acct.ID] = true
			s.manager.InvalidateConn(acct.ID)
			log.Printf("[chat] upstream auth error account=%s req=%s; forcing token refresh and retrying once", acct.ID, id)
			if _, refreshErr := s.store.RefreshRejected(r.Context(), acct.ID, acct.AccessToken); refreshErr != nil {
				rl.refreshRejected(acct.ID, refreshErr)
				s.store.MarkCooldown(acct.ID, 2*time.Minute, refreshErr.Error())
				tried[acct.ID] = true
				unusable[acct.ID] = true
				lastRotateErr = refreshErr.Error()
				lastRotateCause = refreshErr
				// A failed refresh must not silently consume a new distinct
				// account once the rotation cap is reached.
				if capActive && len(attemptedAccounts) >= rotationCap {
					status, errCode := classifyStartError(refreshErr)
					untriedAvail := s.hasUntriedAvailable(tried, attemptedAccounts, selector)
					stopReason := rotationStopReason(rotationStopInput{
						noAccount:     !untriedAvail,
						capReached:    true,
						untriedAvail:  untriedAvail,
						rotatableFail: true,
						code:          errCode,
					})
					endFailure(acct.ID, status, errCode, stopReason, lastRotateErr, clientErrorText(errCode, id), drainSelected)
					return
				}
			} else {
				pendingOnly = acct.ID
			}
			if drainSelected {
				s.prom.countPriorityEvent("drain_retry")
			}
			continue
		case "rotate_account":
			tried[acct.ID] = true
			unusable[acct.ID] = true
			lastRotateErr = directive.errMsg
			lastStopCode = directive.status
			lastStopRotatable = true
			if drainSelected {
				s.prom.countPriorityEvent("drain_retry")
			}
			log.Printf("[chat] rotating away from account=%s req=%s reason=%s", acct.ID, id, directive.status)
			continue
		default:
			var ttft time.Duration
			if !directive.firstOut.IsZero() {
				ttft = directive.firstOut.Sub(started)
			}
			local := bill.count(directive.usage)
			total := bill.total(directive.usage)
			bill.charged(directive.usage)
			s.recordChatMetrics(chatMetrics{
				id: id, model: opts.modelEcho, catalogModel: opts.target.CanonicalID, account: acct.ID, stream: opts.stream, started: started,
				status: directive.status, httpStatus: directive.httpStatus,
				usage: total, local: local, billedLocal: bill.local, toolCalls: directive.toolCalls, ttft: ttft, quotaLoads: loads,
				sessionID: rl.sessionID(), sessionNew: rl.sessionNew(), apiKey: requestKey(r.Context()), warm: rl.warmSpare(),
			})
			if recorder != nil {
				s.learnReply(id, cacheKey, recorder, directive.status)
			}
			untriedAvail := s.hasUntriedAvailable(tried, attemptedAccounts, selector)
			stopReason := rotationStopReason(rotationStopInput{
				sameError:     midStreamSameStop,
				noAccount:     directive.rotateBlocked && !untriedAvail,
				capReached:    capActive && len(attemptedAccounts) >= rotationCap,
				untriedAvail:  untriedAvail,
				rotatableFail: directive.rotateBlocked,
				clientGone:    directive.status == "client_gone",
				code:          directive.status,
			})
			finishRotation(stopReason)
			rl.end(r.Context(), turnOutcome{
				status: directive.status, httpStatus: directive.httpStatus, finish: directive.finish, errMsg: directive.errMsg,
				usage: total, local: local, billedLocal: bill.local,
			})
			return
		}
	}
	// Every retry budget is spent without a final answer.
	const raw = "Quick cloud did not complete the request after retries."
	if lastDrainSelected {
		s.prom.countPriorityEvent("drain_failure")
	}
	total := bill.total(nil)
	local := bill.count(nil)
	s.recordChatMetrics(chatMetrics{
		id: id, model: opts.modelEcho, catalogModel: opts.target.CanonicalID, account: lastAccount, stream: opts.stream, started: started,
		status: "retries_exhausted", httpStatus: http.StatusBadGateway,
		usage: total, local: local, billedLocal: bill.local, quotaLoads: loads,
		sessionID: rl.sessionID(), sessionNew: rl.sessionNew(), apiKey: requestKey(r.Context()),
	})
	untriedAvail := s.hasUntriedAvailable(tried, attemptedAccounts, selector)
	stopReason := rotationStopReason(rotationStopInput{
		noAccount:     lastStopRotatable && !untriedAvail,
		capReached:    capActive && len(attemptedAccounts) >= rotationCap,
		untriedAvail:  untriedAvail,
		rotatableFail: lastStopRotatable,
		code:          lastStopCode,
	})
	finishRotation(stopReason)
	rl.end(r.Context(), turnOutcome{status: "retries_exhausted", httpStatus: http.StatusBadGateway, errMsg: raw, usage: total, local: local, billedLocal: bill.local})
	fail(http.StatusBadGateway, "upstream_error", clientErrorText("upstream_error", id))
}

// refuseAttachments answers a request none of whose attachments can reach
// Quick (quick.CheckAttachments) with a 400 that names each one and why. The
// reasons are the gateway's own checks of the caller's bytes, with no upstream
// text in them, so unlike other failures the caller reads them. The request is
// logged and counted like any failed one, but it takes no account, connection
// or turn slot and, like any request refused as invalid, does not count
// toward its key's limits.
func (s *Server) refuseAttachments(w http.ResponseWriter, r *http.Request, opts completionOptions, refused []string) {
	started := time.Now()
	id := requestIDOrNew(r.Context(), opts.idPrefix)
	w.Header().Set("X-Request-Id", id)
	rl := s.beginRequestLog(r, id, opts, started)
	raw := "none of the attachments can be sent: " + strings.Join(refused, "; ")
	log.Printf("[chat] request refused req=%s: %s", id, raw)
	s.recordChatMetrics(chatMetrics{
		id: id, model: opts.modelEcho, catalogModel: opts.target.CanonicalID, stream: opts.stream, started: started,
		status: "invalid_request", httpStatus: http.StatusBadRequest,
		sessionID: rl.sessionID(), sessionNew: rl.sessionNew(), apiKey: requestKey(r.Context()),
	})
	rl.end(r.Context(), turnOutcome{status: "invalid_request", httpStatus: http.StatusBadRequest, errMsg: raw})
	opts.newSink(newSSEWriter(w), id, started.Unix(), opts.modelEcho).
		Fail(http.StatusBadRequest, "invalid_request", attachmentsRefusedText(refused, id))
}

// waitForConnection waits in the connection queue until a connection may be
// free for the request, sending keep-alives meanwhile; false when the deadline
// passes or the client leaves. exclude names the accounts it does not try.
// Once no request ahead holds every account for it (at the head, for one),
// it also looks every few seconds, as a connection can free up without a
// release: a release that raced the failed dial, a cooldown or a lowered cap
// ending.
func (s *Server) waitForConnection(ctx context.Context, id string, exclude map[string]bool, deadline time.Time, keepAlive func()) bool {
	wait := time.Until(deadline)
	if wait <= 0 {
		return false
	}
	wake := s.manager.QueueForConnection(id, exclude)
	if s.onConnectionWait != nil {
		s.onConnectionWait()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	// Keep the production five-second recheck, but a shortened wait (tests)
	// still looks once before its deadline.
	recheckEvery := min(5*time.Second, max(wait/2, time.Millisecond))
	recheck := time.NewTicker(recheckEvery)
	defer recheck.Stop()
	var tick <-chan time.Time
	if interval := s.keepAlive; interval > 0 {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		tick = ticker.C
	}
	for {
		select {
		case <-wake:
			return true
		case <-recheck.C:
			if s.manager.MayTakeConnection(id) {
				return true
			}
		case <-tick:
			keepAlive()
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

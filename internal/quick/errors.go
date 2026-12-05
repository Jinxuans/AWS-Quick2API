package quick

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// UpstreamError is a classified failure of Quick's cloud gateway or of the
// connection to it. The HTTP layer decides from Kind, Code and Retryable
// whether to retry the turn, move it to another account, or fail it.
type UpstreamError struct {
	// Kind is "error", "rate_limited", "usage_blocked" or "guardrail_blocked".
	Kind string
	// Code is normalized: "stream_closed", "connect_failed", "connect_timeout",
	// "delivery_failure", "service_overloaded", "service_error",
	// "stream_idle_timeout", "request_timeout", "frame_too_large", "auth_error",
	// "context_overflow", "connection_limit", or Quick's own code when none of
	// these applies.
	Code string
	Msg  string
	// Retryable marks a transient failure that another attempt may not hit.
	Retryable bool
	// FailedFrame names the client frame Quick rejected, when it says so.
	FailedFrame string
	// Raw is the frame Quick sent, cut to maxRawError bytes, for the
	// conversation log's diagnostics.
	Raw string
}

func (e *UpstreamError) Error() string { return e.Msg }

// connectionLost is a socket that died under a turn; a fresh conversation
// can run the turn again.
func connectionLost(message string) *UpstreamError {
	return &UpstreamError{Kind: "error", Code: "stream_closed", Msg: message, Retryable: true}
}

// networkFailure is a request that never reached Quick.
func networkFailure(err error) *UpstreamError {
	return &UpstreamError{Kind: "error", Code: "connect_failed", Msg: err.Error(), Retryable: true}
}

// timedOut is a reply that stopped arriving.
func timedOut(message string) *UpstreamError {
	return &UpstreamError{Kind: "error", Code: "stream_idle_timeout", Msg: message}
}

// requestTimedOut is a reply still running when the request's time is up.
// Not retryable: the request has no time left for another attempt.
func requestTimedOut(message string) *UpstreamError {
	return &UpstreamError{Kind: "error", Code: "request_timeout", Msg: message}
}

// skillPreloadMissing is a fresh session whose model started without the
// client tools' skill: its tool calls would fail as unknown tools. Another
// session usually loads it.
func skillPreloadMissing(message string) *UpstreamError {
	return &UpstreamError{Kind: "error", Code: "skill_preload_missing", Msg: message, Retryable: true}
}

// skillPreloadGaveUp is the miss that follows a request's last retry: it
// fails the request instead of importing the history once more.
func skillPreloadGaveUp(message string, retries int) *UpstreamError {
	return &UpstreamError{Kind: "error", Code: "skill_preload_missing",
		Msg: fmt.Sprintf("%s; gave up after %d retries", message, retries)}
}

// emptyReply is a turn Quick completed without any reply content; a fresh
// session usually answers.
func emptyReply() *UpstreamError {
	return &UpstreamError{Kind: "error", Code: "empty_reply", Msg: "Quick cloud completed with an empty reply", Retryable: true}
}

// connectionLimit is an account whose Quick connections are all in use, by
// this gateway or by another client of the same account.
func connectionLimit(message string) *UpstreamError {
	return &UpstreamError{Kind: "error", Code: "connection_limit", Msg: message, Retryable: true}
}

// PoolSaturated is the failure of a pick that found every account able to
// serve full: no dial was made, so nothing was learned about any account.
func PoolSaturated() *UpstreamError {
	return connectionLimit("all Quick connections of every available account are in use")
}

// IsConnectionLimit reports a session setup that failed because the account
// had no free Quick connection.
func IsConnectionLimit(err error) bool {
	var upstream *UpstreamError
	return errors.As(err, &upstream) && upstream.Code == "connection_limit"
}

// httpFailure classifies a non-2xx response from Quick's gateway.
func httpFailure(status int, message string) error {
	message = fmt.Sprintf("%s (%d)", message, status)
	switch {
	case status == 401 || status == 403:
		return &AuthError{Status: status, Msg: message}
	case status == 429:
		return &UpstreamError{Kind: "rate_limited", Code: "rate_limited", Msg: message}
	case status >= 500:
		return &UpstreamError{Kind: "error", Code: "service_error", Msg: message, Retryable: true}
	}
	return errors.New(message)
}

// errorEvent turns a failed turn into the event the HTTP layer acts on.
func errorEvent(err error) StreamEvent {
	var upstream *UpstreamError
	var authErr *AuthError
	var invalid *InvalidRequestError
	var overflow *ContextOverflowError
	switch {
	case errors.As(err, &upstream):
		return StreamEvent{
			Kind:        upstream.Kind,
			ErrorCode:   upstream.Code,
			ErrorMsg:    upstream.Msg,
			Retryable:   upstream.Retryable,
			FailedFrame: upstream.FailedFrame,
		}
	case errors.As(err, &authErr):
		return StreamEvent{Kind: "error", ErrorCode: "auth_error", ErrorMsg: err.Error()}
	case errors.As(err, &overflow):
		return StreamEvent{Kind: "error", ErrorCode: "context_overflow", ErrorMsg: err.Error()}
	case errors.As(err, &invalid):
		return StreamEvent{Kind: "error", ErrorCode: "invalid_request", ErrorMsg: err.Error()}
	case errors.Is(err, context.Canceled):
		// The API client went away; Quick did nothing wrong.
		return StreamEvent{Kind: "error", ErrorCode: "client_gone", ErrorMsg: err.Error()}
	case errors.Is(err, context.DeadlineExceeded):
		// Only the request's own deadline ends a turn this way.
		return StreamEvent{Kind: "error", ErrorCode: "request_timeout", ErrorMsg: err.Error()}
	}
	return StreamEvent{Kind: "error", ErrorCode: "upstream_error", ErrorMsg: err.Error()}
}

// exceptionError classifies an EventStream exception frame.
func exceptionError(frame *DecodedAIDPFrame) *UpstreamError {
	failure, _ := classifyErrorFrame(nil, map[string]any{"code": frame.ErrorCode, "message": frame.ErrorMsg})
	return failure
}

// classifyErrorFrame normalizes Quick's `type:"error"` frames, whose fields sit
// either in the payload or at the top level. ignore reports background
// cleanup errors (a session_delete that was not confirmed) that must not fail
// an active turn.
func classifyErrorFrame(rawJSON []byte, payload map[string]any) (failure *UpstreamError, ignore bool) {
	var raw map[string]any
	if len(rawJSON) > 0 {
		_ = json.Unmarshal(rawJSON, &raw)
	}
	field := func(keys ...string) string {
		if value := strField(payload, keys...); value != "" {
			return value
		}
		return strField(raw, keys...)
	}
	operation := field("operation")
	failedFrame := field("failed_frame_type")
	message := field("message", "error", "detail", "reason", "errorMessage")
	code := field("error_code", "code", "error_type")
	status := intField(payload, "status_code")
	if status == 0 {
		status = intField(raw, "status_code")
	}
	retryableValue, hasRetryable := boolField(payload, "retryable")
	if !hasRetryable {
		retryableValue, hasRetryable = boolField(raw, "retryable")
	}

	if operation == "session_delete" || failedFrame == "session_delete" || strings.HasPrefix(strings.ToLower(message), "error deleting session:") {
		return nil, true
	}
	if message == "" {
		if code != "" {
			message = fmt.Sprintf("Upstream Quick error (%s)", code)
		} else {
			message = "Unknown upstream Quick error: " + truncate(strings.TrimSpace(string(rawJSON)), 240)
		}
	}

	failure = &UpstreamError{Kind: "error", Code: code, Msg: message, FailedFrame: failedFrame, Raw: rawErrorText(rawJSON, payload)}
	lowerCode := strings.ToLower(code)
	lowerAll := strings.ToLower(code + " " + message)
	switch {
	case lowerCode == "limitexceededexception" || strings.Contains(lowerAll, "too many active connections"):
		failure.Code = "connection_limit"
		failure.Retryable = true
	case lowerCode == "usage_limit" || lowerCode == "usage_blocked" || (strings.Contains(lowerAll, "usage") && strings.Contains(lowerAll, "limit")):
		failure.Kind = "usage_blocked"
		if failure.Code == "" {
			failure.Code = "usage_blocked"
		}
	case lowerCode == "throttled" || lowerCode == "throttlingexception" || lowerCode == "rate_limited" || status == 429 || strings.Contains(lowerAll, "rate_limit") || strings.Contains(lowerAll, "throttl"):
		failure.Kind = "rate_limited"
		if failure.Code == "" {
			failure.Code = "rate_limited"
		}
	case lowerCode == "content_filtered" || lowerCode == "guardrail_blocked":
		failure.Kind = "guardrail_blocked"
		if failure.Code == "" {
			failure.Code = "content_filtered"
		}
	case lowerCode == "auth_error" || lowerCode == "unauthorized_key" || lowerCode == "expiredtokenexception" || lowerCode == "unrecognizedclientexception" ||
		strings.Contains(message, "AWS authentication failed") || strings.Contains(message, "ExpiredToken") || strings.Contains(message, "UnauthorizedAccess") || strings.Contains(message, "AccessDenied"):
		failure.Code = "auth_error"
	case lowerCode == "context_overflow":
		failure.Code = "context_overflow"
	case lowerCode == "frametoolarge":
		failure.Code = "frame_too_large"
	case lowerCode == "internalfailure" || lowerCode == "session_stale" || strings.Contains(strings.ToLower(message), "failed to deliver message"):
		if failure.Code == "" {
			failure.Code = "delivery_failure"
		}
		failure.Retryable = true
	case lowerCode == "permissionwritefailure":
		// Quick could not store the decision the gateway sent and ended the
		// agent run. The usual cause, an approval missing the request's
		// identifiers, is fixed in answerPermission; a retry on a fresh
		// session is what remains for any other cause.
		failure.Retryable = true
	case lowerCode == "service_overloaded" || lowerCode == "service_error" || lowerCode == "stream_interrupted" || lowerCode == "buffered_stream_exhausted" || lowerCode == "timeout" ||
		lowerCode == "internalserverexception" || lowerCode == "serviceunavailableexception" || status == 503:
		failure.Retryable = true
	}
	if failure.Code == "" {
		failure.Code = "upstream_error"
	}
	// A full account frees up as soon as a connection closes, and a failed
	// permission write leaves nothing to resume, whatever Quick says about
	// retrying the frame.
	if hasRetryable && failure.Code != "connection_limit" && lowerCode != "permissionwritefailure" {
		failure.Retryable = retryableValue
	}
	return failure, false
}

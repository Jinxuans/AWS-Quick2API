package server

import "strings"

// clientErrorText is the message an API client sees when a request fails
// upstream. Upstream text — Quick frames, Quick and AWS REST bodies, STS and
// token-refresh errors — never leaves the gateway: it can name the provider or
// an account, and a reseller platform may act on it (new-api disables a channel
// whose error message contains certain provider phrases). The raw text stays in
// the server log and the console request log; the request id in the message
// finds it there.
//
// Status, error type and code are the caller's; only the message is worded here.
func clientErrorText(code, requestID string) string {
	var text string
	switch code {
	case "upstream_auth_error", "auth_error":
		text = "The upstream model rejected this request's credentials."
	case "rate_limit_exceeded", "rate_limited", "usage_blocked":
		text = "The service is rate limiting requests right now."
	case "request_timeout":
		text = "The upstream model did not finish within the request timeout."
	case "stream_idle_timeout":
		text = "The upstream model stopped sending events before the reply finished."
	case "empty_stream":
		text = "The upstream model finished without a reply."
	case "content_filter":
		text = "The request was blocked by the content filter."
	case "invalid_request", "context_length_exceeded":
		text = "The upstream model rejected this request as invalid."
	case "tools_rejected":
		text = "The upstream model rejected this request's tool definitions."
	default:
		text = "The upstream model failed to answer this request."
	}
	return text + " (request id: " + requestID + ")"
}

// attachmentsRefusedText is the message for a request none of whose
// attachments can be sent (quick.CheckAttachments). Its reasons come from the
// gateway's own checks of the caller's bytes, never from upstream, so it says
// what to fix.
func attachmentsRefusedText(reasons []string, requestID string) string {
	return "None of the attachments in the last message can be used: " + strings.Join(reasons, "; ") + ". (request id: " + requestID + ")"
}

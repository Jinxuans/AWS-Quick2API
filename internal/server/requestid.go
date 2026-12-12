package server

import (
	"context"
	"strings"

	"quick2api/internal/quick"
)

// newRequestID is the id the earliest middleware assigns to a /v1 request:
// the same one the log and the error messages quote, with the protocol's own
// prefix.
func newRequestID(path string) string {
	prefix := "req_"
	switch {
	case path == "/v1/chat/completions":
		prefix = "chatcmpl-"
	case strings.HasPrefix(path, "/v1/messages"):
		prefix = "msg_"
	case strings.HasPrefix(path, "/v1/responses"):
		prefix = "resp_"
	}
	return prefix + strings.ReplaceAll(quick.NewUUID(), "-", "")[:24]
}

// requestIDOrNew keeps the id the middleware assigned; a handler called
// without it (the admin playground) gets a fresh one in its protocol prefix.
func requestIDOrNew(ctx context.Context, prefix string) string {
	if id := requestID(ctx); id != "" {
		return id
	}
	return prefix + strings.ReplaceAll(quick.NewUUID(), "-", "")[:24]
}

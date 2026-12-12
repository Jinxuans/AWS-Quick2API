package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"quick2api/internal/auth"
	"quick2api/internal/quick"
)

// A request the caller got wrong (here: every attachment refused) fails the
// turn after session setup; it is a 400 and is not retried on another account.
func TestInvalidRequestTurnErrorIsA400NotRetried(t *testing.T) {
	srv := newTestServer(t)
	srv.conf().SSEKeepAliveSec = -1
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := make(chan quick.StreamEvent, 1)
	events <- quick.StreamEvent{Kind: "error", ErrorCode: "invalid_request", ErrorMsg: "none of the attachments could be delivered to Quick: a.svg"}
	close(events)
	w := httptest.NewRecorder()
	dir := srv.serveNonStreaming(w, cancel, auth.Account{ID: "t1"}, "chatcmpl-x", 1700000000, "quick-fast", nil, events, true, true, false)
	if w.Code != http.StatusBadRequest || dir.kind != "" || !strings.Contains(dir.errMsg, "a.svg") {
		t.Fatalf("code=%d dir=%+v body=%s, want a 400 without retry and the raw text in the log", w.Code, dir, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "a.svg") || !strings.Contains(w.Body.String(), "(request id: ") {
		t.Fatalf("the client must get a neutral message, not the upstream text: %s", w.Body.String())
	}
}

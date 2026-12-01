package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// sseWriteTimeout bounds one frame's write and flush. A client that stays
// connected but stops reading fills the socket buffers; without a bound the
// request goroutine would block in Write for as long as the client likes,
// holding its max_concurrent_turns slot and its Quick connection.
var sseWriteTimeout = 15 * time.Second

// sseWriter is one response's writer. It lives as long as the response, so a
// retried attempt's sink sees what an earlier attempt already sent: headers
// committed by keep-alive comments, and whether any event reached the client.
// Only the request's goroutine writes to it, so no locking is needed.
type sseWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
	// started reports committed headers: the status can no longer change.
	started bool
	// emitted reports that a protocol event reached the client. Keep-alive
	// comments do not count, so a turn can still be retried after them.
	emitted bool
	// broken reports a failed or timed-out write: the client is gone or
	// stalled, and nothing more is sent.
	broken bool
	// onBroken runs once, on the first failed write; the request uses it to
	// cancel its upstream turn.
	onBroken func()
	rc       *http.ResponseController
}

func newSSEWriter(w http.ResponseWriter) *sseWriter {
	flusher, _ := w.(http.Flusher)
	return &sseWriter{w: w, flusher: flusher, rc: http.NewResponseController(w)}
}

// write sends one frame and flushes it within sseWriteTimeout. The first
// failure marks the writer broken and calls onBroken; later frames are
// dropped instead of each waiting out its own timeout.
func (s *sseWriter) write(format string, args ...any) {
	if s.broken {
		return
	}
	// A writer without deadline support (a test recorder) is written without one.
	deadlined := s.rc.SetWriteDeadline(time.Now().Add(sseWriteTimeout)) == nil
	_, err := fmt.Fprintf(s.w, format, args...)
	if err == nil {
		err = s.flushErr()
	}
	if deadlined {
		_ = s.rc.SetWriteDeadline(time.Time{})
	}
	if err != nil {
		s.broken = true
		if s.onBroken != nil {
			s.onBroken()
		}
	}
}

func (s *sseWriter) flushErr() error {
	if s.flusher == nil {
		return nil
	}
	return s.rc.Flush()
}

func (s *sseWriter) start() {
	if s.started {
		return
	}
	s.started = true
	s.w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	s.w.Header().Set("Cache-Control", "no-cache")
	s.w.Header().Set("Connection", "keep-alive")
	s.w.Header().Set("X-Accel-Buffering", "no")
	s.w.WriteHeader(http.StatusOK)
	s.write("")
}

func (s *sseWriter) comment(text string) {
	s.start()
	s.write(": %s\n\n", text)
}

// data writes a bare `data:` frame, the OpenAI Chat Completions shape.
func (s *sseWriter) data(value any) {
	s.dataRaw(marshalEvent(value))
}

// dataRaw writes an already-encoded payload.
func (s *sseWriter) dataRaw(payload string) {
	s.start()
	s.emitted = true
	s.write("data: %s\n\n", payload)
}

func (s *sseWriter) done() {
	s.dataRaw("[DONE]")
}

// event writes a named SSE frame, the Anthropic and Responses shape.
func (s *sseWriter) event(name string, value any) {
	s.start()
	s.emitted = true
	s.write("event: %s\ndata: %s\n\n", name, marshalEvent(value))
}

func marshalEvent(value any) string {
	if raw, ok := value.(json.RawMessage); ok {
		return string(raw)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

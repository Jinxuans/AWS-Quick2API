package server

import (
	"encoding/json"
	"fmt"
	"net/http"
)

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
}

func newSSEWriter(w http.ResponseWriter) *sseWriter {
	flusher, _ := w.(http.Flusher)
	return &sseWriter{w: w, flusher: flusher}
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
	s.flush()
}

func (s *sseWriter) flush() {
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

func (s *sseWriter) comment(text string) {
	s.start()
	_, _ = fmt.Fprintf(s.w, ": %s\n\n", text)
	s.flush()
}

// data writes a bare `data:` frame, the OpenAI Chat Completions shape.
func (s *sseWriter) data(value any) {
	s.dataRaw(marshalEvent(value))
}

// dataRaw writes an already-encoded payload.
func (s *sseWriter) dataRaw(payload string) {
	s.start()
	s.emitted = true
	_, _ = fmt.Fprintf(s.w, "data: %s\n\n", payload)
	s.flush()
}

func (s *sseWriter) done() {
	s.dataRaw("[DONE]")
}

// event writes a named SSE frame, the Anthropic and Responses shape.
func (s *sseWriter) event(name string, value any) {
	s.start()
	s.emitted = true
	_, _ = fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, marshalEvent(value))
	s.flush()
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

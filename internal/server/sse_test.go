package server

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A client that stays connected but never reads must not hold the handler: the
// write times out, the writer reports it once through onBroken and later
// frames are dropped. The handler goes through statusRecorder, as in the
// server, so the deadline has to reach the connection through Unwrap.
func TestSSEWriterStalledClientTimesOut(t *testing.T) {
	old := sseWriteTimeout
	sseWriteTimeout = 300 * time.Millisecond
	defer func() { sseWriteTimeout = old }()

	type result struct {
		broken  bool
		cancels int
		elapsed time.Duration
	}
	done := make(chan result, 1)
	started := time.Now()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		out := newSSEWriter(w)
		cancels := 0
		out.onBroken = func() { cancels++; cancel() }
		frame := strings.Repeat("x", 32<<10)
		for i := 0; i < 4096 && ctx.Err() == nil; i++ { // 128 MiB: more than any socket buffer holds
			out.data(map[string]string{"t": frame})
		}
		out.comment("after") // dropped, must not wait for another timeout
		done <- result{out.broken, cancels, time.Since(started)}
	})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler(&statusRecorder{ResponseWriter: w}, r)
	}))
	defer ts.Close()

	c, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.(*net.TCPConn).SetReadBuffer(1024)
	_, _ = c.Write([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))

	select {
	case res := <-done:
		if !res.broken || res.cancels != 1 {
			t.Fatalf("broken=%v onBroken calls=%d, want true and 1", res.broken, res.cancels)
		}
		if res.elapsed > 5*time.Second {
			t.Fatalf("handler took %s to give up on a stalled client", res.elapsed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("handler still blocked writing to a client that stopped reading")
	}
}

// Writes to a writer without deadline support (a recorder) still work.
func TestSSEWriterWithoutDeadlineSupport(t *testing.T) {
	rec := httptest.NewRecorder()
	out := newSSEWriter(rec)
	out.data(map[string]string{"a": "b"})
	out.done()
	if out.broken || !out.emitted {
		t.Fatalf("broken=%v emitted=%v", out.broken, out.emitted)
	}
	if body := rec.Body.String(); !strings.Contains(body, `data: {"a":"b"}`) || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("body = %q", body)
	}
}

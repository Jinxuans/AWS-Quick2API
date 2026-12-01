package quick

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
)

// The mock gateway writes to one connection from several goroutines at once
// (the stream of a reply, the answer to a stop, the reply to an edit), and a
// websocket allows only one writer at a time: a second one panics. The helpers
// that write test frames must therefore serialize per connection themselves,
// instead of every caller remembering to take its own lock.
func TestEmitFramesFromManyGoroutinesDoNotRace(t *testing.T) {
	upgrader := websocket.Upgrader{}
	accepted := make(chan *websocket.Conn, 1)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		accepted <- ws
		<-release
		_ = ws.Close()
	}))
	defer srv.Close()
	defer close(release)

	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	go func() {
		for {
			if _, _, err := client.ReadMessage(); err != nil {
				return
			}
		}
	}()
	server := <-accepted

	var wg sync.WaitGroup
	var failures atomic.Int32
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if recover() != nil {
					failures.Add(1)
				}
			}()
			for i := range 300 {
				var err error
				if (g+i)%2 == 0 {
					err = emitInnerFrame(server, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "x"}})
				} else {
					err = emitRawInnerFrame(server, `{"type":"text_delta","payload":{"delta":"y"}}`)
				}
				if err != nil {
					failures.Add(1)
					return
				}
			}
		}()
	}
	wg.Wait()
	if n := failures.Load(); n != 0 {
		t.Fatalf("%d writers panicked or failed: frames written from several goroutines to one connection must be serialized by the helpers", n)
	}
}

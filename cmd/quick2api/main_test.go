package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
	"quick2api/internal/config"
	"quick2api/internal/quick"
	"quick2api/internal/seamless"
	"quick2api/internal/server"
)

// A second signal during the drain exits at once instead of waiting out the
// grace. The exit hook is injectable so the test can observe it.
func TestSecondSignalExitsImmediately(t *testing.T) {
	exited := make(chan int, 1)
	exitProcess = func(code int) { exited <- code }
	t.Cleanup(func() { exitProcess = os.Exit })

	sigCh := make(chan os.Signal, 1)
	watchSecondSignal(sigCh)
	sigCh <- syscall.SIGTERM
	select {
	case code := <-exited:
		if code != 1 {
			t.Fatalf("exit code = %d, want 1", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the second signal did not end the process")
	}
}

// drainObserver reports the moment the server stops admitting new work, so the
// test knows the drain began without racing its goroutine.
type drainObserver struct {
	*server.Server
	began chan struct{}
}

func (o drainObserver) BeginShutdown() {
	o.Server.BeginShutdown()
	close(o.began)
}

// quickStreamStub answers the frames one chat turn needs from Quick: the
// account's user-info lookup, the outpost registration, and the reply itself,
// which waits until the test lets it go.
type quickStreamStub struct {
	srv     *httptest.Server
	started chan struct{}
	gate    chan struct{}
}

func newQuickStreamStub(t *testing.T) *quickStreamStub {
	t.Helper()
	stub := &quickStreamStub{started: make(chan struct{}), gate: make(chan struct{})}
	upgrader := websocket.Upgrader{}
	mux := http.NewServeMux()
	mux.HandleFunc("/streaming/quickwork-chat-bidirectional-stream", func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			frame, err := readQuickFrame(ws)
			if err != nil {
				return
			}
			kind, _ := frame["type"].(string)
			payload, _ := frame["payload"].(map[string]any)
			switch kind {
			case "session_connect":
				if payload["session_id"] == nil {
					writeQuickFrame(ws, "connected", map[string]any{})
				}
			case "user_message":
				if payload["preload_skills"] != nil {
					writeQuickFrame(ws, "aqe_preload_complete", map[string]any{"skill_name": "quick2api", "success": true})
				}
				select {
				case <-stub.started:
				default:
					close(stub.started)
				}
				<-stub.gate
				writeQuickFrame(ws, "text_delta", map[string]any{"delta": "ok"})
				writeQuickFrame(ws, "turn_usage", map[string]any{"input_tokens": 5, "output_tokens": 1})
				writeQuickFrame(ws, "message_complete", map[string]any{"text": "ok"})
			}
		}
	})
	mux.HandleFunc("/integration/quick-work/user-info", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"userArn": "arn:aws:sso:::instance/test"})
	})
	mux.HandleFunc("/integration/quick-work/qbs-event", func(w http.ResponseWriter, r *http.Request) {
		var envelope struct {
			EventType string `json:"eventType"`
		}
		_ = json.NewDecoder(r.Body).Decode(&envelope)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"eventResponse": map[string]any{
				envelope.EventType + "Response": map[string]any{"status": 200, "body": "{}"},
			},
		})
	})
	stub.srv = httptest.NewServer(mux)
	t.Cleanup(stub.srv.Close)
	return stub
}

// readQuickFrame decodes one AIDP frame the gateway sent.
func readQuickFrame(ws *websocket.Conn) (map[string]any, error) {
	_, data, err := ws.ReadMessage()
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Payload struct {
			Payload string `json:"payload"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, err
	}
	decoded, err := base64.StdEncoding.DecodeString(envelope.Payload.Payload)
	if err != nil {
		return nil, err
	}
	var frame map[string]any
	if err := json.Unmarshal(decoded, &frame); err != nil {
		return nil, err
	}
	return frame, nil
}

// writeQuickFrame sends one event the way Quick frames a streamed reply.
func writeQuickFrame(ws *websocket.Conn, kind string, payload map[string]any) {
	inner, err := json.Marshal(map[string]any{"type": kind, "payload": payload})
	if err != nil {
		return
	}
	outer, _ := json.Marshal(map[string]string{"payload": base64.StdEncoding.EncodeToString(inner)})
	_ = ws.WriteMessage(websocket.BinaryMessage, quick.EncodeEventStreamMessage(map[string]string{
		":message-type": "event",
		":event-type":   "rawOutputEvent",
	}, outer))
}

// REVIEW: main's signal path never began the shutdown, so a request arriving on
// a kept-alive connection during the grace was served and then killed when the
// grace ended. Driving drainOnSignal itself: the new request gets the
// documented 503 server_restarting with Retry-After, and the stream admitted
// before the drain still finishes.
func TestDrainOnSignalRefusesKeptAliveRequestsAndFinishesStreams(t *testing.T) {
	stub := newQuickStreamStub(t)
	dir := t.TempDir()
	account := `{"id":"a1","tenant_url":"` + stub.srv.URL + `","access_token":"at","access_token_expiry":2000000000}`
	if err := os.WriteFile(filepath.Join(dir, "01.json"), []byte(account), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := quick.NewManager(store, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	cfg := config.Default()
	cfg.APIKeys = []string{"sk-test"}
	cfg.AccountsDir = dir
	handler := server.New(cfg, store, manager)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := &http.Server{Handler: handler}
	go func() { _ = served.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = served.Shutdown(ctx)
	})
	addr := ln.Addr().String()
	apiURL := "http://" + addr

	// One client streams the admitted reply; another keeps a socket idle so
	// the drain-time request has a connection to arrive on.
	streaming := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1}}
	keptAlive := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1}}
	probe, err := keptAlive.Get(apiURL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, probe.Body)
	probe.Body.Close()

	type result struct {
		status int
		body   string
		err    error
	}
	admitted := make(chan result, 1)
	go func() {
		body := `{"model":"quick-fast","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		req, err := http.NewRequest(http.MethodPost, apiURL+"/v1/chat/completions", strings.NewReader(body))
		if err != nil {
			admitted <- result{err: err}
			return
		}
		req.Header.Set("Authorization", "Bearer sk-test")
		req.Header.Set("Content-Type", "application/json")
		resp, err := streaming.Do(req)
		if err != nil {
			admitted <- result{err: err}
			return
		}
		defer resp.Body.Close()
		read, _ := io.ReadAll(resp.Body)
		admitted <- result{status: resp.StatusCode, body: string(read)}
	}()
	select {
	case <-stub.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the streaming turn never reached Quick")
	}

	observer := drainObserver{Server: handler, began: make(chan struct{})}
	drained := make(chan struct{})
	go func() {
		drainOnSignal(observer, []net.Listener{ln}, 10*time.Second)
		close(drained)
	}()
	<-observer.began

	// The listeners are closed now, so the only way a request can reach the
	// server is the socket kept alive above.
	for deadline := time.Now().Add(5 * time.Second); ; {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err != nil {
			break
		}
		_ = conn.Close()
		if time.Now().After(deadline) {
			t.Fatal("the drain never closed the listeners")
		}
		time.Sleep(5 * time.Millisecond)
	}
	body := `{"model":"quick-fast","messages":[{"role":"user","content":"new during drain"}]}`
	req, err := http.NewRequest(http.MethodPost, apiURL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer sk-test")
	req.Header.Set("Content-Type", "application/json")
	resp, err := keptAlive.Do(req)
	if err != nil {
		t.Fatalf("the drain dropped the kept-alive connection instead of answering 503: %v", err)
	}
	read, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(read), "server_restarting") {
		t.Fatalf("a request sent during the signal drain got %d %s, want 503 server_restarting", resp.StatusCode, read)
	}
	if got := resp.Header.Get("Retry-After"); got == "" {
		t.Fatal("the draining 503 carries no Retry-After")
	}

	close(stub.gate)
	select {
	case got := <-admitted:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.status != http.StatusOK || !strings.Contains(got.body, "[DONE]") {
			t.Fatalf("the admitted stream did not finish during the drain: %d %s", got.status, got.body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the admitted stream did not finish during the drain")
	}
	select {
	case <-drained:
	case <-time.After(10 * time.Second):
		t.Fatal("the drain did not return after the admitted stream finished")
	}
}

// tailOwnerStub takes the tails of the kinds it lists and records every call.
type tailOwnerStub struct {
	kinds map[string]bool
	calls *[]string
	name  string
}

func (o tailOwnerStub) AdoptTail(kind string, _ json.RawMessage) (bool, error) {
	*o.calls = append(*o.calls, o.name+":"+kind)
	return o.kinds[kind], nil
}

// Each tail goes to the first owner that knows its kind, tails in arrival
// order; a kind nobody knows (a newer version's) is reported once and skipped,
// and the tails after it still apply.
func TestTailDispatcherRoutesInOrderAndReportsUnknownKindsOnce(t *testing.T) {
	var calls []string
	d := &tailDispatcher{owners: []tailOwner{
		tailOwnerStub{name: "quick", kinds: map[string]bool{"quick.held": true, "quick.release": true}, calls: &calls},
		tailOwnerStub{name: "server", kinds: map[string]bool{"server.request": true}, calls: &calls},
	}}
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	for _, kind := range []string{"quick.held", "server.request", "future.thing", "quick.release", "future.thing"} {
		d.apply(seamless.Tail{Kind: kind, Raw: json.RawMessage(`{}`)})
	}
	want := "quick:quick.held,quick:server.request,server:server.request," +
		"quick:future.thing,server:future.thing,quick:quick.release,quick:future.thing,server:future.thing"
	if got := strings.Join(calls, ","); got != want {
		t.Fatalf("dispatch order:\n got %s\nwant %s", got, want)
	}
	if n := strings.Count(logged.String(), `unknown kind "future.thing"`); n != 1 {
		t.Fatalf("the unknown kind was reported %d times, want once:\n%s", n, logged.String())
	}
}

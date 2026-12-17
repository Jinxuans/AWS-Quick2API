//go:build !windows

package seamless

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"syscall"
	"time"
)

// Worker is the gateway's side of the control connection to its master.
type Worker struct {
	initErr   error
	conn      net.Conn
	listeners map[string]net.Listener

	mu    sync.Mutex
	taken bool
	pre   []Tail // tails relayed before TAKE
	tails *tailQueue

	takeCh    chan struct{} // closed on TAKE
	handoffCh chan struct{} // closed on HANDOFF
	handoffOn sync.Once
	dead      chan struct{} // closed when the control connection ends

	upgradeMu sync.Mutex // one RequestUpgrade at a time
	upgrade   chan error // reply slot of the RequestUpgrade in flight
	// onUpgradeFailed is told why a handoff this worker asked for never took
	// place. Guarded by mu.
	onUpgradeFailed func(reason string)

	closeOnce sync.Once
	closed    bool
	closeErr  error
}

var (
	inheritOnce   sync.Once
	inheritWorker *Worker
)

// Inherited reports whether this process was started by a master, and returns
// its control connection. The environment variables that say so are removed,
// so programs this process starts do not mistake themselves for workers.
func Inherited() (*Worker, bool) {
	inheritOnce.Do(func() {
		if os.Getenv(envWorker) != "1" {
			return
		}
		raw := os.Getenv(envWorkerFDs)
		_ = os.Unsetenv(envWorker)
		_ = os.Unsetenv(envWorkerFDs)
		w := &Worker{
			listeners: map[string]net.Listener{},
			tails:     newTailQueue(),
			takeCh:    make(chan struct{}),
			handoffCh: make(chan struct{}),
			dead:      make(chan struct{}),
		}
		inheritWorker = w
		if err := w.attach(raw); err != nil {
			// A worker that cannot reach its master must not run on its own:
			// every step reports this error and the caller exits.
			w.initErr = fmt.Errorf("seamless: %w", err)
			w.tails.close()
			close(w.dead)
			return
		}
		go w.readLoop()
	})
	return inheritWorker, inheritWorker != nil
}

// attach wraps the inherited descriptors and closes the originals, so none of
// them stays open (and inheritable) next to the duplicates net made.
func (w *Worker) attach(raw string) error {
	var fds workerFDs
	if err := json.Unmarshal([]byte(raw), &fds); err != nil {
		return fmt.Errorf("parse %s: %w", envWorkerFDs, err)
	}
	f := os.NewFile(uintptr(fds.Control), "seamless-control")
	conn, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		return fmt.Errorf("control socket: %w", err)
	}
	w.conn = conn
	for addr, fd := range fds.Listeners {
		lf := os.NewFile(uintptr(fd), "listener "+addr)
		ln, err := net.FileListener(lf)
		_ = lf.Close()
		if err != nil {
			return fmt.Errorf("listener %s: %w", addr, err)
		}
		w.listeners[addr] = ln
	}
	return nil
}

// Listener returns the inherited listener for a listen_addrs entry.
func (w *Worker) Listener(addr string) (net.Listener, bool) {
	l, ok := w.listeners[addr]
	return l, ok
}

func (w *Worker) send(m message) error {
	if w.initErr != nil {
		return w.initErr
	}
	return writeMessage(w.conn, m)
}

// Ready tells the master that configuration is loaded and nothing shared (data
// directory lock, state files) has been touched.
func (w *Worker) Ready() error { return w.send(message{Type: msgReady}) }

// WaitTake blocks until the master says the predecessor has let go, and
// returns the tails it relayed before that, in order.
func (w *Worker) WaitTake(ctx context.Context) ([]Tail, error) {
	if w.initErr != nil {
		return nil, w.initErr
	}
	select {
	case <-w.takeCh:
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.pre, nil
	case <-w.dead:
		return nil, errors.New("seamless: control connection to the master closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Serving tells the master that this worker is accepting.
func (w *Worker) Serving() error { return w.send(message{Type: msgServing}) }

// Handoff is closed when the master asks this worker to hand over.
func (w *Worker) Handoff() <-chan struct{} { return w.handoffCh }

// Send passes a tail to the successor. It is safe for concurrent use.
func (w *Worker) Send(kind string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return w.send(message{Type: msgTail, Kind: kind, Raw: raw})
}

// Released tells the master that the data directory is released and every tail
// that had to precede the successor's start has been sent.
func (w *Worker) Released() error { return w.send(message{Type: msgReleased}) }

// Tails delivers what the predecessor sends after TAKE, and is closed once the
// predecessor has exited. Reading it slowly never delays the control
// connection: tails queue up inside.
func (w *Worker) Tails() <-chan Tail { return w.tails.out }

// RequestUpgrade asks the master to start a handoff to the executable on disk.
// It returns once the master has started it, or why it did not.
func (w *Worker) RequestUpgrade() error {
	if w.initErr != nil {
		return w.initErr
	}
	w.upgradeMu.Lock()
	defer w.upgradeMu.Unlock()
	reply := make(chan error, 1)
	w.mu.Lock()
	w.upgrade = reply
	w.mu.Unlock()
	if err := w.send(message{Type: msgUpgrade}); err != nil {
		return err
	}
	select {
	case err := <-reply:
		return err
	case <-w.dead:
		return errors.New("seamless: control connection to the master closed")
	case <-time.After(30 * time.Second):
		return errors.New("seamless: the master did not answer the upgrade request")
	}
}

// OnUpgradeFailed registers fn to run when the master reports that the
// successor an upgrade started could not take over, so this worker, which
// keeps serving, can stop reporting an update in progress. fn runs on the
// control connection's reader and must not block.
func (w *Worker) OnUpgradeFailed(fn func(reason string)) {
	if w.initErr != nil {
		return
	}
	w.mu.Lock()
	w.onUpgradeFailed = fn
	w.mu.Unlock()
}

// Close ends the control connection. It does not close the listeners: the
// server owns them.
func (w *Worker) Close() error {
	if w.initErr != nil {
		return nil
	}
	w.closeOnce.Do(func() {
		w.mu.Lock()
		w.closed = true
		w.mu.Unlock()
		_ = writeMessage(w.conn, message{Type: msgBye})
		w.closeErr = w.conn.Close()
	})
	return w.closeErr
}

func (w *Worker) readLoop() {
	r := newLineReader(w.conn)
	for {
		line, err := r.next()
		if err != nil {
			break
		}
		w.dispatch(parseMessage(line))
	}
	w.mu.Lock()
	closed := w.closed
	w.mu.Unlock()
	w.tails.close()
	close(w.dead)
	if !closed {
		// Without its master nobody would ever tell this worker to stop, and it
		// would keep the ports and the data directory.
		fmt.Fprintln(os.Stderr, "[seamless] lost the master; terminating")
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
	}
}

func (w *Worker) dispatch(m message) {
	switch m.Type {
	case msgHandoff:
		w.handoffOn.Do(func() { close(w.handoffCh) })
	case msgTail:
		t := Tail{Kind: m.Kind, Raw: m.Raw}
		w.mu.Lock()
		if w.taken {
			w.tails.push(t)
		} else {
			w.pre = append(w.pre, t)
		}
		w.mu.Unlock()
	case msgTake:
		w.mu.Lock()
		if !w.taken {
			w.taken = true
			close(w.takeCh)
		}
		w.mu.Unlock()
	case msgTailsEnd:
		w.tails.close()
	case msgUpgradeFailed:
		w.mu.Lock()
		fn := w.onUpgradeFailed
		w.mu.Unlock()
		if fn != nil {
			fn(m.Err)
		}
	case msgUpgradeOK, msgUpgradeErr:
		w.mu.Lock()
		reply := w.upgrade
		w.upgrade = nil
		w.mu.Unlock()
		if reply == nil {
			return
		}
		if m.Type == msgUpgradeErr {
			reply <- errors.New(m.Err)
		} else {
			reply <- nil
		}
	}
}

// tailQueue is an unbounded FIFO in front of a channel: push never blocks, so
// the control reader keeps seeing messages while a consumer is busy.
type tailQueue struct {
	mu     sync.Mutex
	items  []Tail
	closed bool
	wake   chan struct{}
	out    chan Tail
}

func newTailQueue() *tailQueue {
	q := &tailQueue{wake: make(chan struct{}, 1), out: make(chan Tail)}
	go q.pump()
	return q
}

func (q *tailQueue) push(t Tail) {
	q.mu.Lock()
	if !q.closed {
		q.items = append(q.items, t)
	}
	q.mu.Unlock()
	q.signal()
}

// close ends the stream after the queued tails have been delivered.
func (q *tailQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.signal()
}

func (q *tailQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *tailQueue) pump() {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			t := q.items[0]
			q.items[0] = Tail{}
			q.items = q.items[1:]
			q.mu.Unlock()
			q.out <- t
			continue
		}
		closed := q.closed
		q.mu.Unlock()
		if closed {
			close(q.out)
			return
		}
		<-q.wake
	}
}

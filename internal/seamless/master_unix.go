//go:build !windows

package seamless

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"sync/atomic"
	"syscall"
	"time"

	"quick2api/internal/update"
)

// readyTimeout is how long a new worker may take to load its configuration
// and say READY. A variable so tests do not wait a minute.
var readyTimeout = 60 * time.Second

// releaseTimeout is how long the serving worker may take from HANDOFF to
// RELEASED (flushing state, releasing the data directory: seconds normally),
// and servingTimeout how long the new worker may take from TAKE to SERVING.
// Variables so tests do not wait minutes.
var (
	releaseTimeout = 2 * time.Minute
	servingTimeout = 2 * time.Minute
)

const (
	// maxRespawns bounds the replacement workers started for one handoff after
	// the old worker has already let go: nobody serves until one of them does.
	maxRespawns = 3
	// writeTimeout bounds a write to a worker's control connection; workers
	// read it from a goroutine that never blocks, so only a frozen process
	// reaches it.
	writeTimeout = 30 * time.Second
	// readerGrace is how long a worker's exit waits for its control messages
	// to be read, so none is processed after the exit that follows them.
	readerGrace = 2 * time.Second
)

// Supported reports whether this platform can run a master.
func Supported() bool { return true }

type workerState int

const (
	wStarting workerState = iota
	wReady
	wTaking // TAKE sent, not yet serving
	wServing
)

type proc struct {
	pid     int
	p       *os.Process
	conn    net.Conn
	rd      *lineReader
	state   workerState
	exited  bool
	eof     chan struct{} // closed when the control connection ends
	pausing atomic.Bool   // the reader stops at its next timeout instead of reporting EOF
}

type eventKind int

const (
	evMsg eventKind = iota
	evEOF
	evExit
	evPaused
	evReadyTimeout
	evReleaseTimeout
	evServingTimeout
)

type event struct {
	kind eventKind
	w    *proc
	msg  message
	code int
	h    *handoff
}

// handoff is one switch from the serving worker (old) to a new one (next). It
// lives until next reports SERVING.
type handoff struct {
	old, next *proc
	// timer bounds next's current step (READY, then SERVING after TAKE);
	// relTimer bounds old's HANDOFF -> RELEASED. They are independent: a
	// replacement for a failed next restarts the first, never the second.
	timer, relTimer *time.Timer

	handoffSent bool // old was asked to hand over
	released    bool // old let go (or died): its data directory is free
	oldGone     bool
	nextReady   bool
	takeSent    bool
	endSent     bool

	// Every tail old sent, so a replacement for a failed next can be given the
	// same history. tails[:pre] precede RELEASED and go before TAKE.
	tails []message
	pre   int
	sent  int // tails already relayed to next

	failures   int
	rolledBack bool
}

type master struct {
	cfg  MasterConfig
	logf func(format string, args ...any)

	lfds  map[string]int // master's own copy of each listener, close-on-exec
	order []string

	events chan event
	quit   chan struct{}
	alive  map[*proc]bool

	cur      *proc // the serving worker; until a handoff completes, still the old one
	draining *proc // the previous worker, finishing its streams
	h        *handoff

	curExited   bool
	curCode     int
	terminating bool
	failed      bool // gave up on a handoff: exit non-zero

	exeStat     os.FileInfo
	execPending *proc // paused for a re-exec
	noReexec    bool
}

// RunMaster binds the listeners, starts the first worker and supervises
// handoffs until the serving worker ends. It returns the process exit code.
func RunMaster(cfg MasterConfig) int {
	m := &master{
		cfg:    cfg,
		lfds:   map[string]int{},
		events: make(chan event, 64),
		quit:   make(chan struct{}),
		alive:  map[*proc]bool{},
	}
	logf := cfg.Logf
	if logf == nil {
		logf = log.Printf
	}
	m.logf = func(format string, args ...any) { logf("[seamless] "+format, args...) }
	if len(m.cfg.Args) == 0 {
		m.cfg.Args = []string{cfg.Exe}
	}
	defer close(m.quit)
	defer m.closeListeners()
	m.exeStat, _ = os.Stat(cfg.Exe)

	resumed, err := m.restore()
	if err != nil {
		m.logf("cannot resume after re-exec: %v", err)
		return 1
	}
	if !resumed {
		if err := m.bind(); err != nil {
			m.logf("%v", err)
			return 1
		}
		w, err := m.spawn()
		if err != nil {
			m.logf("cannot start the worker: %v", err)
			return 1
		}
		m.cur = w
		m.logf("master started, worker %d", w.pid)
	}

	sigs := make(chan os.Signal, 16)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGUSR2)
	defer signal.Stop(sigs)
	return m.loop(sigs)
}

func (m *master) loop(sigs <-chan os.Signal) int {
	for {
		select {
		case s := <-sigs:
			m.onSignal(s)
		case ev := <-m.events:
			m.onEvent(ev)
		}
		if code, done := m.finished(); done {
			return code
		}
	}
}

// finished says whether nothing is left to supervise. Outside a shutdown that
// is when the serving worker has ended and the one draining after it too.
func (m *master) finished() (int, bool) {
	if m.terminating {
		if len(m.alive) > 0 {
			return 0, false
		}
		if m.failed || !m.curExited {
			return 1, true
		}
		return m.curCode, true
	}
	if m.curExited && m.draining == nil && m.h == nil {
		return m.curCode, true
	}
	return 0, false
}

func (m *master) bind() error {
	for _, addr := range m.cfg.ListenAddrs {
		if _, dup := m.lfds[addr]; dup {
			continue
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("listen %s: %w", addr, err)
		}
		// The master keeps a descriptor of its own and drops the listener
		// object; closing the listener leaves the socket open.
		fd, err := dupConnFD(ln.(*net.TCPListener), true)
		_ = ln.Close()
		if err != nil {
			return fmt.Errorf("listen %s: %w", addr, err)
		}
		m.lfds[addr] = fd
		m.order = append(m.order, addr)
	}
	return nil
}

func (m *master) closeListeners() {
	for _, fd := range m.lfds {
		_ = syscall.Close(fd)
	}
}

// restore takes over what the master before a re-exec left behind.
func (m *master) restore() (bool, error) {
	raw := os.Getenv(envResume)
	if raw == "" {
		return false, nil
	}
	_ = os.Unsetenv(envResume)
	var st resumeState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return false, fmt.Errorf("parse %s: %w", envResume, err)
	}
	for addr, fd := range st.Listeners {
		syscall.CloseOnExec(fd)
		m.lfds[addr] = fd
		m.order = append(m.order, addr)
	}
	sort.Strings(m.order)
	f := os.NewFile(uintptr(st.Control), "seamless-control")
	conn, err := net.FileConn(f)
	_ = f.Close()
	if err != nil {
		return false, fmt.Errorf("control socket: %w", err)
	}
	p, err := os.FindProcess(st.PID)
	if err != nil {
		_ = conn.Close()
		return false, err
	}
	w := &proc{pid: st.PID, p: p, conn: conn, rd: newLineReader(conn), state: wServing, eof: make(chan struct{})}
	m.cur = w
	m.start(w)
	m.logf("master re-executed, still supervising worker %d", w.pid)
	if !sameAddrs(m.cfg.ListenAddrs, m.order) {
		m.logf("listen_addrs differ from the sockets inherited (%v); a changed listen_addrs needs a full restart", m.order)
	}
	return true, nil
}

func sameAddrs(want, have []string) bool {
	a := append([]string(nil), want...)
	b := append([]string(nil), have...)
	sort.Strings(a)
	sort.Strings(b)
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// spawn starts a worker on the master's listeners.
func (m *master) spawn() (*proc, error) {
	conn, child, err := newSocketpair()
	if err != nil {
		return nil, err
	}
	files := []*os.File{child}
	closeFiles := func() {
		for _, f := range files {
			_ = f.Close()
		}
	}
	fds := workerFDs{Control: 3, Listeners: map[string]int{}}
	for i, addr := range m.order {
		nfd, err := dupFD(m.lfds[addr], true)
		if err != nil {
			closeFiles()
			_ = conn.Close()
			return nil, err
		}
		files = append(files, os.NewFile(uintptr(nfd), "listener "+addr))
		fds.Listeners[addr] = 3 + 1 + i
	}
	js, _ := json.Marshal(fds)
	cmd := &exec.Cmd{
		Path:       m.cfg.Exe,
		Args:       m.cfg.Args,
		Env:        append(withoutSeamlessEnv(os.Environ()), envWorker+"=1", envWorkerFDs+"="+string(js)),
		Stdout:     os.Stdout,
		Stderr:     os.Stderr,
		ExtraFiles: files,
		// Own process group: a terminal's Ctrl-C reaches the master only, which
		// forwards it once, rather than hitting every worker twice.
		SysProcAttr: &syscall.SysProcAttr{Setpgid: true},
	}
	err = cmd.Start()
	closeFiles()
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	w := &proc{pid: cmd.Process.Pid, p: cmd.Process, conn: conn, rd: newLineReader(conn), eof: make(chan struct{})}
	m.start(w)
	return w, nil
}

func (m *master) start(w *proc) {
	m.alive[w] = true
	go m.readLoop(w)
	go m.waitLoop(w)
}

func (m *master) post(ev event) {
	select {
	case m.events <- ev:
	case <-m.quit:
	}
}

func (m *master) readLoop(w *proc) {
	for {
		line, err := w.rd.next()
		if err != nil {
			var ne net.Error
			if w.pausing.Load() && errors.As(err, &ne) && ne.Timeout() {
				m.post(event{kind: evPaused, w: w})
				return
			}
			close(w.eof)
			m.post(event{kind: evEOF, w: w})
			return
		}
		m.post(event{kind: evMsg, w: w, msg: parseMessage(line)})
	}
}

func (m *master) waitLoop(w *proc) {
	ps, _ := w.p.Wait()
	select {
	case <-w.eof:
	case <-time.After(readerGrace):
	case <-m.quit:
		return
	}
	m.post(event{kind: evExit, w: w, code: exitCode(ps)})
}

func exitCode(ps *os.ProcessState) int {
	if ps == nil {
		return 1
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ps.ExitCode()
}

func (m *master) send(w *proc, msg message) error {
	_ = w.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
	err := writeMessage(w.conn, msg)
	if err != nil {
		m.logf("write to worker %d: %v", w.pid, err)
	}
	return err
}

func (m *master) onSignal(s os.Signal) {
	sig, ok := s.(syscall.Signal)
	if !ok {
		return
	}
	switch sig {
	case syscall.SIGUSR2:
		if err := m.startHandoff(); err != nil {
			m.logf("SIGUSR2: no handoff: %v", err)
		}
	case syscall.SIGTERM, syscall.SIGINT:
		m.terminating = true
		m.abortHandoff()
		m.forward(sig)
	default:
		m.forward(sig)
	}
}

func (m *master) forward(sig syscall.Signal) {
	for w := range m.alive {
		_ = w.p.Signal(sig)
	}
}

func (m *master) abortHandoff() {
	if m.h != nil {
		if m.h.timer != nil {
			m.h.timer.Stop()
		}
		if m.h.relTimer != nil {
			m.h.relTimer.Stop()
		}
	}
	m.h = nil
}

func (m *master) onEvent(ev event) {
	switch ev.kind {
	case evMsg:
		m.onMessage(ev.w, ev.msg)
	case evEOF:
		if !ev.w.exited {
			m.logf("worker %d closed its control connection", ev.w.pid)
		}
	case evPaused:
		m.onPaused(ev.w)
	case evExit:
		m.onExit(ev.w, ev.code)
	case evReadyTimeout:
		if m.h == ev.h && ev.h.next == ev.w && !ev.h.nextReady {
			m.failNext(fmt.Sprintf("no READY within %s", readyTimeout))
		}
	case evReleaseTimeout:
		if m.h == ev.h && ev.h.old == ev.w && !ev.h.released && !ev.h.oldGone {
			// Wedged: its exit is reported like any other and takes the
			// "old exits mid-handoff" path.
			m.logf("worker %d did not release within %s; killing it", ev.w.pid, releaseTimeout)
			_ = ev.w.p.Kill()
		}
	case evServingTimeout:
		if m.h == ev.h && ev.h.next == ev.w && ev.h.takeSent && ev.w.state == wTaking {
			m.failNext(fmt.Sprintf("no SERVING within %s of TAKE", servingTimeout))
		}
	}
}

func (m *master) onMessage(w *proc, msg message) {
	if msg.V != protocolVersion {
		m.logf("worker %d speaks protocol %d, this master %d; killing it", w.pid, msg.V, protocolVersion)
		_ = w.p.Kill()
		return
	}
	switch msg.Type {
	case msgReady:
		m.onReady(w)
	case msgServing:
		m.onServing(w)
	case msgTail:
		m.onTail(w, msg)
	case msgReleased:
		m.onReleased(w)
	case msgUpgrade:
		m.onUpgrade(w)
	case msgBye:
	default:
		m.logf("worker %d sent an unknown message %q %s", w.pid, msg.Type, msg.Err)
	}
}

func (m *master) onReady(w *proc) {
	switch {
	case m.h != nil && w == m.h.next:
		m.nextReady()
	case m.h == nil && w == m.cur && w.state == wStarting:
		// The first worker has no predecessor: nothing to wait for.
		w.state = wTaking
		if m.send(w, message{Type: msgTake}) == nil {
			_ = m.send(w, message{Type: msgTailsEnd})
		}
	default:
		m.logf("worker %d sent READY out of turn", w.pid)
	}
}

func (m *master) nextReady() {
	h := m.h
	if h.timer != nil {
		h.timer.Stop()
	}
	h.nextReady = true
	h.next.state = wReady
	if !h.handoffSent && !h.oldGone {
		h.handoffSent = true
		if err := m.send(h.old, message{Type: msgHandoff}); err != nil {
			m.logf("handoff stopped: the serving worker %d cannot be reached; it keeps what it has", h.old.pid)
			m.abortHandoff()
			_ = h.next.p.Kill()
			return
		}
		old := h.old
		h.relTimer = time.AfterFunc(releaseTimeout, func() {
			m.post(event{kind: evReleaseTimeout, w: old, h: h})
		})
		m.logf("worker %d is ready; worker %d is handing over", h.next.pid, h.old.pid)
	}
	if h.oldGone {
		m.markReleased()
	}
	m.pump()
}

func (m *master) markReleased() {
	h := m.h
	if !h.released {
		h.released = true
		h.pre = len(h.tails)
	}
	if h.relTimer != nil {
		h.relTimer.Stop()
	}
}

func (m *master) onReleased(w *proc) {
	if m.h == nil || w != m.h.old || !m.h.handoffSent {
		m.logf("worker %d sent RELEASED out of turn", w.pid)
		return
	}
	m.markReleased()
	m.pump()
}

func (m *master) onTail(w *proc, msg message) {
	switch {
	case m.h != nil && w == m.h.old:
		m.h.tails = append(m.h.tails, msg)
		m.pump()
	case m.h == nil && w == m.draining && m.cur != nil && !m.curExited:
		_ = m.send(m.cur, msg)
	default:
		m.logf("dropped tail %q from worker %d: no successor to take it", msg.Kind, w.pid)
	}
}

// pump relays to the new worker everything it may have by now: the tails that
// precede RELEASED, then TAKE, then the later ones, then the end of the
// stream once the old worker is gone.
func (m *master) pump() {
	h := m.h
	if h == nil || !h.nextReady || !h.released {
		return
	}
	n := h.next
	relay := func(upTo int) bool {
		for ; h.sent < upTo; h.sent++ {
			if m.send(n, h.tails[h.sent]) != nil {
				_ = n.p.Kill()
				return false
			}
		}
		return true
	}
	if !h.takeSent {
		if !relay(h.pre) {
			return
		}
		if m.send(n, message{Type: msgTake}) != nil {
			_ = n.p.Kill()
			return
		}
		h.takeSent = true
		n.state = wTaking
		h.timer = time.AfterFunc(servingTimeout, func() {
			m.post(event{kind: evServingTimeout, w: n, h: h})
		})
		m.logf("worker %d takes over from worker %d", n.pid, h.old.pid)
	}
	if !relay(len(h.tails)) {
		return
	}
	if h.oldGone && !h.endSent {
		if m.send(n, message{Type: msgTailsEnd}) != nil {
			_ = n.p.Kill()
			return
		}
		h.endSent = true
	}
}

func (m *master) onServing(w *proc) {
	switch {
	case m.h != nil && w == m.h.next && m.h.takeSent:
		h := m.h
		m.abortHandoff()
		w.state = wServing
		m.cur = w
		if h.oldGone {
			m.logf("worker %d is serving", w.pid)
		} else {
			m.draining = h.old
			m.logf("worker %d is serving; worker %d finishes its streams", w.pid, h.old.pid)
		}
		m.maybeReexec()
	case m.h == nil && w == m.cur && w.state == wTaking:
		w.state = wServing
		m.logf("worker %d is serving", w.pid)
	default:
		m.logf("worker %d sent SERVING out of turn", w.pid)
	}
}

func (m *master) onUpgrade(w *proc) {
	err := m.canHandoff()
	if err == nil && w != m.cur {
		err = errors.New("only the serving worker can ask for a handoff")
	}
	if err == nil {
		err = m.startHandoff()
	}
	reply := message{Type: msgUpgradeOK}
	if err != nil {
		reply = message{Type: msgUpgradeErr, Err: err.Error()}
		m.logf("upgrade request of worker %d refused: %v", w.pid, err)
	}
	_ = m.send(w, reply)
}

func (m *master) canHandoff() error {
	switch {
	case m.terminating:
		return errors.New("the gateway is shutting down")
	case m.h != nil || m.draining != nil:
		return errors.New("a handoff is already running")
	case m.cur == nil || m.curExited || m.cur.state != wServing:
		return errors.New("no worker is serving")
	}
	return nil
}

// startHandoff starts the new worker; the rest follows from its messages.
func (m *master) startHandoff() error {
	if err := m.canHandoff(); err != nil {
		return err
	}
	next, err := m.spawn()
	if err != nil {
		return fmt.Errorf("start the new worker: %w", err)
	}
	h := &handoff{old: m.cur, next: next}
	h.timer = m.readyTimer(h, next)
	m.h = h
	m.logf("handoff started: worker %d will replace worker %d", next.pid, h.old.pid)
	return nil
}

func (m *master) readyTimer(h *handoff, next *proc) *time.Timer {
	return time.AfterFunc(readyTimeout, func() {
		m.post(event{kind: evReadyTimeout, w: next, h: h})
	})
}

func (m *master) onExit(w *proc, code int) {
	w.exited = true
	delete(m.alive, w)
	_ = w.conn.Close()
	switch {
	case m.terminating:
		if w == m.cur {
			m.curExited, m.curCode = true, code
		}
		if w == m.draining {
			m.draining = nil
		}
	case m.h != nil && w == m.h.next:
		m.failNext(fmt.Sprintf("it exited with code %d", code))
	case m.h != nil && w == m.h.old:
		m.logf("worker %d exited with code %d during the handoff", w.pid, code)
		m.h.oldGone = true
		if m.h.handoffSent || m.h.nextReady {
			m.markReleased()
		}
		m.pump()
	case w == m.draining:
		m.draining = nil
		m.logf("worker %d finished (exit code %d)", w.pid, code)
		if m.cur != nil && !m.curExited {
			_ = m.send(m.cur, message{Type: msgTailsEnd})
		}
		m.maybeReexec()
	case w == m.cur:
		m.curExited, m.curCode = true, code
		m.logf("worker %d exited with code %d", w.pid, code)
	}
}

// failNext deals with a new worker that cannot make it. Until the old worker
// was told to hand over, the old one just carries on. After that nobody
// serves, so the master starts another worker, on the previous program if the
// failing one was an update and a copy of the previous program is kept.
func (m *master) failNext(reason string) {
	h := m.h
	if h.timer != nil {
		h.timer.Stop()
	}
	n := h.next
	if !n.exited {
		_ = n.p.Kill()
	}
	m.logf("new worker %d failed: %s", n.pid, reason)
	if !h.handoffSent && !h.oldGone {
		m.logf("the update did not start; worker %d keeps serving", h.old.pid)
		// An update replaced the program file before asking for this handoff.
		// Put the old one back, or the next start of the gateway runs the
		// program that just failed.
		if m.exeChanged() && m.rollBackExe() {
			reason += "; the previous program is back in place"
		}
		m.abortHandoff()
		// The worker that asked for the handoff cannot see why it never
		// happened: without this it would go on reporting an update in progress.
		_ = m.send(h.old, message{Type: msgUpgradeFailed, Err: reason})
		return
	}
	h.failures++
	if h.failures > maxRespawns {
		m.giveUp()
		return
	}
	if !h.rolledBack && m.exeChanged() {
		h.rolledBack = true
		m.rollBackExe()
	}
	next, err := m.spawn()
	if err != nil {
		m.logf("cannot start a replacement worker: %v", err)
		m.giveUp()
		return
	}
	h.next = next
	h.nextReady, h.takeSent, h.endSent, h.sent = false, false, false, 0
	h.timer = m.readyTimer(h, next)
	m.logf("replacement worker %d started", next.pid)
}

// rollBackExe puts the program an update kept as <name>.prev back in place and
// reports whether it did. Without a kept program there is nothing to restore.
func (m *master) rollBackExe() bool {
	if _, err := os.Stat(update.Previous(m.cfg.Exe)); err != nil {
		return false
	}
	if err := update.Rollback(m.cfg.Exe); err != nil {
		m.logf("rolling back to the previous program failed: %v", err)
		return false
	}
	m.logf("rolled back to the previous program")
	return true
}

// giveUp stops everything: no worker can take over, so a supervisor must
// restart the gateway.
func (m *master) giveUp() {
	m.logf("no worker could take over; shutting down")
	n := m.h.next
	m.terminating, m.failed = true, true
	m.abortHandoff()
	_ = n.p.Kill()
	m.forward(syscall.SIGTERM)
}

// exeChanged says whether the file at cfg.Exe is no longer the one this master
// was started from.
func (m *master) exeChanged() bool {
	if m.exeStat == nil {
		return false
	}
	now, err := os.Stat(m.cfg.Exe)
	if err != nil {
		return false
	}
	return !os.SameFile(m.exeStat, now) || now.Size() != m.exeStat.Size() || !now.ModTime().Equal(m.exeStat.ModTime())
}

func (m *master) canReexec() bool {
	return !m.terminating && !m.noReexec && m.execPending == nil && m.h == nil && m.draining == nil &&
		m.cur != nil && !m.curExited && m.cur.state == wServing && m.exeChanged()
}

// maybeReexec starts replacing the master's own program once the handoff is
// over, so master and worker run the same version afterwards. The master
// first stops reading the worker's control connection: what the worker sends
// from now on waits in the socket for the next master.
func (m *master) maybeReexec() {
	if !m.canReexec() {
		return
	}
	w := m.cur
	m.execPending = w
	w.pausing.Store(true)
	_ = w.conn.SetReadDeadline(time.Unix(1, 0))
}

func (m *master) onPaused(w *proc) {
	if m.execPending != w {
		return
	}
	m.execPending = nil
	// A message that arrived while pausing may have started a handoff, and a
	// half-read one would be lost by the exec: then carry on and try again
	// after the next handoff.
	if m.canReexec() && w.rd.pending() == 0 {
		if err := m.reexec(); err != nil {
			m.noReexec = true
			m.logf("cannot re-execute the master (it keeps running the old program): %v", err)
		}
	}
	w.pausing.Store(false)
	_ = w.conn.SetReadDeadline(time.Time{})
	go m.readLoop(w)
}

// reexec replaces this process with cfg.Exe. The listeners and the worker's
// control connection stay open across the exec and are handed over in the
// environment; the worker stays a child, so the new master can wait for it.
func (m *master) reexec() error {
	st := resumeState{Listeners: map[string]int{}, PID: m.cur.pid}
	var dups []int
	undo := func() {
		for _, fd := range dups {
			_ = syscall.Close(fd)
		}
	}
	for addr, fd := range m.lfds {
		nfd, err := dupFD(fd, false)
		if err != nil {
			undo()
			return err
		}
		dups = append(dups, nfd)
		st.Listeners[addr] = nfd
	}
	cfd, err := dupConnFD(m.cur.conn.(syscall.Conn), false)
	if err != nil {
		undo()
		return err
	}
	dups = append(dups, cfd)
	st.Control = cfd
	js, _ := json.Marshal(st)
	env := append(withoutSeamlessEnv(os.Environ()), envResume+"="+string(js))
	m.logf("handoff done; re-executing the master as %s", m.cfg.Exe)
	err = syscall.Exec(m.cfg.Exe, m.cfg.Args, env)
	undo()
	return err
}

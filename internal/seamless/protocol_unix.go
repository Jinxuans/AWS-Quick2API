//go:build !windows

package seamless

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"os"
	"strings"
	"syscall"
)

// protocolVersion is carried by every message. A master and a worker of
// different versions are both alive during an update, so the master refuses a
// worker whose version it does not know before it hands that worker anything.
const protocolVersion = 1

const (
	// envWorker marks a process as a worker; envWorkerFDs says where its
	// inherited sockets are. envResume carries a re-executed master's state.
	envWorker    = "QUICK2API_WORKER"
	envWorkerFDs = "QUICK2API_SEAMLESS_FDS"
	envResume    = "QUICK2API_SEAMLESS_RESUME"
)

const (
	msgReady         = "ready"          // worker -> master: config loaded, no data files touched
	msgHandoff       = "handoff"        // master -> worker: stop serving, release the data directory
	msgTail          = "tail"           // either direction: one Tail
	msgReleased      = "released"       // worker -> master: data directory released, pre-release tails sent
	msgTake          = "take"           // master -> worker: the predecessor has let go, acquire the data directory
	msgServing       = "serving"        // worker -> master: accepting
	msgTailsEnd      = "tails_end"      // master -> worker: the predecessor has exited
	msgUpgrade       = "upgrade"        // worker -> master: start a handoff
	msgUpgradeOK     = "upgrade_ok"     // master -> worker: the handoff started
	msgUpgradeErr    = "upgrade_err"    // master -> worker: it did not, see Err
	msgUpgradeFailed = "upgrade_failed" // master -> worker: the successor an upgrade started could not take over, see Err
	msgBye           = "bye"            // worker -> master: the worker closes the control connection on purpose
)

type message struct {
	V    int             `json:"v"`
	Type string          `json:"type"`
	Kind string          `json:"kind,omitempty"`
	Raw  json.RawMessage `json:"raw,omitempty"`
	Err  string          `json:"err,omitempty"`
}

// workerFDs is what a worker finds in envWorkerFDs: the descriptor numbers of
// its control socket and of each listener, keyed by the listen_addrs entry.
type workerFDs struct {
	Control   int            `json:"control"`
	Listeners map[string]int `json:"listeners"`
}

// resumeState is what a re-executed master finds in envResume.
type resumeState struct {
	Listeners map[string]int `json:"listeners"`
	PID       int            `json:"pid"`
	Control   int            `json:"control"`
}

func writeMessage(conn net.Conn, m message) error {
	m.V = protocolVersion
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	// One Write call per message: net.Conn writes are atomic with respect to
	// each other, so concurrent senders never interleave.
	_, err = conn.Write(append(b, '\n'))
	return err
}

// maxLine bounds one message; a tail carries a whole response-store entry.
const maxLine = 64 << 20

// lineReader splits a stream into lines and keeps its partial data across read
// errors, so a read deadline can interrupt it without losing bytes.
type lineReader struct {
	conn net.Conn
	buf  []byte
	off  int
	tmp  []byte
}

func newLineReader(c net.Conn) *lineReader {
	return &lineReader{conn: c, tmp: make([]byte, 64<<10)}
}

// next returns the next line without its newline, valid until the next call.
func (r *lineReader) next() ([]byte, error) {
	for {
		if i := bytes.IndexByte(r.buf[r.off:], '\n'); i >= 0 {
			line := r.buf[r.off : r.off+i]
			r.off += i + 1
			return line, nil
		}
		if len(r.buf)-r.off > maxLine {
			return nil, errors.New("control message too large")
		}
		if r.off > 0 {
			r.buf = r.buf[:copy(r.buf, r.buf[r.off:])]
			r.off = 0
		}
		n, err := r.conn.Read(r.tmp)
		r.buf = append(r.buf, r.tmp[:n]...)
		if err != nil && bytes.IndexByte(r.buf, '\n') < 0 {
			return nil, err
		}
	}
}

// pending is the number of bytes read but not yet returned as a line.
func (r *lineReader) pending() int { return len(r.buf) - r.off }

func parseMessage(line []byte) message {
	var m message
	if err := json.Unmarshal(line, &m); err != nil {
		return message{Type: "invalid", Err: err.Error()}
	}
	return m
}

// newSocketpair returns the master's end as a connection and the worker's end
// as a file to hand to exec.Cmd.ExtraFiles.
func newSocketpair() (net.Conn, *os.File, error) {
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, err
	}
	pf := os.NewFile(uintptr(fds[0]), "seamless-master")
	conn, err := net.FileConn(pf)
	_ = pf.Close()
	if err != nil {
		_ = syscall.Close(fds[1])
		return nil, nil, err
	}
	return conn, os.NewFile(uintptr(fds[1]), "seamless-worker"), nil
}

// dupFD duplicates fd; the copy survives exec unless cloexec is set. The
// copy shares the open file description, so O_NONBLOCK stays what it is.
func dupFD(fd int, cloexec bool) (int, error) {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	nfd, err := syscall.Dup(fd)
	if err != nil {
		return -1, err
	}
	if cloexec {
		syscall.CloseOnExec(nfd)
	}
	return nfd, nil
}

// dupConnFD duplicates a connection's or listener's descriptor without going
// through os.File.Fd, which would switch the shared description to blocking
// mode under a worker that is accepting on it.
func dupConnFD(c syscall.Conn, cloexec bool) (int, error) {
	rc, err := c.SyscallConn()
	if err != nil {
		return -1, err
	}
	nfd := -1
	var dupErr error
	if err := rc.Control(func(fd uintptr) { nfd, dupErr = dupFD(int(fd), cloexec) }); err != nil {
		return -1, err
	}
	return nfd, dupErr
}

// withoutSeamlessEnv is the environment minus the variables this package sets
// for its own processes, so a worker never inherits its parent's.
func withoutSeamlessEnv(env []string) []string {
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if strings.HasPrefix(kv, envWorker+"=") || strings.HasPrefix(kv, envWorkerFDs+"=") || strings.HasPrefix(kv, envResume+"=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

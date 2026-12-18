//go:build !windows

package seamless

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"quick2api/internal/update"
)

// The test binary plays three roles: the test itself, the master (started as a
// separate process, so signals and re-exec do not touch the test) and the
// workers the master starts. The environment selects the role.
func TestMain(m *testing.M) {
	switch {
	case os.Getenv(envWorker) == "1":
		os.Exit(fakeWorker())
	case os.Getenv("SEAMLESS_TEST_MASTER") != "":
		os.Exit(fakeMaster())
	}
	os.Exit(m.Run())
}

func fakeMaster() int {
	dir, exe, addr := os.Getenv("SEAMLESS_TEST_DIR"), os.Getenv("SEAMLESS_TEST_EXE"), os.Getenv("SEAMLESS_TEST_ADDR")
	if d, err := time.ParseDuration(os.Getenv("SEAMLESS_TEST_READY_TIMEOUT")); err == nil {
		readyTimeout = d
	}
	if d, err := time.ParseDuration(os.Getenv("SEAMLESS_TEST_RELEASE_TIMEOUT")); err == nil {
		releaseTimeout = d
	}
	if d, err := time.ParseDuration(os.Getenv("SEAMLESS_TEST_SERVING_TIMEOUT")); err == nil {
		servingTimeout = d
	}
	lf, err := os.OpenFile(filepath.Join(dir, "master.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return 99
	}
	return RunMaster(MasterConfig{
		Exe:         exe,
		Args:        []string{exe, "-fake"},
		ListenAddrs: []string{addr},
		Logf:        func(format string, args ...any) { fmt.Fprintf(lf, format+"\n", args...) },
	})
}

// fakeWorker numbers itself by start order (g1, g2, ...), logs what the
// seamless API tells it to <dir>/events.log, and serves a one-line protocol on
// the inherited listener: "pid", "upgrade" and "exit N". Its behaviour is
// picked by the file <dir>/mode-<n>.
func fakeWorker() int {
	dir, addr := os.Getenv("SEAMLESS_TEST_DIR"), os.Getenv("SEAMLESS_TEST_ADDR")
	gen := 1
	for {
		f, err := os.OpenFile(filepath.Join(dir, fmt.Sprintf("gen-%d", gen)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			f.Close()
			break
		}
		gen++
	}
	modeBytes, _ := os.ReadFile(filepath.Join(dir, fmt.Sprintf("mode-%d", gen)))
	mode := strings.TrimSpace(string(modeBytes))
	ev := func(format string, args ...any) {
		f, err := os.OpenFile(filepath.Join(dir, "events.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		fmt.Fprintf(f, "g%d %s\n", gen, fmt.Sprintf(format, args...))
	}

	w, ok := Inherited()
	if !ok {
		ev("not-inherited")
		return 2
	}
	ln, ok := w.Listener(addr)
	if !ok {
		ev("no-listener")
		return 2
	}
	ev("start")
	w.OnUpgradeFailed(func(reason string) { ev("upgrade-failed %s", reason) })
	switch mode {
	case "exit-before-ready":
		return 3
	case "hang-before-ready":
		select {}
	}
	if err := w.Ready(); err != nil {
		ev("ready-error %v", err)
		return 2
	}
	ev("ready")
	tails, err := w.WaitTake(context.Background())
	if err != nil {
		ev("take-error %v", err)
		return 2
	}
	parts := make([]string, len(tails))
	for i, t := range tails {
		parts[i] = t.Kind + " " + string(t.Raw)
	}
	ev("take [%s]", strings.Join(parts, ", "))
	if mode == "exit-after-take" {
		return 4
	}
	if mode == "hang-after-take" {
		select {}
	}
	if err := w.Serving(); err != nil {
		ev("serving-error %v", err)
		return 2
	}
	ev("serving")
	go func() {
		for t := range w.Tails() {
			ev("tail %s %s", t.Kind, t.Raw)
		}
		ev("tails-closed")
	}()
	go func() {
		<-w.Handoff()
		ev("handoff")
		if mode == "wedge-on-handoff" {
			select {}
		}
		ln.Close()
		w.Send("pre", "1")
		w.Send("pre", "2")
		w.Released()
		ev("released")
		w.Send("post", "3")
	}()
	if mode == "slow-accept" {
		for {
			if _, err := os.Stat(filepath.Join(dir, fmt.Sprintf("go-%d", gen))); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			break
		}
		go func() {
			defer c.Close()
			sc := bufio.NewScanner(c)
			for sc.Scan() {
				switch cmd := strings.Fields(sc.Text()); {
				case len(cmd) == 1 && cmd[0] == "pid":
					fmt.Fprintf(c, "g%d %d\n", gen, os.Getpid())
				case len(cmd) == 1 && cmd[0] == "upgrade":
					if err := w.RequestUpgrade(); err != nil {
						fmt.Fprintf(c, "err %v\n", err)
					} else {
						fmt.Fprintln(c, "ok")
					}
				case len(cmd) == 2 && cmd[0] == "exit":
					code, _ := strconv.Atoi(cmd[1])
					ev("exit %d", code)
					os.Exit(code)
				}
			}
		}()
	}
	// The listener was closed for the handoff; the worker lives on for the
	// connections it has.
	select {}
}

type harness struct {
	t    *testing.T
	dir  string
	exe  string
	addr string
	cmd  *exec.Cmd
	done chan int
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o755); err != nil {
		t.Fatal(err)
	}
}

// startMaster runs a master whose workers are this test binary. modes maps a
// worker's start number to its behaviour.
func startMaster(t *testing.T, modes map[int]string, env ...string) *harness {
	t.Helper()
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, dir: dir, exe: filepath.Join(dir, "gw"), done: make(chan int, 1)}
	copyFile(t, self, h.exe)
	for n, mode := range modes {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("mode-%d", n)), []byte(mode), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.addr = probe.Addr().String()
	probe.Close()

	h.cmd = exec.Command(h.exe)
	h.cmd.Env = append(os.Environ(), "SEAMLESS_TEST_MASTER=1", "SEAMLESS_TEST_DIR="+dir, "SEAMLESS_TEST_EXE="+h.exe, "SEAMLESS_TEST_ADDR="+h.addr)
	h.cmd.Env = append(h.cmd.Env, env...)
	if err := h.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		err := h.cmd.Wait()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		h.done <- code
	}()
	// A killed master takes its workers with it: they terminate when the
	// control connection drops.
	t.Cleanup(func() { _ = h.cmd.Process.Kill() })
	return h
}

func (h *harness) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(h.dir, name))
	return string(b)
}

func (h *harness) events() []string {
	return strings.Split(strings.TrimSpace(h.read("events.log")), "\n")
}

// waitEvent waits for an exact line in events.log and returns its index.
func (h *harness) waitEvent(line string) int {
	h.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		for i, l := range h.events() {
			if l == line {
				return i
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("event %q never happened; events:\n%s\nmaster log:\n%s", line, h.read("events.log"), h.read("master.log"))
	return -1
}

func (h *harness) waitMasterLog(substr string, count int) {
	h.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Count(h.read("master.log"), substr) >= count {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("master log never had %d x %q:\n%s\nevents:\n%s", count, substr, h.read("master.log"), h.read("events.log"))
}

// usr2 asks the master for a handoff. A worker logs "serving" as it tells the
// master, so the master may not know yet: wait until it has logged every
// serving worker the events show, or the signal finds no worker serving.
func (h *harness) usr2() {
	h.t.Helper()
	serving := 0
	for _, l := range h.events() {
		if strings.HasSuffix(l, " serving") {
			serving++
		}
	}
	h.waitMasterLog(" is serving", serving)
	if err := h.cmd.Process.Signal(syscall.SIGUSR2); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) waitExit() int {
	h.t.Helper()
	select {
	case code := <-h.done:
		return code
	case <-time.After(15 * time.Second):
		h.t.Fatalf("master did not exit; master log:\n%s\nevents:\n%s", h.read("master.log"), h.read("events.log"))
		return -1
	}
}

type client struct {
	c net.Conn
	r *bufio.Reader
}

func (h *harness) dial() *client {
	h.t.Helper()
	c, err := net.DialTimeout("tcp", h.addr, 5*time.Second)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { c.Close() })
	return &client{c: c, r: bufio.NewReader(c)}
}

func (c *client) send(line string) { fmt.Fprintln(c.c, line) }

func (c *client) readLine(timeout time.Duration) (string, error) {
	_ = c.c.SetReadDeadline(time.Now().Add(timeout))
	l, err := c.r.ReadString('\n')
	return strings.TrimSpace(l), err
}

// gen asks a worker which start number it has.
func (c *client) gen(t *testing.T) string {
	t.Helper()
	c.send("pid")
	l, err := c.readLine(5 * time.Second)
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	return strings.Fields(l)[0]
}

func TestHandoffRelaysTailsAndKeepsOldStreams(t *testing.T) {
	h := startMaster(t, nil)
	h.waitEvent("g1 serving")
	old := h.dial()
	if g := old.gen(t); g != "g1" {
		t.Fatalf("first connection served by %s", g)
	}

	h.usr2()
	h.waitEvent("g2 ready")
	h.waitEvent("g2 serving")
	events := h.events()
	idx := func(line string) int {
		for i, l := range events {
			if l == line {
				return i
			}
		}
		t.Fatalf("missing event %q in\n%s", line, strings.Join(events, "\n"))
		return -1
	}
	if !(idx("g1 handoff") < idx("g1 released") && idx("g1 released") < idx(`g2 take [pre "1", pre "2"]`) && idx(`g2 take [pre "1", pre "2"]`) < idx("g2 serving")) {
		t.Fatalf("handoff steps out of order:\n%s", strings.Join(events, "\n"))
	}
	h.waitEvent(`g2 tail post "3"`)

	// The draining worker keeps what it had; new connections go to the new one.
	if g := old.gen(t); g != "g1" {
		t.Fatalf("old connection moved to %s", g)
	}
	fresh := h.dial()
	if g := fresh.gen(t); g != "g2" {
		t.Fatalf("new connection served by %s", g)
	}

	// One handoff at a time.
	h.usr2()
	h.waitMasterLog("a handoff is already running", 1)
	for _, l := range h.events() {
		if l == "g3 start" {
			t.Fatal("a third worker started during a handoff")
		}
	}
	for _, l := range h.events() {
		if l == "g2 tails-closed" {
			t.Fatal("tails closed while the predecessor is alive")
		}
	}

	old.send("exit 0")
	h.waitEvent("g2 tails-closed")
	fresh.send("exit 7")
	if code := h.waitExit(); code != 7 {
		t.Fatalf("master exit code %d, want the serving worker's 7", code)
	}
}

func TestRequestUpgradeFromWorker(t *testing.T) {
	h := startMaster(t, nil)
	h.waitEvent("g1 serving")
	old := h.dial()
	old.send("upgrade")
	if l, err := old.readLine(10 * time.Second); err != nil || l != "ok" {
		t.Fatalf("upgrade reply %q, %v", l, err)
	}
	h.waitEvent("g2 serving")
	old.send("upgrade")
	if l, err := old.readLine(10 * time.Second); err != nil || l != "err a handoff is already running" {
		t.Fatalf("second upgrade reply %q, %v", l, err)
	}
	old.send("exit 0")
	h.waitEvent("g2 tails-closed")
	h.dial().send("exit 0")
	if code := h.waitExit(); code != 0 {
		t.Fatalf("master exit code %d", code)
	}
}

func TestNewWorkerFailingBeforeReadyLeavesOldServing(t *testing.T) {
	h := startMaster(t, map[int]string{2: "exit-before-ready", 3: "hang-before-ready"}, "SEAMLESS_TEST_READY_TIMEOUT=500ms")
	h.waitEvent("g1 serving")

	h.usr2() // g2 exits before READY
	h.waitMasterLog("the update did not start", 1)
	h.usr2() // g3 never says READY
	h.waitMasterLog("no READY within", 1)
	h.waitMasterLog("the update did not start", 2)

	if g := h.dial().gen(t); g != "g1" {
		t.Fatalf("connection served by %s, want the old worker still serving", g)
	}
	for _, l := range h.events() {
		if l == "g1 handoff" {
			t.Fatal("the old worker was asked to hand over")
		}
	}
	h.dial().send("exit 5")
	if code := h.waitExit(); code != 5 {
		t.Fatalf("master exit code %d, want 5", code)
	}
}

// The worker that asked for an upgrade must learn that its successor never
// took over; otherwise it reports an update in progress for ever.
func TestUpgradeFailureIsReportedToTheWorkerThatAsked(t *testing.T) {
	h := startMaster(t, map[int]string{2: "exit-before-ready"})
	h.waitEvent("g1 serving")
	old := h.dial()
	old.send("upgrade")
	if l, err := old.readLine(10 * time.Second); err != nil || l != "ok" {
		t.Fatalf("upgrade reply %q, %v", l, err)
	}
	// The program file was not replaced, so there is nothing to put back.
	h.waitEvent("g1 upgrade-failed it exited with code 3")
	if g := h.dial().gen(t); g != "g1" {
		t.Fatalf("connection served by %s, want the old worker still serving", g)
	}
	// The failed attempt left the master ready for another one.
	old.send("upgrade")
	if l, err := old.readLine(10 * time.Second); err != nil || l != "ok" {
		t.Fatalf("second upgrade reply %q, %v", l, err)
	}
	h.waitEvent("g3 serving")
	h.dial().send("exit 0")
	old.send("exit 0")
	if code := h.waitExit(); code != 0 {
		t.Fatalf("master exit code %d", code)
	}
}

// An update puts the new program in place before it asks for the handoff. If
// that program cannot start, the old file comes back, so a later restart of
// the gateway does not run the program that just failed.
func TestFailedUpgradeRestoresThePreviousProgram(t *testing.T) {
	h := startMaster(t, map[int]string{2: "exit-before-ready"})
	h.waitEvent("g1 serving")
	orig, err := os.ReadFile(h.exe)
	if err != nil {
		t.Fatal(err)
	}
	// What update.Install leaves behind: the old program as <name>.prev and
	// another file under the program's name. The trailing byte is ignored by
	// the loader, so the new worker still starts, and exits as g2 is told to.
	copyFile(t, h.exe, update.Previous(h.exe))
	next := h.exe + ".new"
	if err := os.WriteFile(next, append(append([]byte{}, orig...), 0), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, h.exe); err != nil {
		t.Fatal(err)
	}

	old := h.dial()
	old.send("upgrade")
	if l, err := old.readLine(10 * time.Second); err != nil || l != "ok" {
		t.Fatalf("upgrade reply %q, %v", l, err)
	}
	h.waitEvent("g1 upgrade-failed it exited with code 3; the previous program is back in place")
	got, err := os.ReadFile(h.exe)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(orig) {
		t.Fatalf("the program file is %d bytes, want the previous program's %d", len(got), len(orig))
	}
	old.send("exit 0")
	if code := h.waitExit(); code != 0 {
		t.Fatalf("master exit code %d", code)
	}
}

func TestInheritedListenerQueuesConnectionsDuringGap(t *testing.T) {
	h := startMaster(t, map[int]string{2: "slow-accept"})
	h.waitEvent("g1 serving")
	old := h.dial()
	old.gen(t)
	h.usr2()
	h.waitEvent("g1 released")
	h.waitEvent("g2 serving")

	// Nobody is accepting now: g1 closed its listener, g2 waits for the go file.
	queued := h.dial()
	queued.send("pid")
	if l, err := queued.readLine(300 * time.Millisecond); err == nil {
		t.Fatalf("answered %q while no worker was accepting", l)
	}
	if err := os.WriteFile(filepath.Join(h.dir, "go-2"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	queued.c.SetReadDeadline(time.Time{})
	l, err := queued.readLine(10 * time.Second)
	if err != nil || !strings.HasPrefix(l, "g2 ") {
		t.Fatalf("queued connection got %q, %v; want an answer from g2", l, err)
	}
	old.send("exit 0")
	h.waitEvent("g2 tails-closed")
	queued.send("exit 3")
	if code := h.waitExit(); code != 3 {
		t.Fatalf("master exit code %d, want 3", code)
	}
}

func TestFailureAfterTakeRollsBackAndReplaysTails(t *testing.T) {
	h := startMaster(t, map[int]string{2: "exit-after-take"})
	h.waitEvent("g1 serving")
	old := h.dial()
	old.gen(t)

	// An update: the program on disk is replaced and the old one kept as .prev.
	staged := filepath.Join(h.dir, "staged")
	self, _ := os.Executable()
	copyFile(t, self, staged)
	if err := update.Install(h.exe, staged); err != nil {
		t.Fatal(err)
	}

	h.usr2()
	h.waitEvent(`g2 take [pre "1", pre "2"]`)
	h.waitMasterLog("rolled back to the previous program", 1)
	h.waitEvent("g3 serving")
	// The replacement got the same history g2 did.
	h.waitEvent(`g3 take [pre "1", pre "2"]`)
	h.waitEvent(`g3 tail post "3"`)
	if _, err := os.Stat(filepath.Join(h.dir, "gw.failed")); err != nil {
		t.Fatalf("the failed program was not set aside: %v", err)
	}

	old.send("exit 0")
	h.waitEvent("g3 tails-closed")
	h.dial().send("exit 6")
	if code := h.waitExit(); code != 6 {
		t.Fatalf("master exit code %d, want 6", code)
	}
}

func TestWorkerHangingAfterTakeIsReplaced(t *testing.T) {
	h := startMaster(t, map[int]string{2: "hang-after-take"}, "SEAMLESS_TEST_SERVING_TIMEOUT=500ms")
	h.waitEvent("g1 serving")
	old := h.dial()
	old.gen(t)

	h.usr2()
	h.waitEvent(`g2 take [pre "1", pre "2"]`)
	h.waitMasterLog("no SERVING within", 1)
	// Nothing was installed, so there is no program to roll back to: the same
	// one is started again and gets the same history.
	h.waitEvent("g3 serving")
	h.waitEvent(`g3 take [pre "1", pre "2"]`)
	if g := h.dial().gen(t); g != "g3" {
		t.Fatalf("connection served by %s, want the replacement", g)
	}
	old.send("exit 0")
	h.waitEvent("g3 tails-closed")
	h.dial().send("exit 4")
	if code := h.waitExit(); code != 4 {
		t.Fatalf("master exit code %d, want 4", code)
	}
}

func TestWorkerWedgedOnHandoffIsKilled(t *testing.T) {
	h := startMaster(t, map[int]string{1: "wedge-on-handoff"}, "SEAMLESS_TEST_RELEASE_TIMEOUT=500ms")
	h.waitEvent("g1 serving")
	h.usr2()
	h.waitEvent("g1 handoff")
	h.waitMasterLog("did not release within", 1)
	// The wedged worker sent nothing, so the new one starts with no tails.
	h.waitEvent("g2 take []")
	h.waitEvent("g2 serving")
	h.waitEvent("g2 tails-closed")
	h.dial().send("exit 9")
	if code := h.waitExit(); code != 9 {
		t.Fatalf("master exit code %d, want 9", code)
	}
}

func TestMasterReexecsAfterHandoffOfNewProgram(t *testing.T) {
	h := startMaster(t, nil)
	h.waitEvent("g1 serving")
	old := h.dial()
	old.gen(t)

	// The program on disk changes (a new file, as the updater does).
	staged := filepath.Join(h.dir, "staged")
	self, _ := os.Executable()
	copyFile(t, self, staged)
	if err := os.Rename(staged, h.exe); err != nil {
		t.Fatal(err)
	}

	h.usr2()
	h.waitEvent("g2 serving")
	fresh := h.dial()
	fresh.send("pid")
	l, err := fresh.readLine(5 * time.Second)
	if err != nil || !strings.HasPrefix(l, "g2 ") {
		t.Fatalf("pid answer %q, %v", l, err)
	}
	g2pid := strings.Fields(l)[1]

	// The master re-executes once the old worker is gone.
	old.send("exit 0")
	h.waitMasterLog("re-executing the master", 1)
	h.waitMasterLog("master re-executed, still supervising worker "+g2pid, 1)
	select {
	case code := <-h.done:
		t.Fatalf("the master process ended (code %d) instead of re-executing", code)
	default:
	}

	// The resumed master still runs handoffs on the inherited sockets and
	// relays tails over the control connection it took over.
	h.usr2()
	h.waitEvent("g3 serving")
	h.waitEvent(`g3 take [pre "1", pre "2"]`)
	if g := h.dial().gen(t); g != "g3" {
		t.Fatalf("connection served by %s after the second handoff", g)
	}
	fresh.send("exit 0")
	h.waitEvent("g3 tails-closed")
	h.dial().send("exit 5")
	if code := h.waitExit(); code != 5 {
		t.Fatalf("master exit code %d, want 5", code)
	}
}

func TestTailQueueNeverBlocksProducer(t *testing.T) {
	q := newTailQueue()
	const n = 20000
	for i := range n {
		q.push(Tail{Kind: "k", Raw: []byte(strconv.Itoa(i))})
	}
	q.close()
	i := 0
	for tl := range q.out {
		if string(tl.Raw) != strconv.Itoa(i) {
			t.Fatalf("tail %d out of order: %s", i, tl.Raw)
		}
		i++
	}
	if i != n {
		t.Fatalf("got %d tails, want %d", i, n)
	}
}

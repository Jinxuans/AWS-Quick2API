// Package convlog records completion requests the way coding agents keep
// session transcripts: one JSONL file per conversation, one line per event.
//
// The gateway never sees where a client's conversation starts or ends, so a
// conversation is inferred from its history: every finished turn links the
// key of its resulting history to the session, and a later request whose
// prefix has that key lands in the same file. A client that edits or rewinds
// history continues the file as a branch; one that compacts it starts a new
// file. The links are persisted so sessions continue across restarts.
//
// The session file holds only metadata: sizes, tool names and ids, routing,
// errors and usage. Conversation text is written only when the gateway asks
// for it, to a sibling "<session>.content.jsonl" with its own, usually
// shorter, retention, so the text can expire while the metadata stays.
package convlog

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"quick2api/internal/tempfiles"
)

const (
	sessionsDir  = "sessions"
	indexName    = "index.jsonl"
	maxOpenFiles = 32
	queueSize    = 1024
	sweepEvery   = time.Hour
	// maxIndexedRequests bounds the request-ID index. It covers what the
	// console can show, which lives in memory too.
	maxIndexedRequests = 4096
	// contentSuffix replaces ".jsonl" on a session file to name its content file.
	contentSuffix = ".content.jsonl"
)

// Logger owns the log directory. A nil *Logger is a disabled logger: every
// method is a no-op, so callers never check whether logging is on.
type Logger struct {
	root string
	// retention and contentRetention hold time.Durations; SetRetention
	// changes them while the writer runs. contentRetention expires content
	// files; <= 0 leaves them to retention.
	retention        atomic.Int64
	contentRetention atomic.Int64
	now              func() time.Time
	// loc is the zone of the dates in file and directory names; nil is UTC.
	loc atomic.Pointer[time.Location]

	mu    sync.Mutex
	index map[string]link
	// reqs maps recent request IDs to their session; reqOrder evicts oldest.
	reqs     map[string]link
	reqOrder []string
	// systems remembers which system prompts each session's content file
	// already holds, so a prompt is written once per file; systemOrder
	// evicts the oldest session.
	systems     map[string]map[string]bool
	systemOrder []string

	sendMu sync.RWMutex
	closed bool
	jobs   chan job
	done   chan struct{}

	// handoffMu orders a link's choice between the index file and the
	// successor against BeginHandoff: a link decided before the switch is
	// queued before BeginHandoff's Flush, one decided after goes to send.
	// handingOff mirrors send != nil for the writer, which never takes
	// handoffMu.
	handoffMu  sync.RWMutex
	send       func(kind string, v any)
	handingOff atomic.Bool
}

// linkKind is the tail that carries one index link to the successor.
const linkKind = "convlog.link"

// link maps a conversation key to the session file that reached it.
type link struct {
	Key  string `json:"key"`
	SID  string `json:"sid"`
	File string `json:"file"` // slash-separated, relative to sessions/
	T    int64  `json:"t"`    // unix ms of the last turn that used it
}

type job struct {
	file  string // slash-separated path relative to root
	line  []byte
	flush chan struct{}
}

// Option tunes a Logger at Open.
type Option func(*Logger)

// WithLocation dates new session files and directories in loc instead of UTC.
func WithLocation(loc *time.Location) Option {
	return func(l *Logger) { l.loc.Store(loc) }
}

// WithContentRetention expires content files after d without writes; d <= 0
// keeps them as long as the session file.
func WithContentRetention(d time.Duration) Option {
	return func(l *Logger) { l.contentRetention.Store(int64(d)) }
}

// Open prepares root, restores the session index and starts the writer.
// retention <= 0 keeps files forever.
func Open(root string, retention time.Duration, opts ...Option) (*Logger, error) {
	return open(root, retention, time.Now, opts...)
}

func open(root string, retention time.Duration, now func() time.Time, opts ...Option) (*Logger, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("conversation log directory is empty")
	}
	if err := os.MkdirAll(filepath.Join(root, sessionsDir), 0o700); err != nil {
		return nil, err
	}
	l := &Logger{
		root:    root,
		now:     now,
		index:   make(map[string]link),
		reqs:    make(map[string]link),
		systems: make(map[string]map[string]bool),
		jobs:    make(chan job, queueSize),
		done:    make(chan struct{}),
	}
	for _, opt := range opts {
		opt(l)
	}
	l.retention.Store(int64(retention))
	l.removeStaleTemps()
	if err := l.loadIndex(); err != nil {
		return nil, err
	}
	w := &writer{l: l, files: make(map[string]*os.File)}
	w.removeExpired()
	go w.run()
	return l, nil
}

// Close flushes pending lines and stops the writer.
func (l *Logger) Close() {
	if l == nil {
		return
	}
	l.sendMu.Lock()
	if l.closed {
		l.sendMu.Unlock()
		return
	}
	l.closed = true
	close(l.jobs)
	l.sendMu.Unlock()
	<-l.done
}

// Flush blocks until every line queued so far is written.
func (l *Logger) Flush() {
	if l == nil {
		return
	}
	ack := make(chan struct{})
	if l.enqueue(job{flush: ack}) {
		<-ack
	}
}

func (l *Logger) enqueue(j job) bool {
	l.sendMu.RLock()
	defer l.sendMu.RUnlock()
	if l.closed {
		return false
	}
	l.jobs <- j
	return true
}

func (l *Logger) cutoff() int64 {
	retention := l.retentionPeriod()
	if retention <= 0 {
		return 0
	}
	return l.now().Add(-retention).UnixMilli()
}

// SetRetention changes how long session and content files are kept; the
// next sweep applies it.
func (l *Logger) SetRetention(retention, contentRetention time.Duration) {
	if l == nil {
		return
	}
	l.retention.Store(int64(retention))
	l.contentRetention.Store(int64(contentRetention))
}

// SetLocation changes the zone of the dates in new file names; existing files
// keep theirs.
func (l *Logger) SetLocation(loc *time.Location) {
	if l == nil {
		return
	}
	l.loc.Store(loc)
}

// local is t in the zone of file names.
func (l *Logger) local(t time.Time) time.Time {
	if loc := l.loc.Load(); loc != nil {
		return t.In(loc)
	}
	return t.UTC()
}

func (l *Logger) retentionPeriod() time.Duration {
	return time.Duration(l.retention.Load())
}

func (l *Logger) contentPeriod() time.Duration {
	return time.Duration(l.contentRetention.Load())
}

// Session describes what stays fixed for a whole conversation.
type Session struct {
	Protocol string `json:"protocol"`
	Client   string `json:"client,omitempty"`
}

// Turn is one request inside a session. A nil *Turn is a no-op.
type Turn struct {
	l     *Logger
	sid   string
	entry string // session file, relative to sessions/
	req   string
	// New reports that the request started a session file rather than
	// continuing one.
	New bool
}

// SessionID is the session file's id ("s_…"); "" for a nil turn.
func (t *Turn) SessionID() string {
	if t == nil {
		return ""
	}
	return t.sid
}

// Begin resolves the session a request belongs to and writes its turn_start.
// parent is the key of the history the request continues; "" always starts a
// new session.
func (l *Logger) Begin(parent, req string, session Session, start TurnStart) *Turn {
	if l == nil {
		return nil
	}
	now := l.now()
	l.mu.Lock()
	entry, found := l.index[parent]
	if found && entry.T < l.cutoff() {
		found = false
	}
	if !found {
		sid := newSID()
		local := l.local(now)
		entry = link{
			SID:  sid,
			File: local.Format("2006/01/02") + "/" + local.Format("2006-01-02T15-04-05") + "_" + sid + ".jsonl",
		}
	}
	if parent != "" {
		// Link the prefix too: a client retrying a failed turn resends the same
		// prefix and must land in the same file, even when the prefix was new.
		entry.Key = parent
		entry.T = now.UnixMilli()
		l.index[parent] = entry
	}
	l.indexRequest(req, entry)
	l.mu.Unlock()

	turn := &Turn{l: l, sid: entry.SID, entry: entry.File, req: req, New: !found}
	if !found {
		turn.write("session", sessionLine{SID: entry.SID, Session: session})
	}
	if parent != "" {
		l.persistLink(entry)
	}
	start.Parent = parent
	turn.write("turn_start", start)
	return turn
}

type sessionLine struct {
	SID string `json:"sid"`
	Session
}

// Message writes one message's metadata.
func (t *Turn) Message(m Message) {
	if t != nil {
		t.write("message", m)
	}
}

// Content writes one message's text to the session's content file.
func (t *Turn) Content(m ContentMessage) {
	if t != nil {
		t.writeContent("message", m)
	}
}

// System writes a system prompt to the content file unless the file already
// holds that sha. The check is in memory: after a restart a prompt may repeat.
func (t *Turn) System(s ContentSystem) {
	if t == nil || s.SHA == "" || !t.l.noteSystem(t.entry, s.SHA) {
		return
	}
	t.writeContent("system", s)
}

// noteSystem records sha for a session file and reports whether it is new.
func (l *Logger) noteSystem(entry, sha string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	shas := l.systems[entry]
	if shas == nil {
		if len(l.systemOrder) >= maxIndexedRequests {
			delete(l.systems, l.systemOrder[0])
			l.systemOrder = l.systemOrder[1:]
		}
		shas = make(map[string]bool)
		l.systems[entry] = shas
		l.systemOrder = append(l.systemOrder, entry)
	}
	if shas[sha] {
		return false
	}
	shas[sha] = true
	return true
}

// forgetSystems drops the record for a deleted content file, so the session's
// next prompt is written again.
func (l *Logger) forgetSystems(entry string) {
	l.mu.Lock()
	delete(l.systems, entry)
	l.mu.Unlock()
}

// contentFile names the content file of a session file.
func contentFile(entry string) string {
	return strings.TrimSuffix(entry, ".jsonl") + contentSuffix
}

// Attempt records which account and cloud session a try used.
func (t *Turn) Attempt(a Attempt) {
	if t != nil {
		t.write("attempt", a)
	}
}

// AttemptEnd records how a try ended.
func (t *Turn) AttemptEnd(a AttemptEnd) {
	if t != nil {
		t.write("attempt_end", a)
	}
}

// Diagnostic records evidence about the current try.
func (t *Turn) Diagnostic(d Diagnostic) {
	if t != nil {
		t.write("diag", d)
	}
}

// End writes turn_end and links key, the history the turn produced, to this
// session so the next request continues it.
func (t *Turn) End(key string, end TurnEnd) {
	if t == nil {
		return
	}
	end.Key = key
	t.write("turn_end", end)
	if key == "" {
		return
	}
	l := t.l
	entry := link{Key: key, SID: t.sid, File: t.entry, T: l.now().UnixMilli()}
	l.mu.Lock()
	l.index[key] = entry
	l.mu.Unlock()
	l.persistLink(entry)
}

func (t *Turn) write(kind string, body any) {
	t.l.enqueue(job{file: sessionsDir + "/" + t.entry, line: encode(t.l.now(), kind, t.req, body)})
}

func (t *Turn) writeContent(kind string, body any) {
	t.l.enqueue(job{file: sessionsDir + "/" + contentFile(t.entry), line: encode(t.l.now(), kind, t.req, body)})
}

func (l *Logger) persistLink(entry link) {
	l.handoffMu.RLock()
	defer l.handoffMu.RUnlock()
	if l.send != nil {
		l.send(linkKind, entry)
		return
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}
	l.enqueue(job{file: sessionsDir + "/" + indexName, line: append(line, '\n')})
}

// BeginHandoff hands the shared index over to a successor process that has
// the log directory open too. From now on this process rewrites no shared
// file: the sweeper stops (no expiry, no index compaction) and every index
// link goes out through send, for the successor to persist. Turns in flight
// keep appending to their own session files, which the successor only reads.
// Links queued before the call are written before it returns, so the
// successor reads them when it takes over.
func (l *Logger) BeginHandoff(send func(kind string, v any)) {
	if l == nil || send == nil {
		return
	}
	l.handoffMu.Lock()
	l.send = send
	l.handingOff.Store(true)
	l.handoffMu.Unlock()
	l.Flush()
}

// AdoptTail persists an index link a predecessor forwarded, as if this
// process had made it. It reports false for kinds that are not convlog's.
func (l *Logger) AdoptTail(kind string, raw json.RawMessage) (bool, error) {
	if kind != linkKind {
		return false, nil
	}
	if l == nil {
		return true, nil
	}
	var entry link
	if err := json.Unmarshal(raw, &entry); err != nil {
		return true, err
	}
	if entry.Key == "" || entry.T < l.cutoff() {
		return true, nil
	}
	l.mu.Lock()
	// The index file is last-line-wins: an older link must not follow a newer one.
	if cur, ok := l.index[entry.Key]; ok && cur.T > entry.T {
		l.mu.Unlock()
		return true, nil
	}
	l.index[entry.Key] = entry
	l.mu.Unlock()
	l.persistLink(entry)
	return true, nil
}

// Reject records a request refused before it reached a conversation, such as
// a bad API key or a malformed body.
func (l *Logger) Reject(r Rejected) {
	if l == nil {
		return
	}
	now := l.now()
	l.enqueue(job{file: "rejected-" + l.local(now).Format("2006-01-02") + ".jsonl", line: encode(now, "rejected", "", r)})
}

// encode writes {"t":…,"type":…,"req":…, <body fields>} so the header fields
// always lead the line.
func encode(now time.Time, kind, req string, body any) []byte {
	head, _ := json.Marshal(struct {
		T    int64  `json:"t"`
		Type string `json:"type"`
		Req  string `json:"req,omitempty"`
	}{now.UnixMilli(), kind, req})
	encoded, err := json.Marshal(body)
	if err != nil || len(encoded) < 2 || encoded[0] != '{' {
		return append(head, '\n')
	}
	if len(encoded) == 2 { // "{}"
		return append(head, '\n')
	}
	line := make([]byte, 0, len(head)+len(encoded)+1)
	line = append(line, head[:len(head)-1]...)
	line = append(line, ',')
	line = append(line, encoded[1:]...)
	return append(line, '\n')
}

func newSID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "s_" + hex.EncodeToString(b[:])
}

// loadIndex restores unexpired links and rewrites the index without the
// expired and superseded lines.
func (l *Logger) loadIndex() error {
	path := filepath.Join(l.root, sessionsDir, indexName)
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	cutoff := l.cutoff()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 4096), 1<<20)
	for scanner.Scan() {
		var entry link
		if json.Unmarshal(scanner.Bytes(), &entry) != nil || entry.Key == "" || entry.T < cutoff {
			continue
		}
		l.index[entry.Key] = entry
	}
	_ = file.Close()
	return l.rewriteIndex()
}

// rewriteIndex replaces the index file with the live links. Only the writer
// goroutine (or open, before it starts) may call it.
func (l *Logger) rewriteIndex() error {
	cutoff := l.cutoff()
	l.mu.Lock()
	entries := make([]link, 0, len(l.index))
	for key, entry := range l.index {
		if entry.T < cutoff {
			delete(l.index, key)
			continue
		}
		entries = append(entries, entry)
	}
	l.mu.Unlock()
	sort.Slice(entries, func(i, j int) bool { return entries[i].T < entries[j].T })

	path := filepath.Join(l.root, sessionsDir, indexName)
	tmp, err := os.CreateTemp(filepath.Dir(path), indexName+".*.tmp")
	if err != nil {
		return err
	}
	// Windows refuses the rename while another process holds the index open;
	// the temp file must not stay behind when that happens.
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	buffered := bufio.NewWriter(tmp)
	for _, entry := range entries {
		line, _ := json.Marshal(entry)
		_, _ = buffered.Write(append(line, '\n'))
	}
	if err := buffered.Flush(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return renameFile(tmpName, path)
}

// renameFile is os.Rename; a variable so a test can fail it the way Windows
// does when another handle holds the target open.
var renameFile = os.Rename

// removeStaleTemps deletes temp files an interrupted index rewrite or
// attachment store left behind. A rename that fails now is cleaned up by its
// writer; these are the leftovers of a process that died (or a second
// instance sharing the directory) more than tempfiles.StaleAge ago.
func (l *Logger) removeStaleTemps() {
	_, _ = tempfiles.Sweep(filepath.Join(l.root, sessionsDir), indexName+".*.tmp", tempfiles.StaleAge)
	root := filepath.Join(l.root, mediaDir)
	cutoff := time.Now().Add(-tempfiles.StaleAge)
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasPrefix(entry.Name(), mediaTempPrefix) {
			return nil
		}
		if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(path)
		}
		return nil
	})
}

// writer serializes every write so concurrent requests never interleave
// partial lines, which O_APPEND alone does not guarantee on Windows.
type writer struct {
	l       *Logger
	files   map[string]*os.File
	order   []string
	lastErr time.Time
}

func (w *writer) run() {
	defer close(w.l.done)
	ticker := time.NewTicker(sweepEvery)
	defer ticker.Stop()
	for {
		select {
		case j, ok := <-w.l.jobs:
			if !ok {
				w.closeAll()
				return
			}
			if j.flush != nil {
				close(j.flush)
			} else {
				w.write(j.file, j.line)
			}
		case <-ticker.C:
			w.sweep()
		}
	}
}

func (w *writer) write(name string, line []byte) {
	file, err := w.open(name)
	if err == nil {
		_, err = file.Write(line)
	}
	if err != nil {
		w.report(err)
	}
}

func (w *writer) open(name string) (*os.File, error) {
	if file, ok := w.files[name]; ok {
		return file, nil
	}
	path := filepath.Join(w.l.root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	if len(w.order) >= maxOpenFiles {
		oldest := w.order[0]
		w.order = w.order[1:]
		_ = w.files[oldest].Close()
		delete(w.files, oldest)
	}
	w.files[name] = file
	w.order = append(w.order, name)
	return file, nil
}

func (w *writer) closeAll() {
	for _, file := range w.files {
		_ = file.Close()
	}
	w.files = make(map[string]*os.File)
	w.order = w.order[:0]
}

// sweep deletes files idle past the retention and compacts the index.
// Handles are closed first: Windows cannot delete or replace an open file.
func (w *writer) sweep() {
	if w.l.handingOff.Load() {
		return
	}
	w.l.removeStaleTemps()
	if w.l.retentionPeriod() <= 0 && w.l.contentPeriod() <= 0 {
		return
	}
	w.closeAll()
	w.removeExpired()
	if w.l.retentionPeriod() <= 0 {
		return
	}
	if err := w.l.rewriteIndex(); err != nil {
		w.report(err)
	}
}

// removeExpired deletes session and rejected files last written before the
// retention cutoff, and content files before the content cutoff. A long
// conversation stays as long as it keeps getting turns.
func (w *writer) removeExpired() {
	var cutoff, contentCutoff time.Time
	if retention := w.l.retentionPeriod(); retention > 0 {
		cutoff = w.l.now().Add(-retention)
	}
	if content := w.l.contentPeriod(); content > 0 {
		contentCutoff = w.l.now().Add(-content)
	}
	if cutoff.IsZero() && contentCutoff.IsZero() {
		return
	}
	root := w.l.root
	sessions := filepath.Join(root, sessionsDir)
	var dirs []string
	_ = filepath.WalkDir(sessions, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		name := entry.Name()
		if name == indexName || !strings.HasSuffix(name, ".jsonl") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		content := strings.HasSuffix(name, contentSuffix)
		expired := !cutoff.IsZero() && info.ModTime().Before(cutoff) ||
			content && !contentCutoff.IsZero() && info.ModTime().Before(contentCutoff)
		if !expired || os.Remove(path) != nil || !content {
			return nil
		}
		if rel, err := filepath.Rel(sessions, path); err == nil {
			w.l.forgetSystems(strings.TrimSuffix(filepath.ToSlash(rel), contentSuffix) + ".jsonl")
		}
		return nil
	})
	// Deepest first, so emptied day directories take their parents with them.
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, dir := range dirs {
		if dir != sessions {
			_ = os.Remove(dir) // fails, harmlessly, unless empty
		}
	}
	// Attachments live as long as the content that shows them.
	mediaCutoff := contentCutoff
	if mediaCutoff.IsZero() {
		mediaCutoff = cutoff
	}
	w.removeExpiredMedia(mediaCutoff)
	if cutoff.IsZero() {
		return
	}
	rejected, _ := filepath.Glob(filepath.Join(root, "rejected-*.jsonl"))
	for _, path := range rejected {
		if info, err := os.Stat(path); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(path)
		}
	}
}

func (w *writer) report(err error) {
	if now := time.Now(); now.Sub(w.lastErr) > time.Minute {
		w.lastErr = now
		log.Printf("[convlog] write failed: %v", err)
	}
}

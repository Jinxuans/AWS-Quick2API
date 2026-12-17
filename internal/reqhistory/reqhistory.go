// Package reqhistory keeps a persistent, append-only history of completed
// requests, so the console can page back further than the newest requests the
// statistics hold in memory.
//
// The history is one file per day, "YYYY-MM-DD.jsonl", dated in the
// configured zone, with one telemetry.RequestRecord per line: metadata only,
// never conversation text. Two processes may overlap briefly while the
// gateway updates itself without a restart, so a day file is only ever
// appended to and only ever deleted whole: nothing is rewritten or truncated.
//
// Add never waits for the disk: lines are queued and a writer goroutine
// appends them every second, and on Close. A crash can lose the last second
// of lines and leave one torn line, which readers skip.
package reqhistory

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"quick2api/internal/telemetry"
)

const (
	// DefaultDays is how many days of history are kept unless configured.
	DefaultDays = 14

	dayLayout  = "2006-01-02"
	fileSuffix = ".jsonl"

	flushEvery = time.Second
	sweepEvery = time.Hour
	// flushBytes wakes the writer before the interval when this much is queued.
	flushBytes = 256 << 10
	// maxPending bounds the queue; past it lines are dropped rather than
	// letting a stuck disk hold the request path or the memory.
	maxPending = 16 << 20
)

var dayFile = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})\.jsonl$`)

// Store owns the history directory. A nil *Store is a disabled history: every
// method is a no-op (Query reports an empty page), so callers never check
// whether it is on.
type Store struct {
	dir  string
	days int
	now  func() time.Time
	loc  atomic.Pointer[locFunc]

	// scanLimit caps the lines one Query reads; a variable for tests.
	scanLimit int

	mu           sync.Mutex // guards pending, pendingBytes, closed, dropped
	pending      []pendingLine
	pendingBytes int
	closed       bool
	dropped      int

	// flushMu serializes flushes and guards the open day file.
	flushMu sync.Mutex
	file    *os.File
	day     string
	lastErr time.Time

	kick chan struct{}
	stop chan struct{}
	done chan struct{}
}

type locFunc func() *time.Location

type pendingLine struct {
	day  string
	line []byte
}

// Option tunes a Store at Open.
type Option func(*Store)

// WithLocation dates the day files in the zone loc returns, asked each time
// so a changed user_timezone applies at once; UTC when it is not set.
func WithLocation(loc func() *time.Location) Option {
	return func(s *Store) { s.SetLocation(loc) }
}

// Open prepares dir, deletes the day files past days (<= 0 means DefaultDays)
// and starts the writer.
func Open(dir string, days int, opts ...Option) (*Store, error) {
	return open(dir, days, time.Now, opts...)
}

func open(dir string, days int, now func() time.Time, opts ...Option) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("request history directory is empty")
	}
	if days <= 0 {
		days = DefaultDays
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{
		dir:       dir,
		days:      days,
		now:       now,
		scanLimit: DefaultScanLimit,
		kick:      make(chan struct{}, 1),
		stop:      make(chan struct{}),
		done:      make(chan struct{}),
	}
	for _, opt := range opts {
		opt(s)
	}
	s.removeExpired()
	go s.run()
	return s, nil
}

// SetLocation changes the zone that dates new lines and the retention day;
// existing files keep their names.
func (s *Store) SetLocation(loc func() *time.Location) {
	if s == nil {
		return
	}
	if loc == nil {
		s.loc.Store(nil)
		return
	}
	f := locFunc(loc)
	s.loc.Store(&f)
}

func (s *Store) location() *time.Location {
	if f := s.loc.Load(); f != nil {
		if loc := (*f)(); loc != nil {
			return loc
		}
	}
	return time.UTC
}

// RetentionDays is how many days the history keeps.
func (s *Store) RetentionDays() int {
	if s == nil {
		return DefaultDays
	}
	return s.days
}

// Dir is the history directory.
func (s *Store) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// Normalize fills rec the way telemetry.Metrics.Record does before it books
// the record, so the history shows exactly what the statistics' recent list
// shows. now stands in for a missing timestamp. A test holds it in step with
// Record.
func Normalize(rec telemetry.RequestRecord, now time.Time) telemetry.RequestRecord {
	if rec.Timestamp == 0 {
		rec.Timestamp = now.Unix()
	}
	if rec.Model == "" {
		rec.Model = "unknown"
	}
	if rec.Status == "" {
		if rec.HTTPStatus >= 200 && rec.HTTPStatus < 300 {
			rec.Status = "ok"
		} else {
			rec.Status = "error"
		}
	}
	if rec.TotalTokens == 0 {
		rec.TotalTokens = rec.InputTokens + rec.CacheReadTokens + rec.CacheWriteTokens + rec.OutputTokens
	}
	if rec.LatencyMs < 0 {
		rec.LatencyMs = 0
	}
	if rec.TTFTMs < 0 {
		rec.TTFTMs = 0
	}
	return rec
}

// Add queues rec for the day file its timestamp falls in. It never blocks on
// the disk.
func (s *Store) Add(rec telemetry.RequestRecord) {
	if s == nil {
		return
	}
	rec = Normalize(rec, s.now())
	line, err := jsonLine(rec)
	if err != nil {
		return
	}
	day := time.Unix(rec.Timestamp, 0).In(s.location()).Format(dayLayout)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if s.pendingBytes+len(line) > maxPending {
		s.dropped++
		s.mu.Unlock()
		return
	}
	s.pending = append(s.pending, pendingLine{day: day, line: line})
	s.pendingBytes += len(line)
	wake := s.pendingBytes >= flushBytes
	s.mu.Unlock()
	if wake {
		select {
		case s.kick <- struct{}{}:
		default:
		}
	}
}

// Flush writes every line queued so far.
func (s *Store) Flush() {
	if s == nil {
		return
	}
	s.flush()
}

// Close writes what is queued and stops the writer. Lines added afterwards
// are dropped.
func (s *Store) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		<-s.done
		return
	}
	s.closed = true
	s.mu.Unlock()
	close(s.stop)
	<-s.done
}

func (s *Store) run() {
	defer close(s.done)
	flushTicker := time.NewTicker(flushEvery)
	defer flushTicker.Stop()
	sweepTicker := time.NewTicker(sweepEvery)
	defer sweepTicker.Stop()
	for {
		select {
		case <-flushTicker.C:
			s.flush()
		case <-s.kick:
			s.flush()
		case <-sweepTicker.C:
			s.removeExpired()
		case <-s.stop:
			s.flush()
			s.flushMu.Lock()
			s.closeFile()
			s.flushMu.Unlock()
			return
		}
	}
}

// flush appends the queued lines. Lines of one day go out in a single write,
// whole lines only, so a reader or a second process never sees half of one
// unless the process dies mid-write.
func (s *Store) flush() {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	s.mu.Lock()
	batch := s.pending
	s.pending = nil
	s.pendingBytes = 0
	dropped := s.dropped
	s.dropped = 0
	s.mu.Unlock()
	if dropped > 0 {
		s.report(fmt.Errorf("write queue full, dropped %d lines", dropped))
	}

	var buf bytes.Buffer
	for i := 0; i < len(batch); {
		day := batch[i].day
		buf.Reset()
		for ; i < len(batch) && batch[i].day == day; i++ {
			buf.Write(batch[i].line)
		}
		if err := s.append(day, buf.Bytes()); err != nil {
			s.report(err)
		}
	}
}

// append writes data to the day's file, which stays open until another day's
// lines arrive.
func (s *Store) append(day string, data []byte) error {
	if s.file == nil || s.day != day {
		s.closeFile()
		file, err := openDayFile(filepath.Join(s.dir, day+fileSuffix))
		if err != nil {
			return err
		}
		s.file, s.day = file, day
	}
	_, err := s.file.Write(data)
	if err != nil {
		// The next write reopens, and pads a torn line if this one left one.
		s.closeFile()
	}
	return err
}

func (s *Store) closeFile() {
	if s.file != nil {
		_ = s.file.Close()
		s.file, s.day = nil, ""
	}
}

// openDayFile opens a day file for appending. A file that does not end in a
// newline holds a torn line from a crash: a newline first keeps the next
// line from being glued to it.
func openDayFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if size := info.Size(); size > 0 {
		var last [1]byte
		if _, err := file.ReadAt(last[:], size-1); err == nil && last[0] != '\n' {
			if _, err := file.Write([]byte{'\n'}); err != nil {
				_ = file.Close()
				return nil, err
			}
		}
	}
	return file, nil
}

func (s *Store) report(err error) {
	if now := time.Now(); now.Sub(s.lastErr) > time.Minute {
		s.lastErr = now
		log.Printf("[reqhistory] %v", err)
	}
}

// removeExpired deletes the day files older than the retention: whole files
// only, and never today's.
func (s *Store) removeExpired() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	now := s.now().In(s.location())
	today := now.Format(dayLayout)
	cutoff := now.AddDate(0, 0, -s.days).Format(dayLayout)
	for _, entry := range entries {
		m := dayFile.FindStringSubmatch(entry.Name())
		if m == nil || entry.IsDir() {
			continue
		}
		if day := m[1]; day < cutoff && day != today {
			// Windows refuses while a reader holds the file; the next sweep retries.
			_ = os.Remove(filepath.Join(s.dir, entry.Name()))
		}
	}
}

// dayFiles lists the day files' dates, newest first.
func (s *Store) dayFiles() ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var days []string
	for _, entry := range entries {
		if m := dayFile.FindStringSubmatch(entry.Name()); m != nil && !entry.IsDir() {
			days = append(days, m[1])
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(days)))
	return days, nil
}

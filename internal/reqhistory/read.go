package reqhistory

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"quick2api/internal/telemetry"
)

const (
	// DefaultScanLimit is how many lines one Query reads at most, so a filter
	// that matches little cannot read the whole history.
	DefaultScanLimit = 100_000
	// DefaultLimit and MaxLimit bound the entries of one page.
	DefaultLimit = 50
	MaxLimit     = 200

	chunkSize = 64 << 10
	// maxLineBytes is the longest line read; a record is a few hundred bytes,
	// so anything longer is damage (zeros after a crash) and is skipped
	// without being held in memory.
	maxLineBytes = 1 << 20
)

// ErrInvalidCursor reports a cursor Query did not issue.
var ErrInvalidCursor = errors.New("invalid cursor")

// Filter selects records; an empty field matches everything.
type Filter struct {
	Model string // exact
	// Status is "ok" (Status "ok" and HTTP 2xx or 0), "err" (everything
	// else) or "interrupted" (requests a gateway stop cut off, whose Status
	// is "interrupted"); any other value matches every record.
	Status  string
	Session string // exact session id
	// Q matches, case-insensitively, a substring of the id, account id,
	// session id, model or served model.
	Q string
}

// Query is one page request.
type Query struct {
	Filter
	Limit  int    // 0 means DefaultLimit; clamped to MaxLimit
	Cursor string // NextCursor of the previous page; "" starts at the newest
}

// Page is one page of records, newest first.
type Page struct {
	Entries []telemetry.RequestRecord
	// NextCursor continues with the next older records; "" means there are none.
	NextCursor string
	// ScanLimited reports that the scan stopped at the scan limit before the
	// page was full; NextCursor continues from there.
	ScanLimited bool
}

// cursor is a position in the history: the page continues with the lines
// before byte offset Off of the day file Day. Lines are only ever appended, so
// an offset keeps meaning the same line however much is written after it.
type cursor struct {
	Day string `json:"d"`
	Off int64  `json:"o"`
}

var cursorDay = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

func (c cursor) encode() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeCursor(s string) (cursor, error) {
	var c cursor
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return c, ErrInvalidCursor
	}
	if err := json.Unmarshal(raw, &c); err != nil || !cursorDay.MatchString(c.Day) || c.Off < 0 {
		return cursor{}, ErrInvalidCursor
	}
	return c, nil
}

func jsonLine(rec telemetry.RequestRecord) ([]byte, error) {
	line, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

// matcher is a Filter prepared for a scan.
type matcher struct {
	Filter
	q string
}

func newMatcher(f Filter) matcher {
	return matcher{Filter: f, q: strings.ToLower(f.Q)}
}

func recordOK(r *telemetry.RequestRecord) bool {
	return r.Status == "ok" && (r.HTTPStatus == 0 || (r.HTTPStatus >= 200 && r.HTTPStatus < 300))
}

func (m matcher) match(r *telemetry.RequestRecord) bool {
	if m.Model != "" && r.Model != m.Model && r.RequestedModel != m.Model {
		return false
	}
	if m.Session != "" && r.SessionID != m.Session {
		return false
	}
	switch m.Status {
	case "ok":
		if !recordOK(r) {
			return false
		}
	case "err":
		if recordOK(r) {
			return false
		}
	case "interrupted":
		if r.Status != "interrupted" {
			return false
		}
	}
	if m.q == "" {
		return true
	}
	for _, field := range [...]string{r.ID, r.AccountID, r.SessionID, r.Model, r.RequestedModel, r.ServedModel} {
		if strings.Contains(strings.ToLower(field), m.q) {
			return true
		}
	}
	return false
}

// Query returns the page of records the filter selects that comes after the
// cursor, newest first. Day files are read newest first and each from its end
// in chunks, so a page never reads a whole large file. Records keep the
// reverse of their file order: lines of one second stay in the order they were
// written.
func (s *Store) Query(q Query) (Page, error) {
	page := Page{Entries: []telemetry.RequestRecord{}}
	if s == nil {
		return page, nil
	}
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}
	var from cursor
	if q.Cursor != "" {
		var err error
		if from, err = decodeCursor(q.Cursor); err != nil {
			return page, err
		}
	}
	s.Flush()
	days, err := s.dayFiles()
	if err != nil {
		return page, err
	}

	scan := &scan{match: newMatcher(q.Filter), limit: limit, max: s.scanLimit, entries: page.Entries}
	for _, day := range days {
		if from.Day != "" && day > from.Day {
			continue
		}
		end := int64(-1) // the end of the file
		if day == from.Day {
			end = from.Off
		}
		if err := scan.file(filepath.Join(s.dir, day+fileSuffix), day, end); err != nil {
			return page, err
		}
		if scan.stopped {
			break
		}
	}
	page.Entries = scan.entries
	switch {
	case scan.more:
		// A further match exists past the page: continue after its last record.
		page.NextCursor = cursor{Day: scan.lastMatch.Day, Off: scan.lastMatch.Off}.encode()
	case scan.capped:
		page.NextCursor = scan.last.encode()
		page.ScanLimited = len(scan.entries) < limit
	}
	return page, nil
}

// scan collects the matches of one Query.
type scan struct {
	match matcher
	limit int
	max   int

	entries   []telemetry.RequestRecord
	lastMatch cursor // start of the last collected record
	last      cursor // start of the last line read
	lines     int
	more      bool // a match beyond limit was seen
	capped    bool // the scan limit was reached
	stopped   bool
}

// file reads one day file backwards from end (-1: its end), up to the lines
// before offset end.
func (sc *scan) file(path, day string, end int64) error {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // swept since the listing
	}
	if err != nil {
		return err
	}
	defer f.Close()
	return reverseLines(f, end, func(line []byte, start int64) bool {
		if len(bytes.TrimSpace(line)) == 0 {
			return false
		}
		sc.lines++
		sc.last = cursor{Day: day, Off: start}
		var rec telemetry.RequestRecord
		if json.Unmarshal(line, &rec) == nil && sc.match.match(&rec) {
			if len(sc.entries) == sc.limit {
				sc.more, sc.stopped = true, true
				return true
			}
			sc.entries = append(sc.entries, rec)
			sc.lastMatch = sc.last
		}
		if sc.lines >= sc.max {
			sc.capped, sc.stopped = true, true
			return true
		}
		return false
	})
}

// reverseLines calls fn for each complete line of f before offset end, from
// the last to the first, with the line's start offset; fn returns true to stop.
// end < 0 or past the file means its end. A last line without its newline is a
// write in progress or torn by a crash, and is skipped; so is a line longer
// than maxLineBytes.
func reverseLines(f *os.File, end int64, fn func(line []byte, start int64) bool) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if end < 0 || end > info.Size() {
		end = info.Size()
	}
	pos, err := lineBoundary(f, end)
	if err != nil {
		return err
	}
	buf := make([]byte, chunkSize)
	var rest []byte // the head of the line cut by the chunk read last
	skipping := false
	first := true
	for pos > 0 {
		n := int64(len(buf))
		if pos < n {
			n = pos
		}
		pos -= n
		if _, err := f.ReadAt(buf[:n], pos); err != nil {
			return err
		}
		data := buf[:n]
		if len(rest) > 0 {
			data = append(data[:n:n], rest...)
		}
		if first {
			first = false
			data = bytes.TrimSuffix(data, []byte{'\n'})
		}
		for {
			i := bytes.LastIndexByte(data, '\n')
			if i < 0 {
				break
			}
			if skipping {
				skipping = false // this is the start of the oversized line
			} else if fn(data[i+1:], pos+int64(i+1)) {
				return nil
			}
			data = data[:i]
		}
		switch {
		case skipping:
			rest = nil
		case len(data) > maxLineBytes:
			rest, skipping = nil, true
		default:
			rest = append(rest[:0], data...)
		}
	}
	if len(rest) > 0 && !skipping {
		fn(rest, 0)
	}
	return nil
}

// lineBoundary is the largest offset <= end that starts a line: 0 or just
// after a newline.
func lineBoundary(f *os.File, end int64) (int64, error) {
	buf := make([]byte, 4096)
	for end > 0 {
		n := int64(len(buf))
		if end < n {
			n = end
		}
		if _, err := f.ReadAt(buf[:n], end-n); err != nil {
			return 0, err
		}
		if i := bytes.LastIndexByte(buf[:n], '\n'); i >= 0 {
			return end - n + int64(i) + 1, nil
		}
		end -= n
	}
	return 0, nil
}

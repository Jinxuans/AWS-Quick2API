package convlog

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"quick2api/internal/models"
)

const (
	// recoveryTailBytes is how much of a session file's end recovery reads.
	recoveryTailBytes = 1 << 20
	// interruptedMessage is the error a recovered turn_end carries.
	interruptedMessage = "the gateway stopped before the reply finished"
)

// Interrupted is a request the log opened (turn_start) and never closed: the
// gateway stopped before it finished.
type Interrupted struct {
	Req string
	SID string
	// Model is the catalog tier the request's model resolves to, "unknown"
	// when it names none.
	Model     string
	Stream    bool
	AccountID string // of the last attempt, "" when none started
	Start     time.Time
	Last      time.Time // the last event the log holds for the request
}

// recoveryTurn is what a session file's tail says about one request.
type recoveryTurn struct {
	req      string
	model    string
	stream   bool
	account  string
	attempts int
	start    int64 // unix ms
	last     int64
	ended    bool
}

// RecoverInterrupted closes the requests that session files modified within
// window left open: for each turn_start without a later turn_end it appends a
// turn_end with status "interrupted" and returns what is known of the
// request. Only the last 1 MiB of a file is read, so a turn whose turn_start
// is further back is left alone. The appended turn_end makes a second call
// return nothing.
//
// Call it once at startup, before the first request, and not in a process that
// took over from a predecessor: that one's unfinished turns are still running.
func (l *Logger) RecoverInterrupted(window time.Duration) []Interrupted {
	if l == nil {
		return nil
	}
	l.Flush()
	root := filepath.Join(l.root, sessionsDir)
	cutoff := l.now().Add(-window)
	var found []Interrupted
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if name == indexName || !strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, contentSuffix) {
			return nil
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().Before(cutoff) {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		found = append(found, l.recoverFile(path, filepath.ToSlash(rel))...)
		return nil
	})
	if len(found) == 0 {
		return nil
	}
	l.Flush()
	sort.SliceStable(found, func(i, j int) bool { return found[i].Last.Before(found[j].Last) })
	return found
}

// recoverFile appends the missing turn_end lines of one session file and
// returns the requests they close.
func (l *Logger) recoverFile(path, rel string) []Interrupted {
	tail, endsWithNewline, ok := readTail(path)
	if !ok {
		return nil
	}
	turns := scanTurns(tail)
	sid := sessionIDOfFile(rel)
	var out []Interrupted
	for _, turn := range turns {
		if turn.ended || turn.start == 0 {
			continue
		}
		latency := max(turn.last-turn.start, 0)
		end := TurnEnd{
			Status:    "interrupted",
			HTTP:      0,
			LatencyMs: latency,
			Attempts:  turn.attempts,
			Error:     &Error{Code: "interrupted", Msg: interruptedMessage},
		}
		line := encode(l.now(), "turn_end", turn.req, end)
		if !endsWithNewline {
			// The crash left a torn last line: do not glue the new one onto it.
			line = append([]byte{'\n'}, line...)
			endsWithNewline = true
		}
		l.enqueue(job{file: sessionsDir + "/" + rel, line: line})
		out = append(out, Interrupted{
			Req:       turn.req,
			SID:       sid,
			Model:     recoveredModel(turn.model),
			Stream:    turn.stream,
			AccountID: turn.account,
			Start:     time.UnixMilli(turn.start),
			Last:      time.UnixMilli(max(turn.last, turn.start)),
		})
	}
	return out
}

// readTail returns the last recoveryTailBytes of the file, without the partial
// line its first byte may sit in, and whether the file ends with a newline.
func readTail(path string) (tail []byte, endsWithNewline, ok bool) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.Size() == 0 {
		return nil, false, false
	}
	offset := max(info.Size()-recoveryTailBytes, 0)
	buf := make([]byte, info.Size()-offset)
	if _, err := file.ReadAt(buf, offset); err != nil && err != io.EOF {
		return nil, false, false
	}
	endsWithNewline = buf[len(buf)-1] == '\n'
	if offset > 0 {
		cut := bytes.IndexByte(buf, '\n')
		if cut < 0 {
			return nil, endsWithNewline, true
		}
		buf = buf[cut+1:]
	}
	return buf, endsWithNewline, true
}

// scanTurns collects the requests that have a turn_start in tail, in the order
// they started.
func scanTurns(tail []byte) []*recoveryTurn {
	byReq := make(map[string]*recoveryTurn)
	var order []*recoveryTurn
	for len(tail) > 0 {
		var raw []byte
		if i := bytes.IndexByte(tail, '\n'); i >= 0 {
			raw, tail = tail[:i], tail[i+1:]
		} else {
			raw, tail = tail, nil
		}
		var head struct {
			T       int64  `json:"t"`
			Type    string `json:"type"`
			Req     string `json:"req"`
			Model   string `json:"model"`
			Stream  bool   `json:"stream"`
			Account string `json:"account"`
		}
		if len(raw) == 0 || json.Unmarshal(raw, &head) != nil || head.Req == "" {
			continue // blank, a torn line from a crash, or not a request's line
		}
		turn := byReq[head.Req]
		switch head.Type {
		case "turn_start":
			if turn != nil {
				continue
			}
			turn = &recoveryTurn{req: head.Req, model: head.Model, stream: head.Stream, start: head.T, last: head.T}
			byReq[head.Req] = turn
			order = append(order, turn)
			continue
		}
		if turn == nil {
			continue // its turn_start is before the tail
		}
		turn.last = max(turn.last, head.T)
		switch head.Type {
		case "attempt":
			turn.attempts++
			turn.account = head.Account
		case "turn_end":
			turn.ended = true
		}
	}
	return order
}

// sessionIDOfFile is the sid in a session file's name
// (<date>/<time>_<sid>.jsonl); "" for a name of another shape.
func sessionIDOfFile(rel string) string {
	name := rel[strings.LastIndexByte(rel, '/')+1:]
	_, sid, ok := strings.Cut(strings.TrimSuffix(name, ".jsonl"), "_")
	if !ok {
		return ""
	}
	return sid
}

// recoveredModel names the catalog tier a logged request model resolves to, as
// the server's request history labels it; "unknown" when it resolves to none.
func recoveredModel(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return "unknown"
	}
	target, ok := models.Resolve(raw, "")
	if !ok {
		return "unknown"
	}
	return target.CanonicalID
}

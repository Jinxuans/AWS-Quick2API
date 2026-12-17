package convlog

import (
	"bufio"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ErrNotFound reports a request the log cannot show: never logged, evicted
// from the request index, or its session file already expired.
var ErrNotFound = errors.New("request is not in the conversation log")

// maxDetailTurns caps the session's turn list in a Detail; the newest are kept.
const maxDetailTurns = 200

// Detail is one request's log lines plus an outline of its session.
type Detail struct {
	Req  string `json:"req"`
	SID  string `json:"sid"`
	File string `json:"file"` // relative to the log directory
	// Session is the session's header line.
	Session json.RawMessage `json:"session,omitempty"`
	// Events are the request's lines, in order.
	Events []json.RawMessage `json:"events"`
	// Turns outlines the session's requests, oldest first.
	Turns []TurnSummary `json:"turns"`
	// EarlierTurns counts older turns left out of Turns.
	EarlierTurns int `json:"earlier_turns,omitempty"`
}

// TurnSummary is one request of a session. Status is empty while the request
// is still running.
type TurnSummary struct {
	Req       string `json:"req"`
	T         int64  `json:"t"`
	Model     string `json:"model,omitempty"`
	Status    string `json:"status,omitempty"`
	HTTP      int    `json:"http,omitempty"`
	LatencyMs int64  `json:"latency_ms,omitempty"`
	Attempts  int    `json:"attempts,omitempty"`
}

// indexRequest remembers which session req was written to. l.mu must be held.
func (l *Logger) indexRequest(req string, entry link) {
	if req == "" {
		return
	}
	if _, seen := l.reqs[req]; !seen {
		if len(l.reqOrder) >= maxIndexedRequests {
			delete(l.reqs, l.reqOrder[0])
			l.reqOrder = l.reqOrder[1:]
		}
		l.reqOrder = append(l.reqOrder, req)
	}
	l.reqs[req] = link{SID: entry.SID, File: entry.File}
}

// Lookup returns req's log lines and its session's outline.
func (l *Logger) Lookup(req string) (*Detail, error) {
	if l == nil {
		return nil, ErrNotFound
	}
	l.mu.Lock()
	entry, ok := l.reqs[req]
	l.mu.Unlock()
	if !ok {
		return nil, ErrNotFound
	}
	// Lines still queued for the writer belong to the answer.
	l.Flush()
	return l.detailFromFile(req, entry.SID, entry.File)
}

// ValidSessionID reports whether sid has the shape of a session id a caller
// may name: 1 to 64 letters, digits, '_' or '-'. Session files are never
// opened by a path built from it (see LookupInSession).
func ValidSessionID(sid string) bool {
	if sid == "" || len(sid) > 64 {
		return false
	}
	for i := range len(sid) {
		c := sid[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// LookupInSession is Lookup for a request that is not in the request index,
// as after a restart: the caller names the session, and the request is read
// from that session's file. The file is found by walking the log's sessions
// directory for the name a session file has (<time>_<sid>.jsonl); sid never
// becomes part of a path. ErrNotFound when sid is not a session id, no file
// carries it, or the request is not in it.
func (l *Logger) LookupInSession(req, sid string) (*Detail, error) {
	if l == nil || req == "" || !ValidSessionID(sid) {
		return nil, ErrNotFound
	}
	l.Flush()
	rel := l.findSessionFile(sid)
	if rel == "" {
		return nil, ErrNotFound
	}
	return l.detailFromFile(req, sid, rel)
}

// findSessionFile returns the slash-separated path, relative to sessions/, of
// the session file of sid; "" when there is none.
func (l *Logger) findSessionFile(sid string) string {
	suffix := "_" + sid + ".jsonl"
	root := filepath.Join(l.root, sessionsDir)
	found := ""
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || found != "" {
			return nil
		}
		if entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if !strings.HasSuffix(name, suffix) {
			return nil
		}
		// What precedes the suffix is the file's start time, which has no '_':
		// a sid that is the tail of a longer one ("abc" of "s_abc") must not match.
		if prefix := strings.TrimSuffix(name, suffix); prefix == "" || strings.Contains(prefix, "_") {
			return nil
		}
		if rel, err := filepath.Rel(root, path); err == nil {
			found = filepath.ToSlash(rel)
		}
		return nil
	})
	return found
}

// detailFromFile builds the Detail of req from the session file at entryFile
// (slash-separated, relative to sessions/).
func (l *Logger) detailFromFile(req, sid, entryFile string) (*Detail, error) {
	// The path comes from the index or from a directory walk, never from the caller.
	file, err := os.Open(filepath.Join(l.root, sessionsDir, filepath.FromSlash(entryFile)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()

	detail := &Detail{Req: req, SID: sid, File: sessionsDir + "/" + entryFile, Events: []json.RawMessage{}}
	turnAt := make(map[string]int)
	var turns []TurnSummary
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 8<<20)
	for scanner.Scan() {
		var head struct {
			T         int64  `json:"t"`
			Type      string `json:"type"`
			Req       string `json:"req"`
			Model     string `json:"model"`
			Status    string `json:"status"`
			HTTP      int    `json:"http"`
			LatencyMs int64  `json:"latency_ms"`
			Attempts  int    `json:"attempts"`
		}
		raw := scanner.Bytes()
		if json.Unmarshal(raw, &head) != nil {
			continue // a torn line from a crash
		}
		if head.Type == "session" && detail.Session == nil {
			detail.Session = append(json.RawMessage(nil), raw...)
		}
		if head.Req == req {
			detail.Events = append(detail.Events, append(json.RawMessage(nil), raw...))
		}
		switch head.Type {
		case "turn_start":
			turnAt[head.Req] = len(turns)
			turns = append(turns, TurnSummary{Req: head.Req, T: head.T, Model: head.Model})
		case "turn_end":
			if i, ok := turnAt[head.Req]; ok {
				turns[i].Status = head.Status
				turns[i].HTTP = head.HTTP
				turns[i].LatencyMs = head.LatencyMs
				turns[i].Attempts = head.Attempts
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(detail.Events) == 0 {
		return nil, ErrNotFound
	}
	if len(turns) > maxDetailTurns {
		detail.EarlierTurns = len(turns) - maxDetailTurns
		turns = turns[len(turns)-maxDetailTurns:]
	}
	detail.Turns = turns
	return detail, nil
}

// Content is one request's recorded text. Messages mirror the request's
// metadata message lines in order; System is the prompt the request used.
type Content struct {
	Req      string           `json:"req"`
	System   *ContentSystem   `json:"system"`
	Messages []ContentMessage `json:"messages"`
}

// LookupContent returns req's recorded text: ErrNotFound when none was
// written for it or its content file has expired.
func (l *Logger) LookupContent(req string) (*Content, error) {
	if l == nil {
		return nil, ErrNotFound
	}
	l.mu.Lock()
	entry, ok := l.reqs[req]
	l.mu.Unlock()
	if !ok {
		return nil, ErrNotFound
	}
	l.Flush()

	// The request's turn_start names the system prompt it used.
	sha := ""
	err := eachLine(filepath.Join(l.root, sessionsDir, filepath.FromSlash(entry.File)), func(raw []byte) bool {
		var head struct {
			Type      string `json:"type"`
			Req       string `json:"req"`
			SystemSHA string `json:"system_sha"`
		}
		if json.Unmarshal(raw, &head) == nil && head.Type == "turn_start" && head.Req == req {
			sha = head.SystemSHA
			return false
		}
		return true
	})
	if err != nil {
		return nil, err
	}

	content := &Content{Req: req, Messages: []ContentMessage{}}
	err = eachLine(filepath.Join(l.root, sessionsDir, filepath.FromSlash(contentFile(entry.File))), func(raw []byte) bool {
		var line struct {
			Type string `json:"type"`
			Req  string `json:"req"`
			SHA  string `json:"sha"`
		}
		if json.Unmarshal(raw, &line) != nil {
			return true // a torn line from a crash
		}
		switch {
		case line.Type == "system" && sha != "" && line.SHA == sha:
			var system ContentSystem
			if json.Unmarshal(raw, &system) == nil {
				content.System = &system
			}
		case line.Type == "message" && line.Req == req:
			var message ContentMessage
			if json.Unmarshal(raw, &message) == nil {
				content.Messages = append(content.Messages, message)
			}
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	if len(content.Messages) == 0 {
		return nil, ErrNotFound
	}
	return content, nil
}

// eachLine calls fn with each line of path until fn returns false. A missing
// file is ErrNotFound.
func eachLine(path string, fn func(raw []byte) bool) error {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 8<<20)
	for scanner.Scan() {
		if !fn(scanner.Bytes()) {
			return nil
		}
	}
	return scanner.Err()
}

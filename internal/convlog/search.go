package convlog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Search scans the recorded conversation text. It reads the content files
// newest first and stops at a bound, saying which one, so a large log never
// holds the gateway for long.
const (
	// DefaultSearchLimit and MaxSearchLimit bound the hits one search returns.
	DefaultSearchLimit = 50
	MaxSearchLimit     = 200
	// MaxSearchQueryRunes bounds the search text.
	MaxSearchQueryRunes = 200
	// maxSearchFiles and maxSearchBytes bound how much one search reads.
	maxSearchFiles = 2000
	maxSearchBytes = 512 << 20
	// snippetBefore and snippetAfter are the runes of context kept around a match.
	snippetBefore = 60
	snippetAfter  = 100
	// maxCountPerBlock stops counting matches inside one huge block.
	maxCountPerBlock = 999
)

// Search scopes: the text a request sent, or the reply the gateway returned.
const (
	ScopeAll   = ""
	ScopeInput = "input"
	ScopeReply = "reply"
)

// Why a search stopped before it covered everything.
const (
	TruncatedHits    = "hits"    // the hit limit was reached; older text may match too
	TruncatedFiles   = "files"   // more content files than one search reads
	TruncatedBytes   = "bytes"   // more text than one search reads
	TruncatedTimeout = "timeout" // the time allowed ran out
)

// ErrEmptyQuery and ErrQueryTooLong report a search text SearchContent refuses.
var (
	ErrEmptyQuery   = errors.New("search text is empty")
	ErrQueryTooLong = errors.New("search text is too long")
)

// SearchQuery is one search. Q is matched case-insensitively as a substring.
type SearchQuery struct {
	Q     string
	Scope string
	// Since limits the search to text written at or after it; zero means no bound.
	Since time.Time
	Limit int
}

// SearchHit is one block of text that contains the query. Before, Match and
// After are the text around the first match, whitespace flattened to spaces.
type SearchHit struct {
	Req  string `json:"req"`
	SID  string `json:"sid"`
	T    int64  `json:"t"`
	Role string `json:"role"`
	// Reply marks the gateway's reply, as opposed to text the client sent.
	Reply   bool `json:"reply"`
	Partial bool `json:"partial,omitempty"`
	// Message is the message's position in the request, matching the request's
	// message events; Block is the block's position in the message.
	Message   int    `json:"message"`
	Block     int    `json:"block"`
	BlockType string `json:"block_type"`
	Name      string `json:"name,omitempty"`
	Before    string `json:"before"`
	Match     string `json:"match"`
	After     string `json:"after"`
	// Count is how many times the query occurs in the block.
	Count int `json:"count"`
	// Detail reports that the request's metadata is still logged, so its
	// detail can be opened.
	Detail bool `json:"detail"`
}

// SearchResult is what a search found and how far it got.
type SearchResult struct {
	Hits         []SearchHit `json:"hits"`
	ScannedFiles int         `json:"scanned_files"`
	TotalFiles   int         `json:"total_files"`
	ScannedBytes int64       `json:"scanned_bytes"`
	// Truncated is "" when the whole log was searched, else one of the
	// Truncated* constants.
	Truncated string `json:"truncated"`
}

// messageMarker is how a message line spells its type; encode writes no spaces.
var messageMarker = []byte(`"type":"message"`)

type contentFileInfo struct {
	path    string // absolute
	session string // slash-separated session file relative to sessions/
	sid     string
	mod     time.Time
	size    int64
}

// SearchContent finds query text in the recorded conversation content.
func (l *Logger) SearchContent(ctx context.Context, q SearchQuery) (*SearchResult, error) {
	res := &SearchResult{Hits: []SearchHit{}}
	if l == nil {
		return res, nil
	}
	needle := foldRunes(strings.TrimSpace(q.Q))
	if len(needle) == 0 {
		return res, ErrEmptyQuery
	}
	if len(needle) > MaxSearchQueryRunes {
		return res, ErrQueryTooLong
	}
	limit := q.Limit
	switch {
	case limit <= 0:
		limit = DefaultSearchLimit
	case limit > MaxSearchLimit:
		limit = MaxSearchLimit
	}

	// Lines still queued for the writer belong to the search.
	l.Flush()

	files := l.contentFiles(q.Since)
	res.TotalFiles = len(files)
	if len(files) > maxSearchFiles {
		files = files[:maxSearchFiles]
		res.Truncated = TruncatedFiles
	}

	sinceMs := int64(0)
	if !q.Since.IsZero() {
		sinceMs = q.Since.UnixMilli()
	}

	for _, f := range files {
		if err := ctx.Err(); err != nil {
			res.Truncated = TruncatedTimeout
			break
		}
		if res.ScannedBytes >= maxSearchBytes {
			res.Truncated = TruncatedBytes
			break
		}
		hits, stopped := searchFile(ctx, f, needle, q.Scope, sinceMs, limit-len(res.Hits))
		res.ScannedFiles++
		res.ScannedBytes += f.size
		if len(hits) > 0 {
			metaThere := fileExists(filepath.Join(l.root, sessionsDir, filepath.FromSlash(f.session)))
			l.mu.Lock()
			for i := range hits {
				hits[i].Detail = metaThere
				if metaThere {
					l.indexRequest(hits[i].Req, link{SID: f.sid, File: f.session})
				}
			}
			l.mu.Unlock()
			res.Hits = append(res.Hits, hits...)
		}
		if stopped {
			res.Truncated = TruncatedTimeout
			break
		}
		if len(res.Hits) >= limit {
			res.Truncated = TruncatedHits
			break
		}
	}
	sort.SliceStable(res.Hits, func(i, j int) bool { return res.Hits[i].T > res.Hits[j].T })
	return res, nil
}

// contentFiles lists the content files that can hold text at or after since,
// most recently written first.
func (l *Logger) contentFiles(since time.Time) []contentFileInfo {
	sessions := filepath.Join(l.root, sessionsDir)
	var files []contentFileInfo
	_ = filepath.WalkDir(sessions, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(entry.Name(), contentSuffix) {
			return nil
		}
		info, err := entry.Info()
		if err != nil || (!since.IsZero() && info.ModTime().Before(since)) {
			return nil
		}
		rel, err := filepath.Rel(sessions, path)
		if err != nil {
			return nil
		}
		session := strings.TrimSuffix(filepath.ToSlash(rel), contentSuffix) + ".jsonl"
		files = append(files, contentFileInfo{path: path, session: session, sid: sidOf(session), mod: info.ModTime(), size: info.Size()})
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	return files
}

// sidOf names a session by its file: "<day>/<time>_<sid>.jsonl".
func sidOf(session string) string {
	base := session[strings.LastIndex(session, "/")+1:]
	base = strings.TrimSuffix(base, ".jsonl")
	if i := strings.Index(base, "_"); i >= 0 {
		return base[i+1:]
	}
	return base
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// searchFile returns the file's hits, newest message first and each message's
// blocks in order, at most room of them. stopped reports that ctx ended the scan.
func searchFile(ctx context.Context, f contentFileInfo, needle []rune, scope string, sinceMs int64, room int) (hits []SearchHit, stopped bool) {
	if room <= 0 {
		return nil, false
	}
	msgIndex := make(map[string]int) // next message position per request
	var groups [][]SearchHit         // one group per message with hits, oldest first
	kept := 0
	_ = eachLine(f.path, func(raw []byte) bool {
		if ctx.Err() != nil {
			stopped = true
			return false
		}
		// Cheap rejection: only message lines hold text.
		if !bytes.Contains(raw, messageMarker) {
			return true
		}
		var line struct {
			T       int64          `json:"t"`
			Type    string         `json:"type"`
			Req     string         `json:"req"`
			Role    string         `json:"role"`
			Reply   bool           `json:"reply"`
			Partial bool           `json:"partial"`
			Blocks  []ContentBlock `json:"blocks"`
		}
		if json.Unmarshal(raw, &line) != nil || line.Type != "message" {
			return true // a torn line from a crash
		}
		position := msgIndex[line.Req]
		msgIndex[line.Req] = position + 1
		if line.T < sinceMs {
			return true
		}
		if (scope == ScopeInput && line.Reply) || (scope == ScopeReply && !line.Reply) {
			return true
		}
		var group []SearchHit
		for b, block := range line.Blocks {
			start, end, count := foldSearch(block.Text, needle)
			if count == 0 {
				continue
			}
			before, match, after := snippet(block.Text, start, end)
			group = append(group, SearchHit{
				Req: line.Req, SID: f.sid, T: line.T, Role: line.Role, Reply: line.Reply, Partial: line.Partial,
				Message: position, Block: b, BlockType: block.Type, Name: block.Name,
				Before: before, Match: match, After: after, Count: count,
			})
		}
		if len(group) == 0 {
			return true
		}
		groups = append(groups, group)
		kept += len(group)
		// The newest hits are the ones to keep: drop the oldest messages once
		// far more than room hits are held.
		for kept > room*4 && len(groups) > 1 {
			kept -= len(groups[0])
			groups = groups[1:]
		}
		return true
	})
	for i := len(groups) - 1; i >= 0 && len(hits) < room; i-- {
		hits = append(hits, groups[i]...)
	}
	if len(hits) > room {
		hits = hits[:room]
	}
	return hits, stopped
}

// foldRunes lowercases s rune by rune, so offsets in it equal offsets in s.
func foldRunes(s string) []rune {
	out := make([]rune, 0, len(s))
	for _, r := range s {
		out = append(out, unicode.ToLower(r))
	}
	return out
}

// foldSearch finds needle (already folded) in text ignoring case. start and
// end are the byte range of the first match; count is how many matches there
// are, up to maxCountPerBlock. Matches do not overlap.
func foldSearch(text string, needle []rune) (start, end, count int) {
	first := needle[0]
	for i := 0; i < len(text); {
		r, w := utf8.DecodeRuneInString(text[i:])
		if unicode.ToLower(r) != first {
			i += w
			continue
		}
		j, k := i+w, 1
		for k < len(needle) && j < len(text) {
			r2, w2 := utf8.DecodeRuneInString(text[j:])
			if unicode.ToLower(r2) != needle[k] {
				break
			}
			j += w2
			k++
		}
		if k < len(needle) {
			i += w
			continue
		}
		if count == 0 {
			start, end = i, j
		}
		count++
		if count >= maxCountPerBlock {
			return start, end, count
		}
		i = j
	}
	return start, end, count
}

// snippet cuts the text around [start, end) at rune boundaries and turns
// every whitespace rune into a space, so the three parts fit on one line.
func snippet(text string, start, end int) (before, match, after string) {
	b := start
	for n := 0; n < snippetBefore && b > 0; n++ {
		_, w := utf8.DecodeLastRuneInString(text[:b])
		b -= w
	}
	a := end
	for n := 0; n < snippetAfter && a < len(text); n++ {
		_, w := utf8.DecodeRuneInString(text[a:])
		a += w
	}
	before, match, after = flatten(text[b:start]), flatten(text[start:end]), flatten(text[end:a])
	if b > 0 {
		before = "…" + before
	}
	if a < len(text) {
		after += "…"
	}
	return before, match, after
}

func flatten(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

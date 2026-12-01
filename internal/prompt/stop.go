package prompt

import "strings"

// StopFilter enforces OpenAI `stop` sequences on the client side. Quick's cloud
// agent has no stop-sequence option, so matching happens here while text
// streams, before any bytes reach the caller.
type StopFilter struct {
	stops   []string
	maxLen  int
	buf     string
	stopped bool
	matched string
}

// NewStopFilter compiles the caller's stop sequences.
func NewStopFilter(stops []string) *StopFilter {
	clean := make([]string, 0, len(stops))
	maxLen := 0
	for _, stop := range stops {
		if stop == "" {
			continue
		}
		clean = append(clean, stop)
		if len(stop) > maxLen {
			maxLen = len(stop)
		}
	}
	return &StopFilter{stops: clean, maxLen: maxLen}
}

// Feed returns text safe to emit and whether a stop sequence was hit.
func (f *StopFilter) Feed(delta string) (string, bool) {
	if f.stopped {
		return "", true
	}
	if len(f.stops) == 0 || delta == "" {
		return delta, false
	}
	f.buf += delta
	earliest := -1
	matched := ""
	for _, stop := range f.stops {
		if index := strings.Index(f.buf, stop); index >= 0 && (earliest < 0 || index < earliest) {
			earliest, matched = index, stop
		}
	}
	if earliest >= 0 {
		out := f.buf[:earliest]
		f.buf = ""
		f.stopped = true
		f.matched = matched
		return out, true
	}
	hold := 0
	for _, stop := range f.stops {
		if k := partialSuffixMatch(f.buf, stop); k > hold {
			hold = k
		}
	}
	emitLen := len(f.buf) - hold
	if emitLen > 0 {
		out := f.buf[:emitLen]
		f.buf = f.buf[emitLen:]
		return out, false
	}
	return "", false
}

// Matched is the stop sequence that ended the text, "" before a hit.
func (f *StopFilter) Matched() string { return f.matched }

// Flush drains text still held back for a possible partial match.
func (f *StopFilter) Flush() string {
	if f.stopped || f.buf == "" {
		return ""
	}
	out := f.buf
	f.buf = ""
	return out
}

// partialSuffixMatch returns the longest k in (0, len(target)) such that s ends
// with target[:k].
func partialSuffixMatch(s, target string) int {
	maxK := len(target) - 1
	if maxK > len(s) {
		maxK = len(s)
	}
	for k := maxK; k > 0; k-- {
		if strings.HasSuffix(s, target[:k]) {
			return k
		}
	}
	return 0
}

package quick

import (
	"strings"
	"unicode"
)

// Markup Quick's desktop UI renders natively but an API client shows as noise.
const (
	decisionWidget = "<decision question="
	decisionClose  = "</decision>"
	sourcesOpen    = "<sources>"
	sourcesClose   = "</sources>"
	artifactOpen   = "<artifact"
	artifactClose  = "</artifact>"
	// artifactFence fences an artifact's body. A Markdown artifact holds
	// ``` fences of its own, and a fence closes only on one at least as
	// long as its opening, so four backticks keep it whole.
	artifactFence = "````"
)

// Quick annotates every message of a conversation with a marker such as
// "⟨assistant msg-0a1b2c | 2:15 PM⟩", "⟨main | user msg-abc123 | 2:15 PM⟩"
// or "⟨thread msg-abc123 replying to …⟩", and the model imitates them,
// often several in a row. markerLeads are how they start; a marker is at
// most maxMarkerBytes long.
var markerLeads = []string{"⟨assistant ", "⟨user ", "⟨main | assistant ", "⟨main | user ", "⟨thread "}

const maxMarkerBytes = 512

// clientText rewrites Quick's native reply markup for API clients while text
// streams: decision widgets become Markdown lists, <artifact> elements become
// fenced code blocks, memory <sources> blocks and conversation markers
// disappear, and citation brackets such as [@a1b2c3] are dropped. Only markup
// at the start of a prose line is recognized (citations may be anywhere in
// prose), every marker in a row there, and a line left empty by them goes
// with them; literal XML, markers or citations inside fenced code or inline
// code are kept. Text is held back only while it could still begin such
// markup.
//
// Ported from QuickWay's ClientText (see NOTICE); the <sources> rule and the
// thread marker are ours.
type clientText struct {
	pending   string
	lineStart bool
	// stripped is set once markers left the current line: the spaces after
	// them, and the line's break when nothing else is on it, go too.
	stripped bool
	fence    byte // 0 outside fenced code, else the fence character
	fenceLen int
	decision bool
	sources  bool
	// artifactReading buffers an opening <artifact …> tag; artifact streams
	// the element's body as a fenced code block once the tag is known.
	artifactReading bool
	artifact        bool
	// artifactOpening is set once the tag is read but the body's first byte is
	// still awaited, so a leading newline can be dropped before the fence.
	artifactOpening bool
	// artifactNeedsNewline is set when the last body bytes emitted did not end
	// on a line break, so the closing fence starts on its own line.
	artifactNeedsNewline bool
	artifactLang         string
	// inInline and inlineMark track a Markdown code span, where citations are
	// prose, not markup.
	inInline   bool
	inlineMark int
	// dropLeadingNewline removes the line break after a closing artifact tag
	// when it arrives in the next delta.
	dropLeadingNewline bool
	// dropLeadingSpace removes the space after a citation that opened a line
	// and was dropped in the previous delta.
	dropLeadingSpace bool
}

func newClientText() *clientText {
	return &clientText{lineStart: true}
}

// push feeds one delta and returns the text safe to emit. finish drains
// everything still held back.
func (c *clientText) push(text string, finish bool) string {
	c.pending += text
	if c.dropLeadingNewline && c.pending != "" {
		switch {
		case strings.HasPrefix(c.pending, "\r\n"):
			c.pending = c.pending[2:]
		case strings.HasPrefix(c.pending, "\n"):
			c.pending = c.pending[1:]
		}
		c.dropLeadingNewline = false
	}
	var out strings.Builder
	for c.pending != "" {
		if c.artifactReading {
			end := strings.IndexByte(c.pending, '>')
			if end < 0 {
				if finish {
					c.pending = ""
					c.artifactReading = false
				}
				return out.String()
			}
			tag := c.pending[:end+1]
			c.pending = c.pending[end+1:]
			c.artifactReading = false
			if strings.HasSuffix(strings.TrimSpace(tag), "/>") {
				// A self-closing artifact has no body to show; its line goes
				// with it.
				switch {
				case strings.HasPrefix(c.pending, "\r\n"):
					c.pending = c.pending[2:]
				case strings.HasPrefix(c.pending, "\n"):
					c.pending = c.pending[1:]
				default:
					c.dropLeadingNewline = true
				}
				c.lineStart = true
				continue
			}
			c.artifact = true
			c.artifactOpening = true
			c.artifactLang = languageHint(attributeValue(tag, "type"))
			c.lineStart = true
			continue
		}
		if c.artifact && c.artifactOpening {
			if c.pending == "" && !finish {
				return out.String()
			}
			switch {
			case strings.HasPrefix(c.pending, "\r\n"):
				c.pending = c.pending[2:]
			case strings.HasPrefix(c.pending, "\n"):
				c.pending = c.pending[1:]
			}
			out.WriteString(artifactFence + c.artifactLang + "\n")
			c.artifactOpening = false
			c.artifactNeedsNewline = false
			continue
		}
		if c.artifact {
			end := strings.Index(c.pending, artifactClose)
			if end < 0 {
				keep := suffixOfPrefix(c.pending, artifactClose)
				if finish {
					if c.pending != "" {
						out.WriteString(c.pending)
						c.artifactNeedsNewline = !strings.HasSuffix(c.pending, "\n")
					}
					if c.artifactNeedsNewline {
						out.WriteString("\n")
					}
					out.WriteString(artifactFence + "\n")
					c.pending = ""
					c.artifact = false
					c.lineStart = true
					return out.String()
				}
				emitted := c.pending[:len(c.pending)-keep]
				out.WriteString(emitted)
				if emitted != "" {
					c.artifactNeedsNewline = !strings.HasSuffix(emitted, "\n")
				}
				c.pending = c.pending[len(c.pending)-keep:]
				return out.String()
			}
			body := c.pending[:end]
			if body != "" {
				out.WriteString(body)
				c.artifactNeedsNewline = !strings.HasSuffix(body, "\n")
			}
			if c.artifactNeedsNewline {
				out.WriteString("\n")
			}
			out.WriteString(artifactFence + "\n")
			c.pending = c.pending[end+len(artifactClose):]
			switch {
			case strings.HasPrefix(c.pending, "\r\n"):
				c.pending = c.pending[2:]
			case strings.HasPrefix(c.pending, "\n"):
				c.pending = c.pending[1:]
			default:
				c.dropLeadingNewline = true
			}
			c.artifact = false
			c.lineStart = true
			continue
		}
		if c.decision {
			end := strings.Index(c.pending, decisionClose)
			switch {
			case end >= 0:
				end += len(decisionClose)
			case finish:
				end = len(c.pending)
			default:
				return out.String()
			}
			out.WriteString(c.filterComplete(renderDecision(c.pending[:end])))
			c.pending = c.pending[end:]
			c.decision = false
			c.lineStart = false
			continue
		}
		if c.sources {
			end := strings.Index(c.pending, sourcesClose)
			if end < 0 {
				if finish {
					c.pending = ""
					c.sources = false
				}
				return out.String()
			}
			end += len(sourcesClose)
			rest := c.pending[end:]
			if rest == "" && !finish {
				// Wait for the line break so the block leaves no blank line.
				return out.String()
			}
			switch {
			case strings.HasPrefix(rest, "\r\n"):
				end += 2
				c.lineStart = true
			case strings.HasPrefix(rest, "\n"):
				end++
				c.lineStart = true
			default:
				c.lineStart = rest == ""
			}
			c.pending = c.pending[end:]
			c.sources = false
			continue
		}
		if c.lineStart && c.fence == 0 {
			head := strings.TrimLeft(c.pending, " ")
			indent := len(c.pending) - len(head)
			if indent <= 3 || c.stripped {
				end, partial := markerAt(head)
				if end > 0 {
					c.pending = head[end:]
					c.stripped = true
					continue
				}
				if partial && !finish {
					return out.String()
				}
			}
			if c.stripped {
				if head == "" || (!finish && head == "\r") {
					if finish {
						c.pending = ""
					}
					return out.String()
				}
				switch {
				case strings.HasPrefix(head, "\r\n"):
					head = head[2:]
				case strings.HasPrefix(head, "\n"):
					head = head[1:]
				}
				c.pending = head
				c.stripped = false
				continue
			}
		}
		if c.lineStart {
			head := strings.TrimLeft(c.pending, " ")
			indent := len(c.pending) - len(head)
			if indent <= 3 {
				if c.fence == 0 && strings.HasPrefix(head, decisionWidget) {
					c.decision = true
					continue
				}
				if !finish && c.fence == 0 && strings.HasPrefix(decisionWidget, head) {
					return out.String()
				}
				if c.fence == 0 && strings.HasPrefix(head, sourcesOpen) {
					c.sources = true
					continue
				}
				if !finish && c.fence == 0 && strings.HasPrefix(sourcesOpen, head) {
					return out.String()
				}
				if c.fence == 0 && strings.HasPrefix(head, artifactOpen) && artifactTagStart(head[len(artifactOpen):]) {
					c.artifactReading = true
					c.pending = head[len(artifactOpen):]
					c.lineStart = false
					continue
				}
				if !finish && c.fence == 0 && strings.HasPrefix(artifactOpen, head) {
					return out.String()
				}
				if strings.HasPrefix(head, "```") || strings.HasPrefix(head, "~~~") {
					if !finish && !strings.Contains(head, "\n") {
						return out.String()
					}
					ch := head[0]
					count := 0
					for count < len(head) && head[count] == ch {
						count++
					}
					switch {
					case c.fence == 0:
						c.fence, c.fenceLen = ch, count
					case ch == c.fence && count >= c.fenceLen && strings.TrimSpace(firstLine(head[count:])) == "":
						c.fence, c.fenceLen = 0, 0
					}
				} else if !finish && (strings.HasPrefix("```", head) || strings.HasPrefix("~~~", head)) {
					return out.String()
				}
			}
		}
		end := strings.IndexByte(c.pending, '\n')
		if end < 0 {
			end = len(c.pending)
		} else {
			end++
		}
		segment := c.pending[:end]
		filtered, hold := c.filterProse(segment, finish)
		if hold > 0 {
			out.WriteString(filtered)
			c.pending = c.pending[end-hold:]
			if filtered != "" {
				c.lineStart = false
			}
			return out.String()
		}
		out.WriteString(filtered)
		if filtered != "" {
			c.lineStart = filtered[len(filtered)-1] == '\n'
		}
		c.pending = c.pending[end:]
	}
	return out.String()
}

// artifactTagStart reports whether the text after "<artifact" can begin a tag:
// a space, ">" or "/>".
func artifactTagStart(rest string) bool {
	return rest == "" || rest[0] == ' ' || rest[0] == '>' || rest[0] == '/'
}

// suffixOfPrefix is the length of the longest suffix of s that is a prefix of
// whole, so a closing tag split across deltas is held back.
func suffixOfPrefix(s, whole string) int {
	limit := min(len(s), len(whole)-1)
	for n := limit; n > 0; n-- {
		if strings.HasSuffix(s, whole[:n]) {
			return n
		}
	}
	return 0
}

// languageHint turns an artifact's type attribute into a fenced-code info
// word; anything the client might not treat as one word falls back to text.
func languageHint(kind string) string {
	kind = strings.ToLower(strings.TrimSpace(kind))
	var b strings.Builder
	for _, r := range kind {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || strings.ContainsRune("+#._/-", r) {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "text"
	}
	return b.String()
}

func attributeValue(tag, name string) string {
	value, _ := attribute(tag, name)
	return value
}

// citationMax bounds how much of a possible citation is held back.
const citationMax = 96

// filterProse drops citation brackets outside code, tracking inline code
// spans. It returns the text safe to emit and how many bytes at the end of
// segment must stay pending because they could still become a citation.
func (c *clientText) filterProse(segment string, finish bool) (string, int) {
	if c.fence != 0 {
		return segment, 0
	}
	if c.dropLeadingSpace && segment != "" {
		if segment[0] == ' ' {
			segment = segment[1:]
		}
		c.dropLeadingSpace = false
	}
	var b strings.Builder
	atLineStart := c.lineStart
	for i := 0; i < len(segment); {
		ch := segment[i]
		if ch == '`' {
			j := i
			for j < len(segment) && segment[j] == '`' {
				j++
			}
			run := j - i
			if c.inInline {
				if run == c.inlineMark {
					c.inInline, c.inlineMark = false, 0
				}
			} else {
				c.inInline, c.inlineMark = true, run
			}
			b.WriteString(segment[i:j])
			i = j
			continue
		}
		if !c.inInline && ch == '[' {
			if n := citationLen(segment[i:]); n > 0 {
				// Drop spaces that only separated the citation from prose.
				for b.Len() > 0 {
					s := b.String()
					if s[len(s)-1] != ' ' && s[len(s)-1] != '\t' {
						break
					}
					b.Reset()
					b.WriteString(s[:len(s)-1])
				}
				i += n
				// A citation that opened a line does not leave a leading space.
				if atLineStart && b.Len() == 0 {
					if i < len(segment) && segment[i] == ' ' {
						i++
					} else if i == len(segment) {
						c.dropLeadingSpace = true
					}
				}
				continue
			}
		}
		b.WriteByte(ch)
		atLineStart = ch == '\n'
		i++
	}
	out := b.String()
	if finish || c.inInline {
		return out, 0
	}
	// Hold a possible citation start, and trailing spaces that would otherwise
	// remain where a citation is dropped.
	hold := len(out)
	for hold > 0 && (out[hold-1] == ' ' || out[hold-1] == '\t') {
		hold--
	}
	if start := trailingCitationPrefix(out); start >= 0 {
		for start > 0 && (out[start-1] == ' ' || out[start-1] == '\t') {
			start--
		}
		if start < hold {
			hold = start
		}
	}
	if hold < len(out) {
		return out[:hold], len(out) - hold
	}
	return out, 0
}

// filterComplete drops citations from a whole rendered block.
func (c *clientText) filterComplete(text string) string {
	filtered, _ := c.filterProse(text, true)
	return filtered
}

// citationLen matches "[@a1b2c3]" or "[@a1b2c3 @d4e5f6 …]" at the start of s.
func citationLen(s string) int {
	if len(s) < 2 || s[0] != '[' || s[1] != '@' {
		return 0
	}
	i := 2
	for group := 0; group < 16; group++ {
		j := i
		for j < len(s) && j-i < 6 && isLowerHex(s[j]) {
			j++
		}
		if j-i != 6 {
			return 0
		}
		i = j
		if i < len(s) && s[i] == ']' {
			return i + 1
		}
		if i+1 < len(s) && s[i] == ' ' && s[i+1] == '@' {
			i += 2
			continue
		}
		return 0
	}
	return 0
}

// trailingCitationPrefix is the start of a suffix that could still become a
// citation, or -1.
func trailingCitationPrefix(out string) int {
	start := strings.LastIndexByte(out, '[')
	if start < 0 || len(out)-start > citationMax {
		return -1
	}
	if isCitationPrefix(out[start:]) {
		return start
	}
	return -1
}

// isCitationPrefix reports whether t could grow into "…[@hex( @hex)*]".
func isCitationPrefix(t string) bool {
	if t == "[" {
		return true
	}
	if !strings.HasPrefix(t, "[@") || strings.Contains(t, "]") {
		return false
	}
	parts := strings.Split(t[2:], " ")
	for i, part := range parts {
		if i > 0 {
			if part == "" && i == len(parts)-1 {
				continue
			}
			if !strings.HasPrefix(part, "@") {
				return false
			}
			part = part[1:]
		}
		if len(part) > 6 {
			return false
		}
		for k := 0; k < len(part); k++ {
			if !isLowerHex(part[k]) {
				return false
			}
		}
		if i < len(parts)-1 && len(part) != 6 {
			return false
		}
	}
	return true
}

func isLowerHex(ch byte) bool {
	return ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f'
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// filterClientText is complete text as the client filter passes it.
func filterClientText(text string) string {
	return newClientText().push(text, true)
}

// markerAt reports a marker at the start of head: its length, or partial
// while head could still become one.
func markerAt(head string) (end int, partial bool) {
	lead := false
	for _, candidate := range markerLeads {
		lead = lead || strings.HasPrefix(head, candidate)
		partial = partial || strings.HasPrefix(candidate, head)
	}
	if !lead {
		return 0, partial
	}
	closing := strings.IndexAny(head, "⟩\n")
	switch {
	case closing < 0:
		return 0, len(head) <= maxMarkerBytes
	case head[closing] == '\n':
		return 0, false
	}
	end = closing + len("⟩")
	if !isMarker(head[:end]) {
		return 0, false
	}
	return end, false
}

// isMarker matches a whole marker, "⟨[main | ]assistant|user <id> | <detail>
// [| <detail>…]⟩" or "⟨thread <id> replying to <detail>⟩", not prose that
// merely starts the same way.
func isMarker(text string) bool {
	inner, ok := strings.CutPrefix(text, "⟨")
	if !ok || len(text) > maxMarkerBytes {
		return false
	}
	if inner, ok = strings.CutSuffix(inner, "⟩"); !ok {
		return false
	}
	if rest, ok := strings.CutPrefix(inner, "thread "); ok {
		id, detail, ok := strings.Cut(rest, " replying to ")
		return ok && markerID(id) && markerDetail(detail)
	}
	inner = strings.TrimPrefix(inner, "main | ")
	rest, ok := strings.CutPrefix(inner, "assistant ")
	if !ok {
		if rest, ok = strings.CutPrefix(inner, "user "); !ok {
			return false
		}
	}
	fields := strings.Split(rest, " | ")
	if len(fields) < 2 || !markerID(fields[0]) {
		return false
	}
	for _, detail := range fields[1:] {
		if !markerDetail(detail) {
			return false
		}
	}
	return true
}

// markerID is a marker's message id: "msg-" and up to 80 hex digits and
// dashes, or a bare one of 32 to 80 such as a UUID.
func markerID(id string) bool {
	minimum := 32
	if rest, ok := strings.CutPrefix(id, "msg-"); ok {
		id, minimum = rest, 1
	}
	return len(id) >= minimum && len(id) <= 80 && strings.Trim(id, "0123456789abcdefABCDEF-") == ""
}

func markerDetail(detail string) bool {
	return detail != "" && !strings.ContainsAny(detail, "⟨⟩") && !strings.ContainsFunc(detail, unicode.IsControl)
}

func attribute(tag, name string) (string, bool) {
	_, value, ok := strings.Cut(tag, name+"=")
	if !ok || value == "" {
		return "", false
	}
	quote := value[0]
	if quote != '"' && quote != '\'' {
		return "", false
	}
	value = value[1:]
	// A truncated opening tag can still carry a useful plain-text question.
	end := strings.IndexAny(value, string(quote)+"\n<")
	if end < 0 {
		end = len(value)
	}
	return unescapeXML(strings.TrimSpace(value[:end])), true
}

var xmlUnescaper = strings.NewReplacer("&quot;", `"`, "&apos;", "'", "&lt;", "<", "&gt;", ">", "&amp;", "&")

func unescapeXML(text string) string { return xmlUnescaper.Replace(text) }

// renderDecision turns a decision widget into its question and a Markdown
// list of "label: description" options.
func renderDecision(text string) string {
	result, _ := attribute(text, "question")
	rest := text
	for {
		start := strings.Index(rest, "<option")
		if start < 0 {
			break
		}
		rest = rest[start+len("<option"):]
		end := strings.Index(rest, "<option")
		if end < 0 {
			end = len(rest)
		}
		option := rest[:end]
		description, _ := attribute(option, "description")
		label := ""
		if _, body, ok := strings.Cut(option, ">"); ok {
			body, _, _ = strings.Cut(body, "<")
			label = unescapeXML(strings.TrimSpace(body))
		}
		if label != "" || description != "" {
			if result == "" {
				result += "- "
			} else {
				result += "\n- "
			}
			if label == "" {
				result += description
			} else {
				result += label
				if description != "" {
					result += ": " + description
				}
			}
		}
		rest = rest[end:]
	}
	return result
}

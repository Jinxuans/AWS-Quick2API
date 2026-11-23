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
	assistantRef   = "⟨assistant msg-"
	assistantEnd   = "⟩"
)

// clientText rewrites Quick's native reply markup for API clients while text
// streams: decision widgets become Markdown lists, memory <sources> blocks and
// assistant message references disappear. Only markup at the start of a prose
// line is recognized; literal XML inside fenced code or inline prose is kept.
// Text is held back only while it could still begin such markup.
//
// Ported from QuickWay's ClientText (see NOTICE); the <sources> rule is ours.
type clientText struct {
	pending   string
	lineStart bool
	fence     byte // 0 outside fenced code, else the fence character
	fenceLen  int
	decision  bool
	sources   bool
}

func newClientText() *clientText {
	return &clientText{lineStart: true}
}

// push feeds one delta and returns the text safe to emit. finish drains
// everything still held back.
func (c *clientText) push(text string, finish bool) string {
	c.pending += text
	var out strings.Builder
	for c.pending != "" {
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
			out.WriteString(renderDecision(c.pending[:end]))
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
		if c.lineStart {
			head := strings.TrimLeft(c.pending, " ")
			indent := len(c.pending) - len(head)
			if indent <= 3 {
				if c.fence == 0 && strings.HasPrefix(head, assistantRef) {
					if end := strings.Index(head, assistantEnd); end >= 0 {
						end += len(assistantEnd)
						if isNativeReference(head[:end]) {
							c.pending = c.pending[indent+end:]
							c.lineStart = false
							continue
						}
					} else if !finish && !strings.Contains(head, "\n") {
						return out.String()
					}
				}
				if !finish && c.fence == 0 && strings.HasPrefix(assistantRef, head) {
					return out.String()
				}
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
		c.lineStart = c.pending[end-1] == '\n'
		out.WriteString(c.pending[:end])
		c.pending = c.pending[end:]
	}
	return out.String()
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// isNativeReference matches Quick's "⟨assistant msg-<id> | <timestamp>⟩"
// annotation, not prose that merely starts the same way.
func isNativeReference(text string) bool {
	inner, ok := strings.CutPrefix(text, assistantRef)
	if !ok {
		return false
	}
	inner, ok = strings.CutSuffix(inner, assistantEnd)
	if !ok {
		return false
	}
	id, timestamp, ok := strings.Cut(inner, " | ")
	if !ok || id == "" || len(id) > 80 || timestamp == "" || len(timestamp) > 128 {
		return false
	}
	if strings.Trim(id, "0123456789abcdefABCDEF-") != "" {
		return false
	}
	return !strings.ContainsFunc(timestamp, unicode.IsControl)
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

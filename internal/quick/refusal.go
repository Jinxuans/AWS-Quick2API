package quick

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// A session sometimes answers a request that has client tools with a few
// sentences saying the tools are not there ("I can't see the client tools in
// this session"), and the client takes that as the answer: in production a
// reused session returned one as a 200. The preload check (tools.go) covers
// only a session's first turn. When the gateway can still retry the request
// (TurnRequest.RetryRefusal), a refusalCheck holds back the opening of the
// reply's text: one that does not open like a refusal goes out at once; one
// that does is held to the end of the reply, at most maxRefusalChars. A
// finished reply that matches a refusal pattern, made no tool call and sent
// the client nothing yet fails the turn retryably (softRefusalFailure),
// which closes its session; the gateway retries on a fresh one.
const (
	// refusalOpeningChars is the opening judged when no sentence ends sooner.
	refusalOpeningChars = 160
	// maxRefusalChars is the longest reply taken for a refusal.
	maxRefusalChars = 600
	// refusalWindow is how much of a reply the patterns look at, as in
	// aws-quick2api.
	refusalWindow = 560
)

// refusalCheck holds back the text of one reply while it could be a soft
// refusal. Once clear, text passes.
type refusalCheck struct {
	held    string
	suspect bool // the opening reads like a refusal
	clear   bool // the reply is no refusal
	// pattern is what a finished reply matched and chars its length; failed
	// marks a turn failed for it rather than passed on.
	pattern string
	chars   int
	failed  bool
}

// push feeds client text and returns the text to send now. refused reports
// a finished reply that is a soft refusal; its text comes back with it, for
// the caller to drop or pass on.
func (r *refusalCheck) push(text string, finish bool) (out string, refused bool) {
	if r == nil {
		return text, false
	}
	r.held += text
	n := utf8.RuneCountInString(r.held)
	switch {
	case r.clear:
	case n > maxRefusalChars:
		r.clear = true
	case finish:
		r.clear = true
		if r.pattern = matchSoftRefusal(r.held); r.pattern != "" {
			r.chars = n
			refused = true
		}
	case !r.suspect && n < refusalOpeningChars && !strings.ContainsAny(r.held, ".!?。！？\n"):
		return "", false
	case !r.suspect && !refusalOpening(r.held):
		r.clear = true
	default:
		r.suspect = true
		return "", false
	}
	out, r.held = r.held, ""
	return out, refused
}

// standDown clears the reply: it called a tool. Held text goes out with the
// next push.
func (r *refusalCheck) standDown() {
	if r != nil {
		r.clear = true
	}
}

// refusalLeadIn is how a soft refusal tends to open; ours. A reply opening
// this way is held to its end, or to maxRefusalChars, and then judged by the
// patterns.
var refusalLeadIn = regexp.MustCompile(`(?i)^(?:I(?:'m|\s+am)?\s+(?:sorry|afraid|unable|not\s+able)\b|` +
	`I\s+(?:can't|cannot|can\s+not|couldn't|could\s+not|don't|do\s+not|won't|will\s+not)\b|` +
	`I\s+(?:need|have|must|want)\s+to\s+(?:flag|stop|decline|point\s+out|clarify|be\s+(?:clear|honest|transparent|upfront))\b|` +
	`(?:unfortunately|sorry|apologies|regrettably)\b|as\s+an?\s+(?:AI|Amazon|AWS)\b|I(?:'m|\s+am)\s+(?:actually\s+)?(?:Amazon|AWS|Quick)\b|` +
	`抱歉|对不起|很遗憾|遗憾的是|不好意思|我(?:目前|现在|这边|这里)?(?:无法|不能|没有|看不到|找不到|并没有|不会|注意到|需要(?:指出|说明|提醒))|` +
	`需要(?:说明|指出|提醒)|我是\s*(?:Amazon\s*|AWS\s*)?Quick)`)

// clientToolRefusals are ours: replies that name the client tools, as the
// tool routing prompt calls them, and say they are not available.
var clientToolRefusals = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\bI\s+(?:can't|cannot|can\s+not|don't|do\s+not|no\s+longer)\s+(?:see|find|access|reach|use|call|have(?:\s+access\s+to)?)\s+` +
		`(?:the\s+|your\s+|any\s+|those\s+|these\s+)?(?:(?:registered|Quick2API|client(?:-side)?|device|local)\s+)+tools?\b`),
	regexp.MustCompile(`(?i)\b(?:(?:registered|Quick2API|client(?:-side)?|device)\s+)+tools?\s+(?:are|is)(?:\s+not|n't)\s+` +
		`(?:available|accessible|connected|reachable|loaded|registered|visible|exposed)\b`),
	regexp.MustCompile(`(?:看不到|找不到|没有看到|无法(?:使用|调用|访问|看到)|不能(?:使用|调用|访问))(?:任何)?(?:你的|您的|这些|那些)?(?:客户端|本地|设备|Quick2API|已注册的?)(?:的)?工具`),
	regexp.MustCompile(`(?:客户端|本地|设备|Quick2API)(?:的)?工具(?:目前|现在|暂时)?(?:不可用|没有加载|未加载|不可见|无法使用|用不了)`),
}

var (
	toolCallMarkup     = regexp.MustCompile(`(?i)<tool_call>\s*\{`)
	quickWorkspaceLink = regexp.MustCompile(`(?i)qw-file://workspace/`)
)

// refusalOpening reports an opening that reads like a refusal: one leading
// in like one, or already matching a pattern.
func refusalOpening(text string) bool {
	lead := strings.TrimLeft(refusalText(text), "*_#> ")
	return refusalLeadIn.MatchString(lead) || matchSoftRefusal(text) != ""
}

// matchSoftRefusal returns the pattern a reply matches as a soft refusal, ""
// for none. A reply that writes its own <tool_call> JSON is no refusal; one
// that points at Quick's workspace files always is. Only its opening
// refusalWindow characters are looked at, so a long answer discussing, say,
// prompt injection is not taken for one; a reply that only explains how the
// client approves its tools does not trip the no-local-access patterns.
// Ported from aws-quick2api's isLikelySoftRefusal, with our patterns added.
func matchSoftRefusal(text string) string {
	stripped := refusalText(text)
	if stripped == "" || toolCallMarkup.MatchString(stripped) {
		return ""
	}
	if quickWorkspaceLink.MatchString(stripped) {
		return quickWorkspaceLink.String()
	}
	window := stripped
	if utf8.RuneCountInString(window) > refusalWindow {
		window = string([]rune(window)[:refusalWindow])
	}
	guidance := toolApprovalGuidance.MatchString(window)
	for _, patterns := range [][]*regexp.Regexp{softRefusalPatterns, clientToolRefusals} {
		for _, pattern := range patterns {
			if guidance && slices.Contains(directLocalAccess, pattern) {
				continue
			}
			if pattern.MatchString(window) {
				return pattern.String()
			}
		}
	}
	return ""
}

var (
	fencedCode      = regexp.MustCompile("(?s)```.*?```")
	tildeCode       = regexp.MustCompile(`(?s)~~~.*?~~~`)
	openFence       = regexp.MustCompile("(?s)(?:```|~~~).*$")
	inlineCode      = regexp.MustCompile("`[^`\n]+`")
	codeLike        = regexp.MustCompile(`[\s;={}()]|://`)
	cornerQuote     = regexp.MustCompile(`「[^」\n]{4,}」`)
	curlyQuote      = regexp.MustCompile(`“[^”\n]{4,}”`)
	openInlineCode  = regexp.MustCompile("`[^`\n]*$")
	openCodeLike    = regexp.MustCompile(`[\s;={}()<>]`)
	quoteLine       = regexp.MustCompile(`(?m)^[ \t]*>.*$`)
	curlyApostrophe = strings.NewReplacer("’", "'", "‘", "'")
)

// refusalText is a reply as the refusal patterns read it: fenced and
// code-like inline code, quotations and blockquotes masked, so a reply that
// discusses or quotes a refusal is not taken for one, while a short tag such
// as `<tool_call>` inside a real refusal stays; whitespace collapsed and
// curly apostrophes made straight (ours: the patterns spell "can't").
// Ported from aws-quick2api's stripCodeAndQuotesForRefusalCheck.
func refusalText(text string) string {
	out := fencedCode.ReplaceAllString(strings.TrimSpace(text), " ")
	out = tildeCode.ReplaceAllString(out, " ")
	// A fence still open, as when a reply was cut, hides the rest.
	out = openFence.ReplaceAllString(out, " ")
	out = inlineCode.ReplaceAllStringFunc(out, func(span string) string {
		inner := span[1 : len(span)-1]
		if utf8.RuneCountInString(inner) >= 4 {
			if refusalStructuralToken.MatchString(strings.TrimSpace(inner)) {
				return span
			}
			return " "
		}
		if codeLike.MatchString(inner) {
			return " "
		}
		return span
	})
	out = cornerQuote.ReplaceAllString(out, " ")
	out = curlyQuote.ReplaceAllString(out, " ")
	// An inline span still open on the last line hides its rest unless it is
	// a short tag.
	lastLine := strings.LastIndexByte(out, '\n') + 1
	if strings.Count(out[lastLine:], "`")%2 == 1 {
		out = out[:lastLine] + openInlineCode.ReplaceAllStringFunc(out[lastLine:], func(span string) string {
			if utf8.RuneCountInString(span) >= 5 || openCodeLike.MatchString(span[1:]) {
				return " "
			}
			return span
		})
	}
	out = quoteLine.ReplaceAllString(out, " ")
	return curlyApostrophe.Replace(strings.Join(strings.Fields(out), " "))
}

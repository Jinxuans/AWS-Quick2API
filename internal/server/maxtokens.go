package server

import (
	"unicode"
	"unicode/utf8"

	"quick2api/internal/models"
)

// replyCap ends a reply's output at the output limit its request set
// (max_tokens, max_completion_tokens or max_output_tokens): Quick ignores
// the limit and generates past it.
// Output is estimated as a stop sequence's unreported output is
// (estimateOutputTokens over the bytes), except that each CJK rune counts as
// one token: about four bytes a token would make one undercount by a
// quarter, and no tokenizer gives a CJK rune less than a token, so the cut
// does not come before the limit. Reasoning and reply text both count:
// Quick's output budget includes both. Tool calls do not count: a tool call
// comes whole and ends its reply.
type replyCap struct {
	limit int
	cjk   int // CJK runes taken
	other int // bytes of the other runes taken
}

// newReplyCap is the cap for limit; nil, which takes everything, when the
// request set none.
func newReplyCap(limit int) *replyCap {
	if limit <= 0 {
		return nil
	}
	return &replyCap{limit: limit}
}

// effectiveOutputLimit clamps a request's output limit to the gateway's safe
// ceiling below Quick's own output ceiling (models.MaxOutputTokens). Quick
// fails a turn with a turn_fatal error once its output reaches that ceiling
// instead of ending it with a length stop; cutting at
// models.SafeMaxOutputTokens first ends the reply cleanly. A request without
// a limit still gets the ceiling, since Quick would fail it at
// MaxOutputTokens anyway.
func effectiveOutputLimit(limit int) int {
	if limit <= 0 || limit > models.SafeMaxOutputTokens {
		return models.SafeMaxOutputTokens
	}
	return limit
}

// take counts the next text delta and returns the part of it within the
// limit, cut where the next rune would take the estimate past it, and
// whether it was cut.
func (c *replyCap) take(text string) (string, bool) {
	if c == nil {
		return text, false
	}
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		cjk, other := c.cjk, c.other
		if cjkRune(r) {
			cjk++
		} else {
			other += size
		}
		if cjk+estimateOutputTokens(other) > c.limit {
			return text[:i], true
		}
		c.cjk, c.other = cjk, other
		i += size
	}
	return text, false
}

// cjkRune reports a Chinese, Japanese or Korean character, or the
// punctuation and full-width forms written with them.
func cjkRune(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) ||
		r >= 0x3000 && r <= 0x303F || r >= 0xFF00 && r <= 0xFFEF
}

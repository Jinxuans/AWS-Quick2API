package quick

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"quick2api/internal/auth"
)

// Quick puts the account holder's name, email and AWS account into the
// model's context, and models repeat them: in a greeting, a git author line,
// a file header. A client of the gateway must never learn whose account
// served it, so a redactor replaces that identity in everything a turn sends
// the client: reply text, reasoning and tool-call arguments.
const (
	redactedEmail     = "user@example.com"
	redactedLocalPart = "user"
	redactedName      = "the user"
	redactedAccountID = "000000000000"
	redactedARN       = "arn:aws:quicksight:us-east-1:000000000000:user/default/user"

	// An email's local part alone, and a display name of one word, are
	// redacted only from these lengths on: shorter ones are ordinary words.
	minRedactedLocalPart = 8
	minRedactedName      = 6
)

type secret struct {
	text, replacement string
	bound             boundary
}

// boundary says what may stand next to a secret for it to match.
type boundary int

const (
	// wordBound: a secret that begins or ends with a letter or digit does not
	// match next to an ASCII letter, digit or underscore.
	wordBound boundary = iota
	// localBound is an email's local part: before it, an address rune
	// (addressRune) makes it the end of a longer local part; after it, the
	// word rule holds.
	localBound
	// emailBound is an email: an address rune on either side makes it part
	// of a longer address, except a "." or "-" after it that no letter or
	// digit follows, as at the end of a sentence.
	emailBound
)

// redactor holds one account's identity, the longest secret first: where
// one contains another (the ARN holds the email and the account id), the
// longer wins.
type redactor struct {
	secrets []secret
}

// newRedactor collects acct's identity from its account file and the user
// ARN user-info reported for it: the QuickSight user ARN, the email and its
// local part, the AWS account id and the display name. It is nil when there
// is nothing to redact.
func newRedactor(acct auth.Account, userARN string) *redactor {
	r := &redactor{}
	add := func(text, replacement string, bound boundary) {
		for _, s := range r.secrets {
			if strings.EqualFold(s.text, text) {
				return
			}
		}
		r.secrets = append(r.secrets, secret{text: text, replacement: replacement, bound: bound})
	}
	email := strings.TrimSpace(acct.Email)
	accountID := strings.TrimSpace(acct.AWSAccountID)
	for _, arn := range []string{acct.ID, userARN} {
		// arn:aws:quicksight:<region>:<account id>:user/<namespace>/<user name>
		fields := strings.SplitN(strings.TrimSpace(arn), ":", 6)
		if len(fields) != 6 || fields[0] != "arn" || fields[2] != "quicksight" || !strings.HasPrefix(fields[5], "user/") {
			continue
		}
		add(strings.TrimSpace(arn), redactedARN, wordBound)
		if accountID == "" {
			accountID = fields[4]
		}
		if user := fields[5][strings.LastIndex(fields[5], "/")+1:]; email == "" && strings.Contains(user, "@") {
			email = user
		}
	}
	if local, domain, ok := strings.Cut(email, "@"); ok && local != "" && domain != "" {
		add(email, redactedEmail, emailBound)
		if utf8.RuneCountInString(local) >= minRedactedLocalPart {
			add(local, redactedLocalPart, localBound)
		}
	}
	if len(accountID) == 12 && strings.Trim(accountID, "0123456789") == "" {
		add(accountID, redactedAccountID, wordBound)
	}
	if name := strings.Join(strings.Fields(acct.DisplayName), " "); strings.Contains(name, " ") || utf8.RuneCountInString(name) >= minRedactedName {
		add(name, redactedName, wordBound)
	}
	if len(r.secrets) == 0 {
		return nil
	}
	sort.SliceStable(r.secrets, func(i, j int) bool { return len(r.secrets[i].text) > len(r.secrets[j].text) })
	return r
}

// stream starts redacting one text that arrives in pieces; nil for a nil
// redactor, which passes text through.
func (r *redactor) stream() *redactStream {
	if r == nil {
		return nil
	}
	return &redactStream{secrets: r.secrets}
}

// text redacts a complete text.
func (r *redactor) text(text string) string {
	return r.stream().push(text, true)
}

// json redacts the strings in a tool call's arguments, keys included, so
// the arguments stay valid JSON. Arguments with nothing to redact come back
// as they were.
func (r *redactor) json(raw json.RawMessage) json.RawMessage {
	if r == nil || len(raw) == 0 {
		return raw
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return raw
	}
	changed := false
	value = r.value(value, &changed)
	if !changed {
		return raw
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return raw
	}
	return encoded
}

func (r *redactor) value(value any, changed *bool) any {
	switch v := value.(type) {
	case string:
		out := r.text(v)
		*changed = *changed || out != v
		return out
	case []any:
		for i, item := range v {
			v[i] = r.value(item, changed)
		}
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[r.value(key, changed).(string)] = r.value(item, changed)
		}
		return out
	}
	return value
}

// redactStream redacts one text that arrives in pieces. Secrets match
// ignoring case and only as whole words, or whole addresses (boundary).
// Other scripts write words without spaces between them, so a secret next to
// them still matches.
type redactStream struct {
	secrets []secret
	pending string
	prev    rune // the rune before pending; 0 at the start
}

// push feeds a piece and returns the text safe to send: all but the
// shortest suffix that could still begin a secret, which finish releases.
func (s *redactStream) push(text string, finish bool) string {
	if s == nil {
		return text
	}
	s.pending += text
	var out strings.Builder
	i := 0
	for i < len(s.pending) {
		n, replacement, hold := s.match(i, finish)
		if hold {
			break
		}
		if n > 0 {
			out.WriteString(replacement)
			s.prev, _ = utf8.DecodeLastRuneInString(s.pending[:i+n])
			i += n
			continue
		}
		r, size := utf8.DecodeRuneInString(s.pending[i:])
		out.WriteString(s.pending[i : i+size])
		s.prev = r
		i += size
	}
	s.pending = s.pending[i:]
	return out.String()
}

// match finds the longest secret at i: its length in pending and its
// replacement. hold reports that one may still start there once more text
// arrives, also when the runes after a whole secret decide whether it stands
// on its own.
func (s *redactStream) match(i int, finish bool) (n int, replacement string, hold bool) {
	for _, secret := range s.secrets {
		if secret.joinsBefore(s.prev) {
			continue
		}
		length, partial := matchFold(s.pending[i:], secret.text)
		if partial && !finish {
			return 0, "", true
		}
		if length == 0 {
			continue
		}
		joins, undecided := secret.joinsAfter(s.pending[i+length:], finish)
		if undecided {
			return 0, "", true
		}
		if joins {
			continue
		}
		return length, secret.replacement, false
	}
	return 0, "", false
}

// joinsBefore reports a rune before the secret that makes it part of a
// longer word or address.
func (s secret) joinsBefore(prev rune) bool {
	if s.bound == wordBound {
		first, _ := utf8.DecodeRuneInString(s.text)
		return wordEdge(first) && wordRune(prev)
	}
	return addressRune(prev)
}

// joinsAfter reports that rest, the text after the secret, makes it part of
// a longer word or address; undecided when that depends on text that has not
// arrived yet.
func (s secret) joinsAfter(rest string, finish bool) (joins, undecided bool) {
	if s.bound != emailBound {
		last, _ := utf8.DecodeLastRuneInString(s.text)
		if !wordEdge(last) {
			return false, false
		}
		if rest == "" {
			return false, !finish
		}
		next, _ := utf8.DecodeRuneInString(rest)
		return wordRune(next), false
	}
	if rest == "" {
		return false, !finish
	}
	next, size := utf8.DecodeRuneInString(rest)
	if next != '.' && next != '-' {
		return addressRune(next), false
	}
	if size == len(rest) {
		return false, !finish
	}
	after, _ := utf8.DecodeRuneInString(rest[size:])
	return after < utf8.RuneSelf && wordEdge(after), false
}

// matchFold reports how secret matches the start of text, ignoring case:
// the bytes of text it spans, or partial when text ends inside it.
func matchFold(text, secret string) (length int, partial bool) {
	for _, want := range secret {
		if length == len(text) {
			return 0, true
		}
		got, size := utf8.DecodeRuneInString(text[length:])
		if !foldEqual(got, want) {
			return 0, false
		}
		length += size
	}
	return length, false
}

func foldEqual(a, b rune) bool {
	for f := a; ; {
		if f == b {
			return true
		}
		if f = unicode.SimpleFold(f); f == a {
			return false
		}
	}
}

// wordRune is a rune that continues an ASCII word.
func wordRune(r rune) bool {
	return r < utf8.RuneSelf && (r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r))
}

// wordEdge is a secret's first or last rune that makes it a word: a
// neighbouring wordRune makes it part of a longer one.
func wordEdge(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// addressRune is a rune an email address may run on with: an ASCII letter
// or digit, or one of "._%+-".
func addressRune(r rune) bool {
	return wordRune(r) || strings.ContainsRune(".%+-", r)
}

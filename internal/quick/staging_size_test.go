package quick

import (
	"math/rand/v2"
	"strings"
	"testing"
	"unicode/utf8"
)

func encodedLen(t *testing.T, s string) int {
	t.Helper()
	b, err := MarshalAIDPInner(s)
	if err != nil {
		t.Fatal(err)
	}
	return len(b) - len(`""`)
}

// randomBytes mixes what JSON escapes, multi-byte characters, line
// separators and bytes that are not UTF-8: truncated, overlong and surrogate
// sequences among them.
func randomBytes(r *rand.Rand) string {
	pieces := []string{"a", " ", "\n", "\t", "\x00", "\x1f", "\x7f", "\"", "\\", "/", "<", ">", "&", "é", "中", "😀",
		"\u2028", "\u2029", "\ufffd", "\x80", "\xbf", "\xc0\x80", "\xe2\x82", "\xe2", "\xf0\x9f\x98", "\xed\xa0\x80", "\xf4\x90\x80\x80", "\xff"}
	var b strings.Builder
	for range r.IntN(24) {
		if r.IntN(4) == 0 {
			b.WriteByte(byte(r.IntN(256)))
			continue
		}
		b.WriteString(pieces[r.IntN(len(pieces))])
	}
	return b.String()
}

// jsonEscapedLen must measure every string as the encoder writes it: each
// character there is, each byte that is not UTF-8, and texts joined the way
// the planner joins them, after text that ends a character or before text
// that starts with an ASCII byte.
func TestJSONEscapedLenMeasuresLikeTheEncoder(t *testing.T) {
	// Every valid character, 256 at a time: a valid string measures as the
	// sum of its characters, so a block that matches holds no wrong one.
	for start := rune(0); start <= utf8.MaxRune; start += 256 {
		var b strings.Builder
		for r := start; r < start+256 && r <= utf8.MaxRune; r++ {
			if utf8.ValidRune(r) {
				b.WriteRune(r)
			}
		}
		if got, want := jsonEscapedLen(b.String()), encodedLen(t, b.String()); got != want {
			for _, r := range b.String() {
				if got, want := jsonEscapedLen(string(r)), encodedLen(t, string(r)); got != want {
					t.Fatalf("%U measures %d bytes, the encoder writes %d", r, got, want)
				}
			}
			t.Fatalf("characters from %U measure %d bytes, the encoder writes %d", start, got, want)
		}
	}
	for c := 0x80; c <= 0xff; c++ {
		if s := string([]byte{byte(c)}); jsonEscapedLen(s) != encodedLen(t, s) {
			t.Fatalf("byte %#x alone measures %d bytes, the encoder writes %d", c, jsonEscapedLen(s), encodedLen(t, s))
		}
	}
	r := rand.New(rand.NewPCG(3, 4))
	for range 20000 {
		s := randomBytes(r)
		if got, want := jsonEscapedLen(s), encodedLen(t, s); got != want {
			t.Fatalf("%q measures %d bytes, the encoder writes %d", s, got, want)
		}
		valid := strings.ToValidUTF8(randomBytes(r), "?")
		if got, want := jsonEscapedLen(valid)+jsonEscapedLen(s), encodedLen(t, valid+s); got != want {
			t.Fatalf("%q then %q measure %d bytes, the encoder writes %d", valid, s, got, want)
		}
		if got, want := jsonEscapedLen(s)+jsonEscapedLen("\n\n"+valid), encodedLen(t, s+"\n\n"+valid); got != want {
			t.Fatalf("%q then \\n\\n%q measure %d bytes, the encoder writes %d", s, valid, got, want)
		}
	}
}

// The sizer must give the size the encoder gives the whole frame, for every
// effort, with and without attachments, without a custom prompt (null) and
// with one, whatever the prompt and text hold.
func TestFrameSizerMeasuresLikeTheEncoder(t *testing.T) {
	attachment := Attachment{Type: "image", Name: "shot <1>.png", Size: 150000, MimeType: "image/png", AttachmentID: "att-1", Path: "/data/中文/shot.png"}
	r := rand.New(rand.NewPCG(5, 6))
	texts := []string{"", "Hello & \"world\"\n", strings.Repeat("中文\"引号\"\\反斜杠\u2028\n", 3000), "bad \xe2\x82 utf8 \xff"}
	for range 20 {
		texts = append(texts, randomBytes(r))
	}
	for _, attachments := range [][]Attachment{nil, {attachment}, {attachment, attachment, attachment, attachment, attachment}} {
		req := TurnRequest{UserLocale: "zh-CN", AgentMode: "opus_4_6", Attachments: attachments}
		sizer := newFrameSizer(surfaceType, req)
		for _, effort := range []string{"high", "low", ""} {
			for _, prompt := range texts {
				for _, text := range texts {
					for _, with := range []bool{true, false} {
						var sent []Attachment
						if with {
							sent = attachments
						}
						want, err := measureUserMessageInnerBytes(surfaceType, req.UserLocale, req.AgentMode, effort, prompt, text, sent)
						if err != nil {
							t.Fatal(err)
						}
						got, err := sizer.size(effort, with, promptLen(prompt), jsonEscapedLen(text))
						if err != nil || got != want {
							t.Fatalf("effort %q, %d attachments, prompt %.40q, text %.40q: sized %d (%v), the encoder writes %d",
								effort, len(sent), prompt, text, got, err, want)
						}
					}
				}
			}
		}
	}
}

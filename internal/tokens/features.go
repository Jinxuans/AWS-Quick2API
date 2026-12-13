// Package tokens counts the tokens of what a client sends, the way Claude's
// tokenizer splits it. The tokenizer is not published, so the count is a
// linear model over the shapes its merges follow: ASCII words by case and
// length, numbers by digit groups, runs of spaces, line breaks and
// punctuation, and other characters by script. `quick2api calibrate` fits
// the weights by sending texts through Quick and reading the prompt size it
// reports (internal/cli/calibrate.go).
package tokens

import "unicode/utf8"

// The features of a text. A run of ASCII letters and digits is read in parts
// the way identifiers are written: lowercase, Capitalized, ALLCAPS (HTTPServer
// is HTTP and Server) and digits.
const (
	lowerWords        = iota // lowercase parts
	lowerLetters             // their letters
	shortLower               // lowercase parts of up to 3 letters
	longLower                // lowercase parts of 8 letters or more
	capWords                 // capitalized parts
	capLetters               // their letters
	upperWords               // all-caps parts
	upperLetters             // their letters
	numbers                  // digit parts
	digitGroups              // their digits in groups of three
	wordJoins                // boundaries between parts of one run
	gluedWords               // runs not after a space
	singleSpaces             // spaces that stand alone
	spacesBeforeOther        // the ones not followed by a letter
	spaceRuns                // runs of two or more spaces
	spaceRunChars            // their spaces
	newlines                 // line feeds
	newlineRuns              // runs of line feeds and carriage returns
	tabs                     // tabs
	singlePuncts             // other ASCII characters standing alone
	punctRuns                // runs of two or more of them
	punctRunChars            // their characters
	han                      // Chinese characters
	kana                     // Japanese kana
	hangul                   // Korean
	cjkPunct                 // CJK and full-width punctuation
	twoByte                  // other characters by UTF-8 length: accented Latin, Cyrillic, Greek
	threeByte                // symbols, arrows, box drawing, most other scripts
	fourByte                 // emoji
	numFeatures
)

// featureNames name the features in a calibration file.
var featureNames = [numFeatures]string{
	lowerWords: "lower_words", lowerLetters: "lower_letters", shortLower: "short_lower", longLower: "long_lower",
	capWords: "cap_words", capLetters: "cap_letters", upperWords: "upper_words", upperLetters: "upper_letters",
	numbers: "numbers", digitGroups: "digit_groups", wordJoins: "word_joins", gluedWords: "glued_words",
	singleSpaces: "single_spaces", spacesBeforeOther: "spaces_before_other", spaceRuns: "space_runs", spaceRunChars: "space_run_chars",
	newlines: "newlines", newlineRuns: "newline_runs", tabs: "tabs",
	singlePuncts: "single_puncts", punctRuns: "punct_runs", punctRunChars: "punct_run_chars",
	han: "han", kana: "kana", hangul: "hangul", cjkPunct: "cjk_punct",
	twoByte: "two_byte", threeByte: "three_byte", fourByte: "four_byte",
}

// features counts the shapes of text.
func features(text string) (f [numFeatures]float64) {
	afterSpace := false
	for i := 0; i < len(text); {
		c := text[i]
		j := i + 1
		switch {
		case isAlnum(c):
			for j < len(text) && isAlnum(text[j]) {
				j++
			}
			if !afterSpace {
				f[gluedWords]++
			}
			addWord(&f, text[i:j])
		case c == ' ':
			for j < len(text) && text[j] == ' ' {
				j++
			}
			if j-i == 1 {
				f[singleSpaces]++
				if j == len(text) || !isLetter(text[j]) {
					f[spacesBeforeOther]++
				}
			} else {
				f[spaceRuns]++
				f[spaceRunChars] += float64(j - i)
			}
		case c == '\n' || c == '\r':
			if c == '\n' {
				f[newlines]++
			}
			for j < len(text) && (text[j] == '\n' || text[j] == '\r') {
				if text[j] == '\n' {
					f[newlines]++
				}
				j++
			}
			f[newlineRuns]++
		case c == '\t':
			f[tabs]++
		case c < utf8.RuneSelf:
			for j < len(text) && isPunct(text[j]) {
				j++
			}
			if j-i == 1 {
				f[singlePuncts]++
			} else {
				f[punctRuns]++
				f[punctRunChars] += float64(j - i)
			}
		default:
			r, size := utf8.DecodeRuneInString(text[i:])
			j = i + size
			f[script(r)]++
		}
		afterSpace = c == ' '
		i = j
	}
	return f
}

// addWord counts the parts of one run of ASCII letters and digits.
func addWord(f *[numFeatures]float64, word string) {
	parts := 0
	for i := 0; i < len(word); parts++ {
		j := i + 1
		switch c := word[i]; {
		case isDigit(c):
			for j < len(word) && isDigit(word[j]) {
				j++
			}
			f[numbers]++
			f[digitGroups] += float64((j - i + 2) / 3)
		case isLower(c):
			for j < len(word) && isLower(word[j]) {
				j++
			}
			f[lowerWords]++
			f[lowerLetters] += float64(j - i)
			if j-i <= 3 {
				f[shortLower]++
			}
			if j-i >= 8 {
				f[longLower]++
			}
		default:
			for j < len(word) && isUpper(word[j]) {
				j++
			}
			lowerNext := j < len(word) && isLower(word[j])
			if j-i == 1 && lowerNext {
				for j < len(word) && isLower(word[j]) {
					j++
				}
				f[capWords]++
				f[capLetters] += float64(j - i)
				break
			}
			if lowerNext {
				j-- // the last capital starts the next part
			}
			f[upperWords]++
			f[upperLetters] += float64(j - i)
		}
		i = j
	}
	f[wordJoins] += float64(parts - 1)
}

// script is the feature of a non-ASCII character.
func script(r rune) int {
	switch {
	case r >= 0x4E00 && r <= 0x9FFF, r >= 0x3400 && r <= 0x4DBF, r >= 0xF900 && r <= 0xFAFF, r >= 0x20000 && r <= 0x3FFFF:
		return han
	case r >= 0x3040 && r <= 0x30FF, r >= 0x31F0 && r <= 0x31FF:
		return kana
	case r >= 0xAC00 && r <= 0xD7AF, r >= 0x1100 && r <= 0x11FF, r >= 0x3130 && r <= 0x318F:
		return hangul
	case r >= 0x3000 && r <= 0x303F, r >= 0xFF00 && r <= 0xFFEF:
		return cjkPunct
	}
	switch utf8.RuneLen(r) {
	case 2:
		return twoByte
	case 3:
		return threeByte
	}
	return fourByte
}

func isDigit(c byte) bool  { return c >= '0' && c <= '9' }
func isLower(c byte) bool  { return c >= 'a' && c <= 'z' }
func isUpper(c byte) bool  { return c >= 'A' && c <= 'Z' }
func isLetter(c byte) bool { return isLower(c) || isUpper(c) }
func isAlnum(c byte) bool  { return isLetter(c) || isDigit(c) }

// isPunct reports an ASCII character that is no letter, digit, space, tab or
// line break.
func isPunct(c byte) bool {
	return c < utf8.RuneSelf && !isAlnum(c) && c != ' ' && c != '\n' && c != '\r' && c != '\t'
}

package quick

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// filterSplits runs source through the filter split at every UTF-8 boundary,
// and once rune by rune, requiring the same output every time.
func filterSplits(t *testing.T, source, want string) {
	t.Helper()
	for split := range len(source) + 1 {
		if split < len(source) && !utf8.RuneStart(source[split]) {
			continue
		}
		c := newClientText()
		got := c.push(source[:split], false) + c.push(source[split:], false) + c.push("", true)
		if got != want {
			t.Fatalf("split=%d\n got: %q\nwant: %q", split, got, want)
		}
	}
	c := newClientText()
	var got strings.Builder
	for _, r := range source {
		got.WriteString(c.push(string(r), false))
	}
	got.WriteString(c.push("", true))
	if got.String() != want {
		t.Fatalf("rune by rune\n got: %q\nwant: %q", got.String(), want)
	}
}

func TestClientTextRemovesSourcesBlocks(t *testing.T) {
	filterSplits(t, "Done.\n<sources>\n</sources>\n", "Done.\n")
	filterSplits(t, "Done.\n<sources>\n[label](mem://abc)\n</sources>", "Done.\n")
	filterSplits(t, "A\n<sources></sources>\nB", "A\nB")
}

func TestClientTextRemovesNativeAssistantReferences(t *testing.T) {
	reference := "⟨assistant msg-451195ca-c1 | Thu. 12 Nov 2026, 3:11 PM CST⟩"
	source := "Implementing now.\n" + reference + "\nDone.\n```text\n" + reference + "\n```\nInline " + reference
	filterSplits(t, source, "Implementing now.\nDone.\n```text\n"+reference+"\n```\nInline "+reference)
	for _, prose := range []string{
		"⟨assistant msg-not-an-id | example⟩", "⟨assistant add | example⟩", "⟨assistant msg-abc⟩",
		"⟨user thinks⟩", "⟨thread safety⟩", "⟨thread msg-abc⟩", "⟨main | x⟩", "⟨user msg-abc | ⟩",
	} {
		if isMarker(prose) {
			t.Errorf("prose that only looks like a marker was matched: %q", prose)
		}
	}
}

// Every form of Quick's conversation markers leaves a line's start: a line
// of markers goes with its break, markers before text go with the spaces
// after them, a marker inside a line stays.
func TestClientTextRemovesEveryMarkerForm(t *testing.T) {
	for _, marker := range []string{
		"⟨assistant msg-0a1b2c | 2:15 PM⟩",
		"⟨main | user msg-abc123 | 2:15 PM⟩",
		"⟨user msg-a6c227afbf13d4b272139ad82cd32603 | Fri. 11 Dec 2026, 4:29 PM UTC | via desktop⟩",
		"⟨user ac2d6968-b3ab-4ece-a8fe-2cd7edad70df | Sat. 12 Dec 2026, 12:29 AM CST | via desktop (windows) · SomeDevice⟩",
		"⟨thread msg-abc123 replying to user msg-def456 | 2:15 PM⟩",
	} {
		source := "Before.\n" + marker + "\n" + marker + " " + marker + "\r\n" + marker + marker + "  After " + marker + "\n"
		filterSplits(t, source, "Before.\nAfter "+marker+"\n")
	}
}

// QuickWay's cases: markers in a row, the main variants, CRLF, and complete
// text cleaned at once.
func TestClientTextRemovesRepeatedAndVariantMarkers(t *testing.T) {
	first := "⟨assistant msg-c64c6ead-c12 | Thu. 12 Nov 2026, 11:44 PM CST⟩"
	second := "⟨assistant msg-c64c6ead-c13 | Thu. 12 Nov 2026, 11:44 PM CST⟩"
	user := "⟨user 15b50d80-5cf3-4cf9-8c08-c7f4f5d11af4 | Fri. 13 Nov 2026, 12:01 AM CST | via desktop (windows) · QuickWay_API_session⟩"
	mainRef := "⟨main | assistant msg-abc123 | 2:15 PM⟩"
	filterSplits(t, first+second+"同意。\n"+mainRef+" "+user+"\r\nDone.\n"+first, "同意。\nDone.\n")
	for source, want := range map[string]string{
		first + second + "\n":                 "",
		"  " + first + "\n\n" + second + "Hi": "\nHi",
		"⟨user thinks⟩ so":                    "⟨user thinks⟩ so",
	} {
		if got := filterClientText(source); got != want {
			t.Errorf("filterClientText(%q) = %q, want %q", source, got, want)
		}
	}
}

// Prose that merely starts like a marker streams through unchanged, held
// back no longer than it could still be one.
func TestClientTextKeepsProseThatLooksLikeMarkers(t *testing.T) {
	for _, prose := range []string{
		"⟨user thinks⟩ so\n",
		"⟨thread safety⟩ matters\n",
		"⟨assistant msg-abc⟩ has no details\n",
		"⟨assistant msg-not-an-id | example⟩\n",
		"⟨main | x⟩ y\n",
		"⟨ angle brackets ⟩\n",
		"⟨user msg-1 | spans\nlines⟩\n",
		"    ⟨assistant msg-0a1b2c | 2:15 PM⟩ indented as code\n",
		"⟨user " + strings.Repeat("a", maxMarkerBytes) + "⟩\n",
	} {
		filterSplits(t, prose, prose)
	}
	c := newClientText()
	if got := c.push("⟨user "+strings.Repeat("a", maxMarkerBytes), false); got == "" {
		t.Fatal("a line longer than any marker must not be held back")
	}
}

func TestClientTextRendersDecisionWidgets(t *testing.T) {
	source := "Hello\n<decision question=\"接下来？\">\n<option description=\"运行测试\">检查</option>\n</decision>\nDone"
	filterSplits(t, source, "Hello\n接下来？\n- 检查: 运行测试\nDone")

	c := newClientText()
	got := c.push("<decision question=\"接下来\n<option description=\"检查\">继续</option>\n<option description=\"测试", true)
	if want := "接下来\n- 继续: 检查\n- 测试"; got != want {
		t.Fatalf("truncated widget\n got: %q\nwant: %q", got, want)
	}
}

func TestClientTextKeepsLiteralMarkup(t *testing.T) {
	source := "Use `<decision question=\"x\">` and `<sources>`\n" +
		"```xml\n<decision question=\"x\">\n<option>yes</option>\n</decision>\n<sources>\n</sources>\n```\n" +
		"<decision question=\"Actual\"></decision>"
	want := strings.Replace(source, "<decision question=\"Actual\"></decision>", "Actual", 1)
	filterSplits(t, source, want)
}

func TestReplyKeepsGeneratedTextResemblingUsageNotice(t *testing.T) {
	for _, tc := range []struct {
		name   string
		suffix string
		usage  bool
	}{
		{name: "notice within longer reply", suffix: " This is an example."},
		{name: "generated reply with usage", usage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := newReplyTranslator("smart", "", nil, nil, nil)
			text := usageLimitNotice + tc.suffix
			frames := []inbound{{kind: "text_delta", payload: map[string]any{"delta": usageLimitNotice}}}
			if tc.usage {
				frames = append(frames, inbound{kind: "turn_usage", payload: map[string]any{"output_tokens": 16}})
			}
			frames = append(frames, inbound{kind: "message_complete", payload: map[string]any{"text": text}})
			var streamed strings.Builder
			for _, frame := range frames {
				events, _, err := tr.ingest(frame)
				if err != nil {
					t.Fatalf("ingest %s: %v", frame.kind, err)
				}
				for _, event := range events {
					streamed.WriteString(event.Text)
				}
			}
			if streamed.String() != text {
				t.Fatalf("got %q, want %q", streamed.String(), text)
			}
		})
	}
}

func TestReplyKeepsRawTextForSnapshotsAndFilteredTextForHistory(t *testing.T) {
	raw := "Answer.\n<sources>\n</sources>"
	tr := newReplyTranslator("smart", "", nil, nil, nil)
	var streamed strings.Builder
	for _, ev := range []inbound{
		{kind: "text_delta", payload: map[string]any{"delta": raw}},
		{kind: "message_complete", payload: map[string]any{"text": raw}},
	} {
		events, _, err := tr.ingest(ev)
		if err != nil {
			t.Fatalf("ingest %s: %v", ev.kind, err)
		}
		for _, out := range events {
			streamed.WriteString(out.Text)
		}
	}
	if streamed.String() != "Answer.\n" {
		t.Fatalf("client saw %q", streamed.String())
	}
	if tr.textSeen() != raw {
		t.Fatalf("raw text lost: %q", tr.textSeen())
	}
	blocks := tr.blocks()
	if len(blocks) != 1 || blocks[0].Text != streamed.String() {
		t.Fatalf("history must equal what the client received: %+v", blocks)
	}
}

// filterByteSplits is filterSplits without the rune-boundary concession: the
// stream may split a UTF-8 sequence, and the result must still be identical.
func filterByteSplits(t *testing.T, source, want string) {
	t.Helper()
	for split := range len(source) + 1 {
		c := newClientText()
		got := c.push(source[:split], false) + c.push(source[split:], false) + c.push("", true)
		if got != want {
			t.Fatalf("byte split=%d\n got: %q\nwant: %q", split, got, want)
		}
	}
}

// Quick's <artifact> blocks become fenced code with the type as the language
// hint; a self-closing one leaves nothing. The fence has four backticks, so a
// ``` block inside a Markdown artifact neither closes it early nor opens a
// block that swallows the rest of the reply.
func TestClientTextRendersArtifactsAsFences(t *testing.T) {
	filterByteSplits(t, "Before\n<artifact type=\"html\">\n<b>hi</b>\n</artifact>\nAfter",
		"Before\n````html\n<b>hi</b>\n````\nAfter")
	filterByteSplits(t, `<artifact type="text/html"><p>x</p></artifact>`,
		"````text/html\n<p>x</p>\n````\n")
	filterByteSplits(t, "<artifact type=\"image\" src=\"x\" />\nAfter", "After")
	filterByteSplits(t, "<artifact>\nplain\n</artifact>", "````text\nplain\n````\n")
	filterByteSplits(t, "<artifact type=\"markdown\">\n# Notes\n```go\nx := 1\n```\n</artifact>\nAfter [@a1b2c3]",
		"````markdown\n# Notes\n```go\nx := 1\n```\n````\nAfter")
	// Only a line that starts the tag is markup; prose mentioning it stays.
	filterByteSplits(t, "Use <artifact type=\"html\"> in your reply.\n", "Use <artifact type=\"html\"> in your reply.\n")
	// Inside a fence it is code, not markup.
	filterSplits(t, "```\n<artifact type=\"html\">\nbody\n</artifact>\n```", "```\n<artifact type=\"html\">\nbody\n</artifact>\n```")
}

// Hex citation brackets disappear from prose, but not from code spans/fences.
func TestClientTextDropsCitationBrackets(t *testing.T) {
	filterByteSplits(t, "See [@a1b2c3].", "See.")
	filterByteSplits(t, "One [@a1b2c3 @d4e5f6] two", "One two")
	filterByteSplits(t, "[@a1b2c3] starts the line", "starts the line")
	filterByteSplits(t, "`[@a1b2c3]` stays", "`[@a1b2c3]` stays")
	filterSplits(t, "```\n[@a1b2c3]\n```", "```\n[@a1b2c3]\n```")
	// Near misses are prose, not citations.
	for _, source := range []string{"[@A1B2C3]", "[@a1b2c]", "[@xyz123]", "[@a1b2c3 x]"} {
		if got := filterClientText(source); got != source {
			t.Errorf("filterClientText(%q) = %q, want it unchanged", source, got)
		}
	}
}

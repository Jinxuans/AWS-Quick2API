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
	filterSplits(t, source, strings.Replace(source, reference, "", 1))
	if isNativeReference("⟨assistant msg-not-an-id | example⟩") {
		t.Fatal("prose that only looks like a reference was matched")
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
			tr := newReplyTranslator("smart", "", nil)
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
	tr := newReplyTranslator("smart", "", nil)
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

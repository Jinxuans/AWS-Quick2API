package prompts

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The wording lives in this package only. A string literal elsewhere that
// carries one of these markers is a second copy: the two drift apart, and
// nobody reading one of them knows the other exists. Each marker identifies a
// piece of wording the gateway adds to what the model reads.
//
// Not listed, on purpose: text the gateway only recognises (the markers of a
// client's side-channel requests, Quick's reply markup), log lines and API
// errors.
var wordingMarkers = []string{
	"[Direct API Mode]",
	"[Tool Choice",
	"[Output Format]",
	"[client user update]",
	"[Client:",
	"# Client interface",
	"# Client tool routing",
	"# Identity\n",
	"Part %d of",
	"<system-reminder>",
	"</system-reminder>",
	"[image attached earlier",
	"[image omitted]",
	"Continue responding to the latest",
	"[Summary of the earlier",
	"[unreadable ",
	"[non-text tool output",
	"[document omitted",
	"[document: ",
	"[Search result",
	"[The tool returned",
	"Attached files for this conversation",
}

// Short enough to occur in ordinary text, so only an exact match counts.
var wordingExact = []string{"Continue."}

func TestNoPromptWordingOutsideThisPackage(t *testing.T) {
	fset := token.NewFileSet()
	scanned := 0
	for _, root := range []string{"..", filepath.Join("..", "..", "cmd")} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if path == filepath.Join("..", "prompts") || d.Name() == "webui" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			file, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			scanned++
			ast.Inspect(file, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				value, err := strconv.Unquote(lit.Value)
				if err != nil {
					return true
				}
				where := fset.Position(lit.Pos())
				for _, marker := range wordingMarkers {
					if strings.Contains(value, marker) {
						t.Errorf("%s: a string literal holds prompt wording (%q); move it to internal/prompts", where, marker)
					}
				}
				for _, exact := range wordingExact {
					if value == exact {
						t.Errorf("%s: the literal %q is prompt wording; use prompts.Continue", where, exact)
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// A scan that found no files would pass for the wrong reason.
	if scanned < 30 {
		t.Fatalf("only %d Go files scanned; the walk root is wrong", scanned)
	}
}

// Every package uses this one, so it must not import any of them back.
func TestPromptsImportsNothingFromTheModule(t *testing.T) {
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no sources found: %v", err)
	}
	for _, path := range files {
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range file.Imports {
			if strings.HasPrefix(strings.Trim(spec.Path.Value, `"`), "quick2api/") {
				t.Errorf("%s imports %s", path, spec.Path.Value)
			}
		}
	}
}

// A system or developer message in the middle of a conversation is marked
// with a plain label; the gateway must never write the client's
// <system-reminder> tags into what the model reads.
func TestReminderUsesAPlainLabelNotTheClientTag(t *testing.T) {
	got := Reminder("be brief")
	if strings.Contains(got, ReminderOpen) || strings.Contains(got, ReminderClose) {
		t.Fatalf("Reminder = %q writes the client's reminder tags", got)
	}
	if !strings.HasPrefix(got, "[Client system note]\n") || !strings.Contains(got, "be brief") {
		t.Fatalf("Reminder = %q", got)
	}
}

func TestPartLabelNamesEachKind(t *testing.T) {
	labels := map[string]bool{}
	for _, kind := range []string{"reference", "attachments", "conversation"} {
		label := PartLabel(kind)
		if label == "" || labels[label] {
			t.Fatalf("kind %q: label %q is empty or repeats another", kind, label)
		}
		labels[label] = true
	}
	if PartLabel("anything else") != PartLabel("conversation") {
		t.Fatal("an unknown kind is part of the conversation")
	}
}

func TestPartHeadersCarryTheirNumbers(t *testing.T) {
	staged := StagedPartHeader(3, 7, PartLabel("reference"))
	final := FinalPartHeader(7, 7)
	for _, h := range []string{staged, final} {
		if !strings.HasSuffix(h, "\n\n") {
			t.Errorf("a header ends the line and leaves a blank one before the body: %q", h)
		}
	}
	if !strings.HasPrefix(staged, "Part 3 of 7 (reference notes)") || !strings.HasPrefix(final, "Part 7 of 7 (final part)") {
		t.Fatalf("staged %q, final %q", staged, final)
	}
}

// The search result is a block of its own: the title is trimmed and optional,
// the source optional, and it ends on a line break.
func TestSearchResultRendering(t *testing.T) {
	for _, c := range []struct{ title, source, body, want string }{
		{" T ", "src", "one\ntwo", "[Search result: T (src)]\none\ntwo\n"},
		{"", "", "b", "[Search result]\nb\n"},
		{"  ", "src", "b", "[Search result (src)]\nb\n"},
		{"T", "", "b", "[Search result: T]\nb\n"},
	} {
		if got := SearchResult(c.title, c.source, c.body); got != c.want {
			t.Errorf("SearchResult(%q, %q, %q) = %q, want %q", c.title, c.source, c.body, got, c.want)
		}
	}
}

// A tool's image and a tool's file are told apart in the note the model reads.
func TestToolFileNotesTellImagesFromFiles(t *testing.T) {
	image := ToolFileSaved(false, "image/png", 1234, "/p/a.png")
	file := ToolFileSaved(true, "application/pdf", 99, "/p/b.pdf")
	for _, c := range []struct {
		got   string
		parts []string
	}{
		{image, []string{"an image", "image/png", "1234 bytes", "/p/a.png", "View"}},
		{file, []string{"a file", "application/pdf", "99 bytes", "/p/b.pdf", "Read"}},
		{ToolFileUndelivered(false, "upload failed"), []string{"an image", "upload failed"}},
		{ToolFileUndelivered(true, "too big"), []string{"a file", "too big"}},
	} {
		for _, part := range c.parts {
			if !strings.Contains(c.got, part) {
				t.Errorf("%q lacks %q", c.got, part)
			}
		}
	}
	if strings.Contains(image, "a file") || strings.Contains(file, "an image") {
		t.Errorf("an image note speaks of a file or the reverse:\n%q\n%q", image, file)
	}
}

func TestAttachmentsNotDeliveredCountsAndLists(t *testing.T) {
	got := AttachmentsNotDelivered([]string{"a.png: bad", "b.pdf: worse"})
	for _, part := range []string{"2 attachment(s)", "a.png: bad; b.pdf: worse"} {
		if !strings.Contains(got, part) {
			t.Errorf("%q lacks %q", got, part)
		}
	}
}

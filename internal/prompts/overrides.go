package prompts

import (
	"strings"
	"sync/atomic"
)

// Editable prompt ids. Each names one group of wording an administrator can
// override from the console; the same id is the key in the overrides file.
const (
	IDClientPresentation = "client_presentation"
	IDExtraNote          = "extra_note"
	IDStagingDirective   = "staging_directive"
	IDStagingFallback    = "staging_fallback"
	IDStagingCompact     = "staging_compact"
)

// Categories of a Catalog group.
const (
	CategoryEditable = "editable"
	CategoryProtocol = "protocol"
)

// Editable describes one prompt group an administrator may override.
type Editable struct {
	ID string
	// Default is the built-in wording, trimmed for display and comparison.
	Default string
	// MaxLen is the longest override in characters (runes).
	MaxLen int
}

var editablePrompts = []struct {
	id, def string
	maxLen  int
}{
	{IDClientPresentation, ClientPresentation, 4000},
	{IDExtraNote, "", 1000},
	{IDStagingDirective, StagingDirective, 2000},
	{IDStagingFallback, StagingFallback, 2000},
	{IDStagingCompact, StagingCompact, 2000},
}

// EditablePrompts lists the overridable groups in catalog order.
func EditablePrompts() []Editable {
	out := make([]Editable, 0, len(editablePrompts))
	for _, e := range editablePrompts {
		out = append(out, Editable{ID: e.id, Default: strings.TrimSpace(e.def), MaxLen: e.maxLen})
	}
	return out
}

// LookupEditable finds an overridable group by id.
func LookupEditable(id string) (Editable, bool) {
	for _, e := range editablePrompts {
		if e.id == id {
			return Editable{ID: e.id, Default: strings.TrimSpace(e.def), MaxLen: e.maxLen}, true
		}
	}
	return Editable{}, false
}

// Active is the wording in effect for the overridable groups. A turn reads
// one snapshot with Current, so saving an override mid-turn cannot mix old
// and new text in the same prompt.
type Active struct {
	ClientPresentation string
	ExtraNote          string
	StagingDirective   string
	StagingFallback    string
	StagingCompact     string
}

func defaultActive() Active {
	return Active{
		ClientPresentation: ClientPresentation,
		StagingDirective:   StagingDirective,
		StagingFallback:    StagingFallback,
		StagingCompact:     StagingCompact,
	}
}

var activePrompts atomic.Pointer[Active]

// Current returns the wording in effect: the built-in defaults with the
// administrator's overrides applied.
func Current() Active {
	if p := activePrompts.Load(); p != nil {
		return *p
	}
	return defaultActive()
}

// SetOverrides installs the administrator's overrides keyed by editable id.
// A nil or empty map restores every built-in default. Values are trimmed; an
// empty value, an unknown id or a value equal to the built-in default leaves
// that group at its default. An override keeps the default's surrounding
// whitespace (the leading and trailing line breaks prompt assembly relies on
// to separate sections).
func SetOverrides(overrides map[string]string) {
	next := defaultActive()
	for _, e := range editablePrompts {
		text := strings.TrimSpace(overrides[e.id])
		if text == "" || text == strings.TrimSpace(e.def) {
			continue
		}
		switch e.id {
		case IDClientPresentation:
			next.ClientPresentation = shaped(e.def, text)
		case IDExtraNote:
			next.ExtraNote = text
		case IDStagingDirective:
			next.StagingDirective = shaped(e.def, text)
		case IDStagingFallback:
			next.StagingFallback = shaped(e.def, text)
		case IDStagingCompact:
			next.StagingCompact = shaped(e.def, text)
		}
	}
	activePrompts.Store(&next)
}

// shaped puts the default's leading and trailing whitespace around text.
func shaped(def, text string) string {
	lead := def[:len(def)-len(strings.TrimLeft(def, " \t\r\n"))]
	trail := def[len(strings.TrimRight(def, " \t\r\n")):]
	return lead + text + trail
}

// Group is one entry of the prompt inspector: a piece of wording the gateway
// adds to what the model reads, with a sample render when the exact text
// depends on the request.
type Group struct {
	ID       string
	Category string
	// Text is the wording in effect (for protocol groups, a sample render).
	Text string
	// Default is the built-in wording of an editable group.
	Default string
	// MaxLen is the longest override of an editable group in characters.
	MaxLen int
}

// Catalog returns every prompt group in display order: the overridable
// groups first, then the protocol wording shown for reference.
func Catalog() []Group {
	cur := Current()
	text := map[string]string{
		IDClientPresentation: strings.TrimSpace(cur.ClientPresentation),
		IDExtraNote:          cur.ExtraNote,
		IDStagingDirective:   strings.TrimSpace(cur.StagingDirective),
		IDStagingFallback:    strings.TrimSpace(cur.StagingFallback),
		IDStagingCompact:     strings.TrimSpace(cur.StagingCompact),
	}
	out := make([]Group, 0, len(editablePrompts)+7)
	for _, e := range editablePrompts {
		out = append(out, Group{
			ID: e.id, Category: CategoryEditable, Text: text[e.id],
			Default: strings.TrimSpace(e.def), MaxLen: e.maxLen,
		})
	}
	out = append(out,
		Group{ID: "tool_routing", Category: CategoryProtocol, Text: toolRoutingSample()},
		Group{ID: "tool_choice", Category: CategoryProtocol, Text: toolChoiceSample()},
		Group{ID: "output_format", Category: CategoryProtocol, Text: outputFormatSample()},
		Group{ID: "staging_headers", Category: CategoryProtocol, Text: stagingHeadersSample()},
		Group{ID: "reminder", Category: CategoryProtocol, Text: strings.TrimSpace(Reminder("A system or developer message that arrives in the middle of a conversation."))},
		Group{ID: "placeholders", Category: CategoryProtocol, Text: placeholdersSample()},
		Group{ID: "notes", Category: CategoryProtocol, Text: notesSample()},
	)
	return out
}

// toolRoutingSample shows the section appended to the system prompt when the
// client registered tools, plus the marker that ends a tool description cut
// at Quick's size limit.
func toolRoutingSample() string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(ToolRouting("outpost-demo", "device-demo")))
	b.WriteString("\n")
	b.WriteString(strings.TrimSpace(ToolRoutingEntry("read_file", "mcp__client_tools__device-demo__read_file", "mcp__client_tools__read_file")))
	b.WriteString("\n")
	b.WriteString(strings.TrimSpace(ToolRoutingEntry("bash", "mcp__client_tools__device-demo__bash", "mcp__client_tools__bash")))
	b.WriteString("\n\n")
	b.WriteString(strings.TrimSpace(ToolDescriptionRest("read_file", "mcp__client_tools__device-demo__read_file", "<the rest of an over-long description>")))
	b.WriteString("\n\n")
	b.WriteString("Tool description cut marker (appended to a tool definition longer than Quick's 8192-byte limit):\n")
	b.WriteString(strings.TrimSpace(ToolDescriptionCut))
	return b.String()
}

func toolChoiceSample() string {
	return ToolChoiceRequired + "\n\n" + ToolChoiceNamed("get_weather")
}

func outputFormatSample() string {
	schema := `{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`
	return OutputFormatJSONObject + "\n\n" + OutputFormatJSONSchema(schema)
}

func stagingHeadersSample() string {
	var b strings.Builder
	b.WriteString(StagedPartHeader(1, 3, PartLabel("reference")))
	b.WriteString("<reference notes body>")
	b.WriteString("\n\n")
	b.WriteString(StagedPartHeader(2, 3, PartLabel("attachments")))
	b.WriteString(AttachmentsPartBody)
	b.WriteString("\n\n")
	b.WriteString(StagedPartHeader(3, 3, PartLabel("conversation")))
	b.WriteString("<conversation part body>")
	b.WriteString("\n\nAssistant acknowledgement to each staged part:\n")
	b.WriteString(StagedPartAck)
	b.WriteString("\n\n")
	b.WriteString(FinalPartHeader(3, 3))
	b.WriteString("<final part body>")
	return b.String()
}

func placeholdersSample() string {
	return strings.Join([]string{
		"ImageEarlier: " + ImageEarlier,
		"ToolResultImage: " + ToolResultImage,
		"ImageOmitted: " + ImageOmitted,
		"Continue: " + Continue,
		"ContinueAfterToolResults: " + ContinueAfterToolResults,
		"ContinueAfterToolResultImages: " + ContinueAfterToolResultImages,
		"UnreadableImage: " + UnreadableImage,
		"UnreadableDocument: " + UnreadableDocument,
		"UnreadableFile: " + UnreadableFile,
		"NonTextToolOutput: " + NonTextToolOutput,
		"DocumentOmitted: " + DocumentOmitted,
	}, "\n")
}

func notesSample() string {
	samples := []string{
		AttachmentsNotDelivered([]string{"report.pdf: upload failed"}),
		ClientUserUpdate("Please also check the tests."),
		ToolResultTruncated(2000000, 300000),
		ToolFileSaved(false, "image/png", 12345, "/session/image-1.png"),
		ToolFileUndelivered(true, "upload failed"),
		CompactionSummary("Summary of the earlier conversation."),
		DocumentTitled("spec.md", "<document text>"),
		SearchResult("Example page", "https://example.com", "<search result body>"),
	}
	for i := range samples {
		samples[i] = strings.TrimSpace(samples[i])
	}
	return strings.Join(samples, "\n\n")
}

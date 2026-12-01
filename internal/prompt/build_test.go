package prompt

import (
	"encoding/json"
	"strings"
	"testing"

	"quick2api/internal/chat"
)

func TestBuildKeepsLenientOptionsAndDirectives(t *testing.T) {
	temperature, topP, maxTokens := 0.7, 0.9, 1234
	request := ChatCompletionRequest{
		Model: "quick-opus-5.5",
		Messages: []Message{
			{Role: "system", Content: json.RawMessage(`"BASE"`)},
			{Role: "user", Content: json.RawMessage(`"hi"`)},
		},
		Tools: []Tool{
			{Type: "function", Function: &FunctionDef{Name: "read_file", Description: "Read", Parameters: json.RawMessage(`{"type":"object"}`)}},
			{Type: "function", Name: "flat_tool", Description: "Flat"},
		},
		ToolChoice:     json.RawMessage(`"required"`),
		ResponseFormat: json.RawMessage(`{"type":"json_object"}`),
		Temperature:    &temperature,
		TopP:           &topP,
		MaxTokens:      &maxTokens,
	}
	converted, err := Build(request)
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if converted.MaxTokens != 1234 {
		t.Fatalf("expected max_tokens to be carried through, got %d", converted.MaxTokens)
	}
	if len(converted.Tools) != 2 || converted.Tools[1].Name != "flat_tool" {
		t.Fatalf("expected both function and flat tools, got %+v", converted.Tools)
	}
	if converted.Choice.Mode != chat.ChoiceRequired {
		t.Fatalf("expected required tool choice, got %+v", converted.Choice)
	}
	if converted.System != "BASE" ||
		!strings.Contains(converted.Directive, "[Tool Choice = REQUIRED]") ||
		!strings.Contains(converted.Directive, "[Output Format]") {
		t.Fatalf("directives must stay out of the keyed system prompt: system=%q directive=%q", converted.System, converted.Directive)
	}

	// tool_choice=none drops declarations without failing.
	request.ToolChoice = json.RawMessage(`{"type":"none"}`)
	converted, err = Build(request)
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if len(converted.Tools) != 0 {
		t.Fatalf("tool_choice=none must drop tools, got %+v", converted.Tools)
	}
	if strings.Contains(converted.Directive, "[Tool Choice") {
		t.Fatalf("tool_choice=none must not add a directive: %q", converted.Directive)
	}

	// Named tool choice becomes a directive.
	request.ToolChoice = json.RawMessage(`{"type":"function","function":{"name":"read_file"}}`)
	converted, _ = Build(request)
	if converted.Choice.Mode != chat.ChoiceNamed || converted.Choice.Name != "read_file" ||
		!strings.Contains(converted.Directive, "FORCED") {
		t.Fatalf("unexpected named choice: %+v %q", converted.Choice, converted.Directive)
	}

	// Untouched defaults.
	converted, err = Build(ChatCompletionRequest{
		Model:    "m",
		Messages: []Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if converted.MaxTokens != DefaultMaxTokens || converted.Choice.Mode != chat.ChoiceAuto {
		t.Fatalf("unexpected defaults: %+v", converted)
	}
}

func TestBuildHistoryUsesStructuredBlocks(t *testing.T) {
	request := ChatCompletionRequest{
		Model: "m",
		Messages: []Message{
			{Role: "system", Content: json.RawMessage(`"LEADING"`)},
			{Role: "user", Content: json.RawMessage(`"first"`)},
			{Role: "assistant", Content: json.RawMessage(`"thinking about it"`), ToolCalls: []ToolCall{{
				ID: "call-1", Type: "function",
				Function: ToolCallFunction{Name: "read_file", Arguments: `{"path":"a.go"}`},
			}}},
			{Role: "tool", ToolCallID: "call-1", Content: json.RawMessage(`"contents"`)},
			{Role: "developer", Content: json.RawMessage(`"[note]"`)},
			{Role: "user", Content: json.RawMessage(`"second"`)},
		},
	}
	converted, err := Build(request)
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if converted.System != "LEADING" {
		t.Fatalf("unexpected system: %q", converted.System)
	}
	// The tool result, trailing developer note and user turn form one user
	// turn after same-role merging (results first, prose after).
	if len(converted.Messages) != 3 {
		t.Fatalf("expected 3 turns, got %d: %+v", len(converted.Messages), converted.Messages)
	}
	if converted.Messages[1].Role != "assistant" || len(converted.Messages[1].Blocks) != 2 {
		t.Fatalf("assistant turn must carry text and tool_use: %+v", converted.Messages[1])
	}
	toolUse := converted.Messages[1].Blocks[1]
	if toolUse.Type != "tool_use" || toolUse.ID != "call-1" || toolUse.Name != "read_file" ||
		string(toolUse.Input) != `{"path":"a.go"}` {
		t.Fatalf("unexpected tool_use block: %+v", toolUse)
	}
	result := converted.Messages[2]
	if result.Role != "user" || result.Blocks[0].Type != "tool_result" ||
		result.Blocks[0].ToolUseID != "call-1" || result.Blocks[0].Content[0].Text != "contents" {
		t.Fatalf("unexpected tool_result block: %+v", result)
	}
	reminder := converted.Messages[2]
	if reminder.Role != "user" || len(reminder.Blocks) != 3 || !strings.Contains(reminder.Blocks[1].Text, "<system-reminder>") {
		t.Fatalf("mid-conversation system message must become a reminder: %+v", reminder)
	}
}

func TestBuildOnlyUploadsFinalTurnImages(t *testing.T) {
	request := ChatCompletionRequest{
		Model: "m",
		Messages: []Message{
			{Role: "user", Content: json.RawMessage(`[
				{"type":"text","text":"earlier"},
				{"type":"image_url","image_url":"data:image/png;base64,aGVsbG8="}
			]`)},
			{Role: "assistant", Content: json.RawMessage(`"ok"`)},
			{Role: "user", Content: json.RawMessage(`[
				{"type":"text","text":"now"},
				{"type":"image_url","image_url":"data:image/png;base64,d29ybGQ="}
			]`)},
		},
	}
	converted, err := Build(request)
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if len(converted.Images) != 1 || string(converted.Images[0].Data) != "world" {
		t.Fatalf("expected only the final turn image to be uploaded, got %+v", converted.Images)
	}
	var digests int
	for _, message := range converted.Messages {
		for _, block := range message.Blocks {
			if block.Type == "image" {
				digests++
				if block.Digest == "" {
					t.Fatal("image block must carry a digest for conversation keying")
				}
			}
		}
	}
	if digests != 2 {
		t.Fatalf("expected both image blocks to be keyed, got %d", digests)
	}
}

func TestBuildImageOnlyTurnGetsPlaceholder(t *testing.T) {
	request := ChatCompletionRequest{
		Model: "m",
		Messages: []Message{{Role: "user", Content: json.RawMessage(`[
			{"type":"image_url","image_url":"data:image/png;base64,aGVsbG8="}
		]`)}},
	}
	converted, err := Build(request)
	if err != nil {
		t.Fatal(err)
	}
	if len(converted.Images) != 1 {
		t.Fatalf("expected the attachment, got %+v", converted.Images)
	}
	text := converted.Messages[0].Text()
	if strings.TrimSpace(text) == "" {
		t.Fatal("image-only turn needs a text placeholder for the cloud agent")
	}
}

func TestBuildKeepsToolMessageImages(t *testing.T) {
	converted, err := Build(ChatCompletionRequest{
		Model: "m",
		Messages: []Message{
			{Role: "user", Content: json.RawMessage(`"read it"`)},
			{Role: "assistant", ToolCalls: []ToolCall{{ID: "t1", Function: ToolCallFunction{Name: "read", Arguments: "{}"}}}},
			{Role: "tool", ToolCallID: "t1", Content: json.RawMessage(`[
				{"type":"text","text":"Read image file"},
				{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,aGVsbG8="}}
			]`)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	images := converted.Messages[len(converted.Messages)-1].ResultImages()
	if len(images) != 1 || string(images[0].Data) != "hello" || len(converted.Images) != 0 {
		t.Fatalf("tool image lost or misrouted: result=%+v user=%+v", images, converted.Images)
	}
}

func TestBuildRejectsUnknownRole(t *testing.T) {
	_, err := Build(ChatCompletionRequest{
		Model:    "m",
		Messages: []Message{{Role: "wizard", Content: json.RawMessage(`"hi"`)}},
	})
	if err == nil {
		t.Fatal("expected an error for an unsupported role")
	}
}

func TestStopFilterAcrossChunks(t *testing.T) {
	filter := NewStopFilter([]string{"\nUser:", "END"})
	var out strings.Builder
	hit := false
	for _, chunk := range []string{"Hello ", "world\nUs", "er: ignored"} {
		text, stopped := filter.Feed(chunk)
		out.WriteString(text)
		if stopped {
			hit = true
			break
		}
	}
	out.WriteString(filter.Flush())
	if !hit || out.String() != "Hello world" {
		t.Fatalf("unexpected stop filtering: hit=%v text=%q", hit, out.String())
	}
}

func TestStopFilterReportsMatchedSequence(t *testing.T) {
	filter := NewStopFilter([]string{"</block>", "END"})
	if filter.Matched() != "" {
		t.Fatalf("no sequence matched yet, got %q", filter.Matched())
	}
	for _, chunk := range []string{"yes ", "</bl", "ock> trailing END"} {
		if _, stopped := filter.Feed(chunk); stopped {
			break
		}
	}
	if filter.Matched() != "</block>" {
		t.Fatalf("matched = %q, want the earliest sequence </block>", filter.Matched())
	}
}

package server

import (
	"encoding/json"
	"errors"
	"testing"

	"quick2api/internal/chat"
	"quick2api/internal/prompt"
)

const (
	pdfB64  = "JVBERi0xLjQKZmFrZQ==" // "%PDF-1.4\nfake"
	textB64 = "aGVsbG8gdG9rZW4K"     // "hello token\n"
	pdfURL  = "https://example.com/a.pdf"
)

func wantFile(t *testing.T, route string, images []chat.Image, name, mimeType string) {
	t.Helper()
	if len(images) != 1 || !images[0].File || images[0].Name != name || images[0].MimeType != mimeType {
		t.Fatalf("%s: images = %+v, want one file %q (%s)", route, images, name, mimeType)
	}
}

func TestDocumentsBecomeFilesOnEveryRoute(t *testing.T) {
	anthropic, err := parseAnthropicRequest(anthropicRequest{Model: "quick-fast", Messages: []anthropicMessage{{Role: "user", Content: json.RawMessage(
		`[{"type":"text","text":"read"},{"type":"document","title":"Q3 report","source":{"type":"base64","media_type":"application/pdf","data":"` + pdfB64 + `"}}]`)}}})
	if err != nil {
		t.Fatal(err)
	}
	wantFile(t, "anthropic", anthropic.Images, "Q3 report.pdf", "application/pdf")

	openai, err := prompt.Build(prompt.ChatCompletionRequest{Model: "quick-fast", Messages: []prompt.Message{{Role: "user", Content: json.RawMessage(
		`[{"type":"text","text":"read"},{"type":"file","file":{"filename":"notes.txt","file_data":"data:text/plain;base64,` + textB64 + `"}}]`)}}})
	if err != nil {
		t.Fatal(err)
	}
	wantFile(t, "chat completions", openai.Images, "notes.txt", "text/plain")

	responses, err := parseResponsesRequest(responsesRequest{Model: "quick-fast", Input: json.RawMessage(
		`[{"type":"message","role":"user","content":[{"type":"input_text","text":"read"},{"type":"input_file","filename":"a.pdf","file_data":"data:application/pdf;base64,` + pdfB64 + `"}]}]`)})
	if err != nil {
		t.Fatal(err)
	}
	wantFile(t, "responses", responses.request.Images, "a.pdf", "application/pdf")
}

func TestDocumentURLsAndTextSourcesAndToolResults(t *testing.T) {
	anthropic, err := parseAnthropicRequest(anthropicRequest{Model: "quick-fast", Messages: []anthropicMessage{
		{Role: "user", Content: json.RawMessage(`[{"type":"document","source":{"type":"url","url":"` + pdfURL + `"}},{"type":"document","title":"Inline","source":{"type":"text","media_type":"text/plain","data":"inline words"}}]`)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if len(anthropic.Images) != 1 || anthropic.Images[0].URL != pdfURL || anthropic.Images[0].Name != "a.pdf" {
		t.Errorf("url document: %+v", anthropic.Images)
	}
	if got := anthropic.Messages[0].Text(); got != "[document: Inline]\ninline words" {
		t.Errorf("text-source document must stay inline text, got %q", got)
	}

	result, err := parseAnthropicRequest(anthropicRequest{Model: "quick-fast", Messages: []anthropicMessage{
		{Role: "user", Content: json.RawMessage(`"read it"`)},
		{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"t1","name":"read","input":{}}]`)},
		{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"document","title":"spec","source":{"type":"base64","media_type":"application/pdf","data":"` + pdfB64 + `"}}]}]`)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var found *chat.Image
	for _, message := range result.Messages {
		for _, block := range message.ResultBlocks() {
			for _, part := range block.Content {
				if part.Image != nil {
					found = part.Image
				}
			}
		}
	}
	if found == nil || !found.File || found.MimeType != "application/pdf" {
		t.Errorf("a PDF inside a tool result must reach the upload path as a file, got %+v", found)
	}
}

func TestUnreadableFileFailsRequest(t *testing.T) {
	_, anthropicErr := parseAnthropicRequest(anthropicRequest{Model: "quick-fast", Messages: []anthropicMessage{{Role: "user", Content: json.RawMessage(
		`[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"***"}}]`)}}})
	_, openaiErr := prompt.Build(prompt.ChatCompletionRequest{Model: "quick-fast", Messages: []prompt.Message{{Role: "user", Content: json.RawMessage(
		`[{"type":"file","file":{"file_id":"file-abc123"}}]`)}}})
	_, responsesErr := parseResponsesRequest(responsesRequest{Model: "quick-fast", Input: json.RawMessage(
		`[{"type":"message","role":"user","content":[{"type":"input_file","file_id":"file-abc123"}]}]`)})
	for name, err := range map[string]error{"anthropic": anthropicErr, "openai": openaiErr, "responses": responsesErr} {
		if !errors.Is(err, chat.ErrUnreadableFile) {
			t.Errorf("%s: err = %v, want ErrUnreadableFile", name, err)
		}
	}
}

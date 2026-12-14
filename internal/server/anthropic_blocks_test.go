package server

import (
	"encoding/json"
	"strings"
	"testing"

	"quick2api/internal/chat"
)

func blockTexts(t *testing.T, content string) string {
	t.Helper()
	var messages []anthropicMessage
	if err := json.Unmarshal([]byte(content), &messages); err != nil {
		t.Fatal(err)
	}
	converted, _, _, err := anthropicMessages(messages, &anthropicParse{})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	var walk func(blocks []chat.Block)
	walk = func(blocks []chat.Block) {
		for _, block := range blocks {
			out.WriteString(block.Text + "<|>")
			walk(block.Content)
		}
	}
	for _, message := range chat.Normalize(converted) {
		walk(message.Blocks)
	}
	return out.String()
}

// search_result and compaction blocks carry text the model must see; a
// container_upload only names a file and adds nothing.
func TestAnthropicSearchResultAndCompactionReachTheModel(t *testing.T) {
	got := blockTexts(t, `[
	  {"role":"user","content":[
	    {"type":"search_result","source":"https://example.com/doc","title":"Spec","content":[{"type":"text","text":"Port is 9527."}]},
	    {"type":"container_upload","file_id":"file_1"},
	    {"type":"text","text":"question"}]},
	  {"role":"assistant","content":[{"type":"compaction","content":"The code word is ZEBRA."}]},
	  {"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[
	    {"type":"search_result","source":"s","title":"T","content":[{"type":"text","text":"tool found MANGO"}]}]}]}
	]`)
	if !strings.Contains(got, "Port is 9527.\nquestion<|>") {
		t.Errorf("search_result must stay on its own line before the next text block:\n%s", got)
	}
	for _, want := range []string{"Port is 9527.", "Spec", "https://example.com/doc", "The code word is ZEBRA.", "tool found MANGO", "question"} {
		if !strings.Contains(got, want) {
			t.Errorf("model input lost %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "file_1") || strings.Contains(got, "non-text tool output") {
		t.Errorf("unexpected placeholder text:\n%s", got)
	}
}

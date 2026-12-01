package server

import (
	"encoding/json"
	"strings"
	"testing"
)

// output_config.format (structured outputs) must reach Quick as the same
// output-format directive the OpenAI and Responses routes use; effort-only
// output_config must not produce one.
func TestAnthropicOutputConfigFormatBecomesDirective(t *testing.T) {
	parse := func(outputConfig string) string {
		var request anthropicRequest
		body := `{"model":"quick-fast","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"output_config":` + outputConfig + `}`
		if err := json.Unmarshal([]byte(body), &request); err != nil {
			t.Fatal(err)
		}
		converted, err := parseAnthropicRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		return converted.Directive
	}
	directive := parse(`{"format":{"type":"json_schema","schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}`)
	if !strings.Contains(directive, "[Output Format]") || !strings.Contains(directive, `"required":["city"]`) {
		t.Fatalf("json_schema format not turned into a directive: %q", directive)
	}
	if got := parse(`{"effort":"high"}`); got != "" {
		t.Fatalf("effort-only output_config must not add a directive: %q", got)
	}
}

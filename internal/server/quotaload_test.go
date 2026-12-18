package server

import (
	"testing"
	"time"

	"quick2api/internal/quick"
)

// An attempt is split where Quick's first reply text arrived; one with no
// text waited its whole length for it. The tokens are the ones Quick reported.
func TestQuotaLoadOfSplitsAtTheFirstText(t *testing.T) {
	start := time.Unix(1000, 0)
	end := start.Add(10 * time.Second)
	usage := &quick.TurnUsage{OutputTokens: 7, CacheReadTokens: 8, CacheWriteTokens: 9, ServedModelID: "claude-x"}

	l := quotaLoadOf("a1", "quick-fast", start, end, retryDirective{firstText: start.Add(3 * time.Second), usage: usage})
	if l.FirstMs != 3000 || l.StreamMs != 7000 || l.At != 1010 || l.Account != "a1" {
		t.Fatalf("load = %+v, want 3 s before the text and 7 s after", l)
	}
	if l.OutputTokens != 7 || l.CacheReadTokens != 8 || l.CacheWriteTokens != 9 {
		t.Fatalf("tokens = %+v", l)
	}
	if want := (chatMetrics{usage: usage, catalogModel: "quick-fast"}).modelLabel(); l.Model != want {
		t.Fatalf("model = %q, want %q, as the statistics name it", l.Model, want)
	}

	l = quotaLoadOf("a1", "quick-fast", start, end, retryDirective{})
	if l.FirstMs != 10000 || l.StreamMs != 0 || l.OutputTokens != 0 || l.Model != "quick-fast" {
		t.Fatalf("an attempt with no text = %+v, want all of it before the text", l)
	}
}

package quick

import (
	"testing"

	"quick2api/internal/prompts"
)

// The staging code measures how many bytes a frame needs with a header that
// says "Part 99 of 99". That is only safe while no real header is longer: a
// real part number never has more digits, and the label is the same.
func TestStagedPartHeaderSampleCoversEveryPart(t *testing.T) {
	for _, kind := range []string{"reference", "attachments", "conversation"} {
		label := prompts.PartLabel(kind)
		sample := len(prompts.StagedPartHeader(99, 99, label))
		for part := 1; part <= MaxStagedTurns; part++ {
			if got := len(prompts.StagedPartHeader(part, MaxStagedTurns, label)); got > sample {
				t.Fatalf("%s part %d: header is %d bytes, the sample only allows %d", kind, part, got, sample)
			}
		}
	}
	sample := len(prompts.FinalPartHeader(99, 99))
	for part := 1; part <= MaxStagedTurns; part++ {
		if got := len(prompts.FinalPartHeader(part, MaxStagedTurns)); got > sample {
			t.Fatalf("final part %d: header is %d bytes, the sample only allows %d", part, got, sample)
		}
	}
	if MaxStagedTurns > 99 {
		t.Fatalf("MaxStagedTurns is %d: part numbers can pass two digits, so the 99-of-99 sample is too short", MaxStagedTurns)
	}
}

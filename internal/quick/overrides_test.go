package quick

import (
	"strings"
	"testing"

	"quick2api/internal/chat"
	"quick2api/internal/prompts"
)

func promptSetForTest(t *testing.T, req TurnRequest, tools []chat.Tool) promptSet {
	t.Helper()
	registry, err := newToolRegistry(tools)
	if err != nil {
		t.Fatal(err)
	}
	return (&conversation{registry: registry, thread: "thread-1", deviceName: outpostName("thread-1")}).promptSet(req)
}

// Overrides of the system-prompt wording reach the turn's prompt and its
// compact form; the optional extra note sits after the gateway blocks and
// before the client's own system text.
func TestPromptSetUsesOverriddenWording(t *testing.T) {
	t.Cleanup(func() { prompts.SetOverrides(nil) })
	prompts.SetOverrides(map[string]string{
		prompts.IDClientPresentation: "Custom presentation.",
		prompts.IDExtraNote:          "Prefer terse replies.",
		prompts.IDStagingCompact:     "Custom compact.",
	})
	set := promptSetForTest(t, TurnRequest{System: "Client system."}, nil)
	wantCustom := "Custom presentation.\n\nPrefer terse replies.\nClient system."
	if set.custom != wantCustom {
		t.Fatalf("custom prompt = %q, want %q", set.custom, wantCustom)
	}
	wantCompact := "\n\nCustom presentation.\n\nPrefer terse replies.\n\nCustom compact."
	if set.compact != wantCompact {
		t.Fatalf("compact prompt = %q, want %q", set.compact, wantCompact)
	}
}

// The gateway must not inject an identity override or reminder markup into
// what the model reads: that is what a platform audit treats as prompt
// poisoning and model impersonation.
func TestPromptSetHasNoIdentityOverrideOrReminderMarkup(t *testing.T) {
	t.Cleanup(func() { prompts.SetOverrides(nil) })
	prompts.SetOverrides(nil)
	set := promptSetForTest(t, TurnRequest{System: "Client system."}, nil)
	for _, prompt := range []string{set.custom, set.compact} {
		for _, banned := range []string{"# Identity", "made by Anthropic", "Never call yourself Quick", "<system-reminder>", "</system-reminder>"} {
			if strings.Contains(prompt, banned) {
				t.Errorf("prompt contains %q: %q", banned, prompt)
			}
		}
	}
}

// Staged turns use the overridden staging directive, and the final turn
// carries the overridden fallback when the full prompt cannot stay inline.
func TestPlanTurnFramesUsesOverriddenStagingWording(t *testing.T) {
	t.Cleanup(func() { prompts.SetOverrides(nil) })
	prompts.SetOverrides(map[string]string{
		prompts.IDStagingDirective: "Custom staging directive.",
		prompts.IDStagingFallback:  "Custom staging fallback.",
	})
	req := TurnRequest{
		Text:           bigMessage(MaxInnerUserMessageBytes + 20000),
		CustomPrompt:   strings.Repeat("Reference note line. ", 6000),
		AgentMode:      "balanced",
		ThinkingEffort: "low",
		UserLocale:     "en-US",
	}
	turns, _, err := PlanTurnFrames(req, surfaceType, MaxInnerUserMessageBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) < 2 {
		t.Fatalf("expected staged turns, got %d", len(turns))
	}
	sawDirective, sawFallback := false, false
	for _, turn := range turns {
		if turn.IsStaging && turn.CustomPrompt == "Custom staging directive." {
			sawDirective = true
		}
		if !turn.IsStaging && strings.Contains(turn.CustomPrompt, "Custom staging fallback.") {
			sawFallback = true
		}
	}
	if !sawDirective {
		t.Errorf("no staged turn used the overridden directive: %+v", turns)
	}
	if !sawFallback {
		t.Errorf("final turn did not carry the overridden fallback: %+v", turns)
	}
}

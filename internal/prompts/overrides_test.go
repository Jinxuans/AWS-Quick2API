package prompts

import (
	"strings"
	"testing"
)

// An override replaces the group's wording while keeping the default's
// leading and trailing whitespace, and a nil map restores every default.
func TestSetOverridesShapesWordingAndRestoresDefaults(t *testing.T) {
	t.Cleanup(func() { SetOverrides(nil) })
	SetOverrides(map[string]string{
		IDClientPresentation: "  Custom presentation.  ",
		IDExtraNote:          "  Prefer concise answers.  ",
		IDStagingDirective:   "Custom directive.",
		IDStagingFallback:    "Custom fallback.",
		IDStagingCompact:     "Custom compact.",
	})
	cur := Current()
	if cur.ClientPresentation != "\n\nCustom presentation.\n" {
		t.Fatalf("client presentation = %q, want the default's line breaks around the override", cur.ClientPresentation)
	}
	if cur.ExtraNote != "Prefer concise answers." {
		t.Fatalf("extra note = %q", cur.ExtraNote)
	}
	if cur.StagingDirective != "Custom directive." || cur.StagingFallback != "Custom fallback." {
		t.Fatalf("staging wording = %q / %q", cur.StagingDirective, cur.StagingFallback)
	}
	if cur.StagingCompact != "\nCustom compact." {
		t.Fatalf("compact = %q, want a leading line break", cur.StagingCompact)
	}

	// The catalog shows the trimmed wording in effect and the trimmed default.
	for _, g := range Catalog() {
		if g.ID != IDClientPresentation {
			continue
		}
		if g.Text != "Custom presentation." || g.Default != strings.TrimSpace(ClientPresentation) || !strings.HasPrefix(g.Text, "Custom") {
			t.Fatalf("catalog client presentation = %+v", g)
		}
	}

	// A value equal to the built-in default is not an override.
	SetOverrides(map[string]string{IDClientPresentation: " \n" + ClientPresentation + " "})
	if got := Current().ClientPresentation; got != ClientPresentation {
		t.Fatalf("default-equal override changed the wording: %q", got)
	}

	SetOverrides(nil)
	if got := Current(); got != defaultActive() {
		t.Fatalf("nil overrides did not restore defaults: %+v", got)
	}
}

// The catalog lists every overridable group first, then the protocol
// reference groups, with stable unique ids and non-empty reference renders.
func TestCatalogListsEditableThenProtocolGroups(t *testing.T) {
	t.Cleanup(func() { SetOverrides(nil) })
	SetOverrides(nil)
	groups := Catalog()
	editable := EditablePrompts()
	if len(editable) != 5 {
		t.Fatalf("editable prompts = %d, want 5", len(editable))
	}
	if len(groups) != len(editable)+7 {
		t.Fatalf("catalog has %d groups, want %d editable + 7 protocol", len(groups), len(editable))
	}
	seen := map[string]bool{}
	for i, g := range groups {
		if g.ID == "" || seen[g.ID] {
			t.Fatalf("group %d has a missing or duplicate id %q", i, g.ID)
		}
		seen[g.ID] = true
		if g.Text == "" && g.ID != IDExtraNote {
			t.Errorf("%s has no text", g.ID)
		}
		if i < len(editable) {
			if g.Category != CategoryEditable || g.ID != editable[i].ID || g.Default != editable[i].Default || g.MaxLen != editable[i].MaxLen {
				t.Errorf("editable group %d = %+v, want %+v", i, g, editable[i])
			}
			continue
		}
		if g.Category != CategoryProtocol || g.Default != "" || g.MaxLen != 0 {
			t.Errorf("protocol group %+v has editable fields", g)
		}
	}
	if seen[IDClientPresentation] != true || seen["tool_routing"] != true {
		t.Fatalf("catalog misses expected groups: %v", seen)
	}
	if seen["claude_identity"] {
		t.Fatal("the removed identity override is back in the catalog")
	}
}

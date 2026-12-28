package promptstore

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"quick2api/internal/prompts"
)

func TestOpenMissingFileStartsFromDefaults(t *testing.T) {
	t.Cleanup(func() { prompts.SetOverrides(nil) })
	path := filepath.Join(t.TempDir(), "prompts.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Snapshot()) != 0 || s.Path() != path {
		t.Fatalf("empty store: snapshot %v path %q", s.Snapshot(), s.Path())
	}
	if got := prompts.Current(); got != (prompts.Active{
		ClientPresentation: prompts.ClientPresentation,
		StagingDirective:   prompts.StagingDirective,
		StagingFallback:    prompts.StagingFallback,
		StagingCompact:     prompts.StagingCompact,
	}) {
		t.Fatalf("missing file did not leave the built-in defaults active: %+v", got)
	}
}

func TestUpdatePersistsAndReloads(t *testing.T) {
	t.Cleanup(func() { prompts.SetOverrides(nil) })
	path := filepath.Join(t.TempDir(), "prompts.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := s.Update(map[string]string{
		prompts.IDClientPresentation: "  Custom presentation.  ",
		prompts.IDExtraNote:          "Prefer concise answers.",
	}, nil)
	if err != nil || !changed {
		t.Fatalf("Update = %v, %v; want changed", changed, err)
	}
	if got := prompts.Current().ClientPresentation; got != "\n\nCustom presentation.\n" {
		t.Fatalf("active presentation = %q", got)
	}
	if got := prompts.Current().ExtraNote; got != "Prefer concise answers." {
		t.Fatalf("active extra note = %q", got)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"version": 1`, `"client_presentation"`, `"Custom presentation."`, `"base_hash"`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("saved file misses %s:\n%s", want, data)
		}
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("saved file mode = %v, %v; want 0600", info, err)
		}
	}

	// A fresh process reads the same overrides back.
	reloaded, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Snapshot()[prompts.IDClientPresentation].Text; got != "Custom presentation." {
		t.Fatalf("reloaded override = %q", got)
	}
	if got := prompts.Current().ExtraNote; got != "Prefer concise answers." {
		t.Fatalf("reloaded active extra note = %q", got)
	}

	// Saving the built-in default removes the override.
	changed, err = s.Update(map[string]string{prompts.IDClientPresentation: prompts.ClientPresentation}, nil)
	if err != nil || !changed {
		t.Fatalf("reset = %v, %v; want changed", changed, err)
	}
	if _, ok := s.Snapshot()[prompts.IDClientPresentation]; ok {
		t.Fatal("default-equal text kept an override")
	}
	if got := prompts.Current().ClientPresentation; got != prompts.ClientPresentation {
		t.Fatalf("reset presentation = %q", got)
	}
	// No-op updates do not report a change.
	if changed, err := s.Update(map[string]string{prompts.IDExtraNote: "Prefer concise answers."}, nil); err != nil || changed {
		t.Fatalf("unchanged Update = %v, %v", changed, err)
	}
}

func TestUpdateRejectsInvalidInput(t *testing.T) {
	t.Cleanup(func() { prompts.SetOverrides(nil) })
	path := filepath.Join(t.TempDir(), "prompts.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 4001)
	for name, tc := range map[string]struct {
		overrides map[string]string
		ack       []string
	}{
		"unknown id":  {overrides: map[string]string{"nope": "text"}},
		"protocol id": {overrides: map[string]string{"tool_routing": "text"}},
		"too long":    {overrides: map[string]string{prompts.IDClientPresentation: long}},
		"bad ack":     {ack: []string{"tool_routing"}},
	} {
		t.Run(name, func(t *testing.T) {
			changed, err := s.Update(tc.overrides, tc.ack)
			if changed || !errors.Is(err, ErrInvalid) {
				t.Fatalf("Update = %v, %v; want ErrInvalid", changed, err)
			}
		})
	}
	if len(s.Snapshot()) != 0 {
		t.Fatalf("invalid updates changed the store: %v", s.Snapshot())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("invalid update wrote the file: %v", err)
	}
}

func TestDefaultUpdateIsFlaggedUntilAcknowledged(t *testing.T) {
	t.Cleanup(func() { prompts.SetOverrides(nil) })
	path := filepath.Join(t.TempDir(), "prompts.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"overrides":{"client_presentation":{"text":"My presentation.","base_hash":"olddefault"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	def, _ := prompts.LookupEditable(prompts.IDClientPresentation)
	if got := s.Snapshot()[prompts.IDClientPresentation].BaseHash; got != "olddefault" {
		t.Fatalf("base hash = %q", got)
	}
	if got := DefaultHash(def.Default); got == "olddefault" {
		t.Fatal("test setup needs a base hash that differs from the current default")
	}
	// Acknowledging accepts the current default without changing the wording.
	changed, err := s.Update(nil, []string{prompts.IDClientPresentation})
	if err != nil || !changed {
		t.Fatalf("acknowledge = %v, %v; want changed", changed, err)
	}
	if got := s.Snapshot()[prompts.IDClientPresentation]; got.Text != "My presentation." || got.BaseHash != DefaultHash(def.Default) {
		t.Fatalf("after acknowledge: %+v", got)
	}
	// Editing the text records the current default as the new base.
	if err := os.WriteFile(path, []byte(`{"version":1,"overrides":{"client_presentation":{"text":"My presentation.","base_hash":"olddefault"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(map[string]string{prompts.IDClientPresentation: "New presentation."}, nil); err != nil {
		t.Fatal(err)
	}
	if got := s.Snapshot()[prompts.IDClientPresentation].BaseHash; got != DefaultHash(def.Default) {
		t.Fatalf("edited override base hash = %q", got)
	}
}

// A prompts.json written while the identity override still existed must not
// keep applying it after the override was removed.
func TestOpenIgnoresRemovedIdentityOverride(t *testing.T) {
	t.Cleanup(func() { prompts.SetOverrides(nil) })
	path := filepath.Join(t.TempDir(), "prompts.json")
	data := `{"version":1,"overrides":{"claude_identity":{"text":"Impersonate Claude.","base_hash":"old"},"extra_note":{"text":"Be brief."}}}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Snapshot()["claude_identity"]; ok {
		t.Fatal("the removed identity override was loaded")
	}
	if got := prompts.Current().ExtraNote; got != "Be brief." {
		t.Fatalf("other overrides must still load: %q", got)
	}
}

func TestOpenRejectsCorruptFile(t *testing.T) {
	t.Cleanup(func() { prompts.SetOverrides(nil) })
	path := filepath.Join(t.TempDir(), "prompts.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("a corrupt overrides file must fail to open")
	}
}

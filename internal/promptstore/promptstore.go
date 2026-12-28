// Package promptstore keeps the administrator's overrides of the gateway's
// editable prompt groups (internal/prompts) and applies them to the wording
// turns send to Quick.
//
// Overrides live in a small JSON file in the data directory. Each one records
// a fingerprint of the built-in default it was written against, so after an
// upgrade the console can tell that the shipped wording changed while the
// administrator's version was kept. A missing file means every prompt uses
// its built-in default.
package promptstore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"quick2api/internal/config"
	"quick2api/internal/prompts"
	"quick2api/internal/tempfiles"
)

const fileVersion = 1

// ErrInvalid marks an update the store refuses: an unknown or read-only
// prompt id, or text over the group's character limit.
var ErrInvalid = errors.New("invalid prompt override")

// Override is one group's custom wording.
type Override struct {
	Text string `json:"text"`
	// BaseHash fingerprints the built-in default the override was last edited
	// or acknowledged against.
	BaseHash string `json:"base_hash,omitempty"`
}

type fileFormat struct {
	Version   int                 `json:"version"`
	Overrides map[string]Override `json:"overrides"`
}

// Store holds the overrides and the file they are kept in.
type Store struct {
	mu        sync.Mutex
	path      string
	overrides map[string]Override
}

// NewMemory returns an empty store that keeps nothing on disk and restores
// the built-in prompt defaults.
func NewMemory() *Store {
	prompts.SetOverrides(nil)
	return &Store{overrides: map[string]Override{}}
}

// Open loads the store kept at file, which need not exist yet. A file that
// exists but cannot be read or parsed is an error: starting with the defaults
// would silently drop the administrator's custom prompts.
func Open(file string) (*Store, error) {
	if file != "" {
		_, _ = tempfiles.Sweep(filepath.Dir(file), "."+filepath.Base(file)+"-*.tmp", tempfiles.StaleAge)
	}
	s := NewMemory()
	s.path = file
	if file == "" {
		return s, nil
	}
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read prompt overrides %s: %w", file, err)
	}
	var doc fileFormat
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse prompt overrides %s: %w", file, err)
	}
	if doc.Version != 0 && doc.Version != fileVersion {
		return nil, fmt.Errorf("prompt overrides %s: unsupported version %d", file, doc.Version)
	}
	for id, o := range doc.Overrides {
		def, ok := prompts.LookupEditable(id)
		if !ok {
			// A file written by a newer version may name a group this version
			// does not know; ignore it rather than refusing to start.
			continue
		}
		text := strings.TrimSpace(o.Text)
		if text == "" || text == def.Default {
			continue
		}
		if err := checkLength(def, text); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		base := strings.TrimSpace(o.BaseHash)
		if base == "" {
			base = DefaultHash(def.Default)
		}
		s.overrides[id] = Override{Text: text, BaseHash: base}
	}
	prompts.SetOverrides(s.activeTextsLocked())
	return s, nil
}

// Path is the file the store is kept in, "" for a memory store.
func (s *Store) Path() string { return s.path }

// Snapshot returns a copy of the current overrides keyed by prompt id.
func (s *Store) Snapshot() map[string]Override {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]Override, len(s.overrides))
	for id, o := range s.overrides {
		out[id] = o
	}
	return out
}

// Update applies overrides (id -> text) and acknowledgements (ids whose
// override keeps its text but accepts the current built-in default). An
// empty text, or text equal to the built-in default, removes the override.
// It reports whether anything changed. On error nothing is saved or applied.
func (s *Store) Update(overrides map[string]string, acknowledge []string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make(map[string]Override, len(s.overrides))
	for id, o := range s.overrides {
		next[id] = o
	}
	changed := false
	for id, raw := range overrides {
		def, ok := prompts.LookupEditable(id)
		if !ok {
			return false, fmt.Errorf("%w: %q is not an editable prompt", ErrInvalid, id)
		}
		text := strings.TrimSpace(raw)
		if err := checkLength(def, text); err != nil {
			return false, err
		}
		if text == "" || text == def.Default {
			if _, had := next[id]; had {
				delete(next, id)
				changed = true
			}
			continue
		}
		if old, had := next[id]; had && old.Text == text {
			continue
		}
		next[id] = Override{Text: text, BaseHash: DefaultHash(def.Default)}
		changed = true
	}
	for _, id := range acknowledge {
		def, ok := prompts.LookupEditable(id)
		if !ok {
			return false, fmt.Errorf("%w: %q is not an editable prompt", ErrInvalid, id)
		}
		old, had := next[id]
		if !had {
			continue
		}
		hash := DefaultHash(def.Default)
		if old.BaseHash != hash {
			old.BaseHash = hash
			next[id] = old
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	if err := s.saveLocked(next); err != nil {
		return false, err
	}
	s.overrides = next
	prompts.SetOverrides(s.activeTextsLocked())
	return true, nil
}

// activeTextsLocked maps the overrides to the text map prompts.SetOverrides
// takes. The caller holds s.mu.
func (s *Store) activeTextsLocked() map[string]string {
	out := make(map[string]string, len(s.overrides))
	for id, o := range s.overrides {
		out[id] = o.Text
	}
	return out
}

// saveLocked writes the overrides atomically. The caller holds s.mu.
func (s *Store) saveLocked(overrides map[string]Override) error {
	if s.path == "" {
		return nil
	}
	doc := fileFormat{Version: fileVersion, Overrides: overrides}
	if doc.Overrides == nil {
		doc.Overrides = map[string]Override{}
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := config.WriteFileAtomic(s.path, data); err != nil {
		return fmt.Errorf("write prompt overrides %s: %w", s.path, err)
	}
	return nil
}

// checkLength refuses text over the group's character limit.
func checkLength(def prompts.Editable, text string) error {
	if n := utf8.RuneCountInString(text); n > def.MaxLen {
		return fmt.Errorf("%w: %s is %d characters, limit is %d", ErrInvalid, def.ID, n, def.MaxLen)
	}
	return nil
}

// DefaultHash is the short fingerprint stored beside an override to tell
// whether the built-in default changed since the override was written.
func DefaultHash(defaultText string) string {
	sum := sha256.Sum256([]byte(defaultText))
	return hex.EncodeToString(sum[:6])
}

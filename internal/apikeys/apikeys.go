// Package apikeys keeps per-key limits for the gateway's inference keys and
// the usage they are checked against: which models a key may call, when it
// expires, how many requests it may make a day and how many tokens in total.
//
// Keys themselves stay in config.yaml (api_keys); this store holds only their
// limits and usage, keyed by a hash of the key, so its file never contains a
// key. A key without a policy is unlimited.
package apikeys

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Policy limits one key. A zero field sets no limit.
type Policy struct {
	// Name labels the key for the operator.
	Name string `json:"name,omitempty"`
	// Models lists the model IDs the key may call; a pattern may use * and ?
	// (quick-opus-*). Empty allows every model.
	Models []string `json:"models,omitempty"`
	// ExpiresAt is when the key stops working, in unix seconds.
	ExpiresAt int64 `json:"expires_at,omitempty"`
	// DailyRequests caps requests per UTC day.
	DailyRequests int `json:"daily_requests,omitempty"`
	// TotalTokens caps the tokens the key may consume in all.
	TotalTokens int64 `json:"total_tokens,omitempty"`
}

// Usage is what a key has consumed.
type Usage struct {
	// Day is the UTC date DayRequests counts, as YYYY-MM-DD.
	Day         string `json:"day,omitempty"`
	DayRequests int    `json:"day_requests"`
	Requests    int64  `json:"requests"`
	Tokens      int64  `json:"tokens"`
	LastUsedAt  int64  `json:"last_used_at,omitempty"`
}

// Limit errors returned by Admit.
var (
	ErrExpired     = errors.New("this API key has expired")
	ErrDailyLimit  = errors.New("this API key has used its requests for today")
	ErrTokenQuota  = errors.New("this API key has used its token quota")
	errUnknownFile = errors.New("unrecognized API key policy file")
)

type entry struct {
	Policy *Policy `json:"policy,omitempty"`
	Usage  Usage   `json:"usage"`
}

type fileFormat struct {
	Keys map[string]*entry `json:"keys"`
}

// Store holds the limits and usage of every key. The zero value is not
// usable; use Open or NewMemory.
type Store struct {
	path string // "" keeps everything in memory
	// flushMu serializes saves, taken before mu: a save's snapshot and its
	// write happen together, so an older snapshot cannot reach the disk after
	// a newer one, and a save that finds nothing dirty returns only once the
	// save that took the snapshot has written it.
	flushMu sync.Mutex
	mu      sync.Mutex
	entries map[string]*entry
	dirty   bool
	now     func() time.Time
}

// ID identifies a key in the store without revealing it.
func ID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16])
}

// NewMemory returns a store that keeps nothing on disk.
func NewMemory() *Store {
	return &Store{entries: map[string]*entry{}, now: time.Now}
}

// Open loads the store kept at file, which need not exist yet. A file that
// exists but cannot be read is an error: starting without it would lift
// every limit it sets.
func Open(file string) (*Store, error) {
	s := NewMemory()
	s.path = file
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read API key policies %s: %w", file, err)
	}
	var doc fileFormat
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse API key policies %s: %w", file, err)
	}
	if doc.Keys == nil {
		return nil, fmt.Errorf("%w: %s has no \"keys\" object", errUnknownFile, file)
	}
	for id, e := range doc.Keys {
		if e != nil {
			s.entries[id] = e
		}
	}
	return s, nil
}

// Path is the file the store is kept in, "" for a memory store.
func (s *Store) Path() string { return s.path }

func today(t time.Time) string { return t.UTC().Format("2006-01-02") }

// NextDay is when the daily request count of a key starts over.
func (s *Store) NextDay() time.Time {
	now := s.now().UTC()
	return time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
}

// Admit checks key against its policy before a request it would count
// toward. With count, an admitted request is counted.
func (s *Store) Admit(key string, count bool) error {
	id := ID(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[id]
	now := s.now()
	if e != nil && e.Policy != nil {
		p := e.Policy
		if p.ExpiresAt > 0 && now.Unix() >= p.ExpiresAt {
			return ErrExpired
		}
		if p.TotalTokens > 0 && e.Usage.Tokens >= p.TotalTokens {
			return ErrTokenQuota
		}
		if p.DailyRequests > 0 && e.Usage.Day == today(now) && e.Usage.DayRequests >= p.DailyRequests {
			return ErrDailyLimit
		}
	}
	if !count {
		return nil
	}
	if e == nil {
		e = &entry{}
		s.entries[id] = e
	}
	if day := today(now); e.Usage.Day != day {
		e.Usage.Day, e.Usage.DayRequests = day, 0
	}
	e.Usage.DayRequests++
	e.Usage.Requests++
	e.Usage.LastUsedAt = now.Unix()
	s.dirty = true
	return nil
}

// AllowsModel reports whether key may call model.
func (s *Store) AllowsModel(key, model string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[ID(key)]
	if e == nil || e.Policy == nil || len(e.Policy.Models) == 0 {
		return true
	}
	return matchModel(e.Policy.Models, model)
}

func matchModel(patterns []string, model string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	for _, p := range patterns {
		if ok, err := path.Match(strings.ToLower(p), model); err == nil && ok {
			return true
		}
	}
	return false
}

// AddTokens charges tokens a request of key consumed.
func (s *Store) AddTokens(key string, tokens int64) {
	if tokens <= 0 {
		return
	}
	id := ID(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[id]
	if e == nil {
		e = &entry{}
		s.entries[id] = e
	}
	e.Usage.Tokens += tokens
	s.dirty = true
}

// Lookup returns key's policy (nil when it has none) and usage.
func (s *Store) Lookup(key string) (*Policy, Usage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[ID(key)]
	if e == nil {
		return nil, Usage{}
	}
	usage := e.Usage
	if usage.Day != today(s.now()) {
		usage.DayRequests = 0
	}
	if e.Policy == nil {
		return nil, usage
	}
	p := *e.Policy
	p.Models = append([]string(nil), p.Models...)
	return &p, usage
}

// Validate rejects a policy that could not work as written.
func (p Policy) Validate() error {
	if p.DailyRequests < 0 || p.TotalTokens < 0 || p.ExpiresAt < 0 {
		return errors.New("limits must not be negative")
	}
	for _, m := range p.Models {
		if strings.TrimSpace(m) == "" {
			return errors.New("model patterns must not be empty")
		}
		if _, err := path.Match(m, ""); err != nil {
			return fmt.Errorf("model pattern %q is invalid", m)
		}
	}
	return nil
}

// SetPolicy sets key's policy, or removes it when p is nil; its usage is
// kept. The change is saved at once.
func (s *Store) SetPolicy(key string, p *Policy) error {
	if p != nil {
		if err := p.Validate(); err != nil {
			return err
		}
		clean := *p
		clean.Name = strings.TrimSpace(clean.Name)
		clean.Models = nil
		for _, m := range p.Models {
			clean.Models = append(clean.Models, strings.TrimSpace(m))
		}
		p = &clean
	}
	id := ID(key)
	s.mu.Lock()
	e := s.entries[id]
	if e == nil {
		e = &entry{}
		s.entries[id] = e
	}
	prev := e.Policy
	e.Policy = p
	s.dirty = true
	s.mu.Unlock()
	if err := s.Flush(); err != nil {
		// Not saved, so not in effect: the caller is told it failed. Usage
		// stays dirty and is written by the next save.
		s.mu.Lock()
		if e.Policy == p {
			e.Policy = prev
		}
		s.mu.Unlock()
		return err
	}
	return nil
}

// ResetUsage clears what key has consumed. The change is saved at once.
func (s *Store) ResetUsage(key string) error {
	s.mu.Lock()
	if e := s.entries[ID(key)]; e != nil {
		e.Usage = Usage{}
		s.dirty = true
	}
	s.mu.Unlock()
	return s.Flush()
}

// Flush writes the store to its file if it changed.
func (s *Store) Flush() error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	s.mu.Lock()
	if s.path == "" || !s.dirty {
		s.mu.Unlock()
		return nil
	}
	data, err := json.MarshalIndent(fileFormat{Keys: s.entries}, "", "  ")
	s.dirty = false
	s.mu.Unlock()
	if err == nil {
		err = writeFile(s.path, append(data, '\n'))
	}
	if err != nil {
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
		return fmt.Errorf("save API key policies %s: %w", s.path, err)
	}
	return nil
}

// writeFile saves the store's file; a variable so tests can hold a write.
var writeFile = writeFileAtomic

func writeFileAtomic(file string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(file), filepath.Base(file)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}

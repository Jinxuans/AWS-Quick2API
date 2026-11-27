package apikeys

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPolicyLimits(t *testing.T) {
	s := NewMemory()
	now := time.Date(2026, 11, 27, 23, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	if err := s.Admit("free", true); err != nil {
		t.Fatalf("a key without a policy is unlimited: %v", err)
	}
	if err := s.SetPolicy("k", &Policy{DailyRequests: 2, TotalTokens: 100, Models: []string{"quick-opus-*"}}); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err := s.Admit("k", true); err != nil {
			t.Fatalf("request %d: %v", i+1, err)
		}
	}
	if err := s.Admit("k", true); !errors.Is(err, ErrDailyLimit) {
		t.Fatalf("third request = %v, want ErrDailyLimit", err)
	}
	now = now.Add(2 * time.Hour) // the next UTC day
	if err := s.Admit("k", true); err != nil {
		t.Fatalf("a new day starts the count over: %v", err)
	}
	s.AddTokens("k", 100)
	if err := s.Admit("k", true); !errors.Is(err, ErrTokenQuota) {
		t.Fatalf("after the token quota = %v, want ErrTokenQuota", err)
	}
	if !s.AllowsModel("k", "Quick-Opus-5.5-max") || s.AllowsModel("k", "quick-sonnet-5.5") || !s.AllowsModel("free", "anything") {
		t.Fatal("model patterns match case-insensitively and only listed models")
	}
	if err := s.SetPolicy("k", &Policy{ExpiresAt: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := s.Admit("k", false); !errors.Is(err, ErrExpired) {
		t.Fatalf("an expired key = %v, want ErrExpired", err)
	}
	if err := s.SetPolicy("k", &Policy{Models: []string{"[bad"}}); err == nil {
		t.Fatal("an invalid model pattern must be refused")
	}
}

// Limits and usage survive a restart, the file holds no key, and a damaged
// file stops startup rather than lifting every limit.
func TestStorePersistence(t *testing.T) {
	file := filepath.Join(t.TempDir(), "policies.json")
	s, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetPolicy("sk-secret-key", &Policy{Name: "team", DailyRequests: 5}); err != nil {
		t.Fatal(err)
	}
	_ = s.Admit("sk-secret-key", true)
	s.AddTokens("sk-secret-key", 42)
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(file)
	if strings.Contains(string(data), "sk-secret-key") {
		t.Fatal("the policy file must not contain the key")
	}
	again, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	policy, usage := again.Lookup("sk-secret-key")
	if policy == nil || policy.Name != "team" || usage.Requests != 1 || usage.Tokens != 42 {
		t.Fatalf("reloaded policy=%+v usage=%+v", policy, usage)
	}
	if err := os.WriteFile(file, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(file); err == nil {
		t.Fatal("a damaged policy file must fail to open")
	}
}

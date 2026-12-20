package apikeys

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAccountRoutingValidationAndCopy(t *testing.T) {
	s := NewMemory()
	good := &Policy{AccountRouting: &AccountRouting{
		Mode:     " Weighted ",
		Accounts: []string{" a ", "b"},
		Weights:  map[string]int{"a": 3, "b": 1},
	}}
	if err := s.SetPolicy("k1", good); err != nil {
		t.Fatalf("valid weighted routing: %v", err)
	}
	p, _ := s.Lookup("k1")
	if p.AccountRouting.Mode != "weighted" || strings.Join(p.AccountRouting.Accounts, ",") != "a,b" ||
		p.AccountRouting.Weights["a"] != 3 {
		t.Fatalf("normalized routing %+v", p.AccountRouting)
	}
	// Lookup returns a deep copy: mutating it cannot change the stored policy.
	p.AccountRouting.Accounts[0] = "changed"
	p.AccountRouting.Weights["a"] = 99
	p2, _ := s.Lookup("k1")
	if p2.AccountRouting.Accounts[0] != "a" || p2.AccountRouting.Weights["a"] != 3 {
		t.Fatalf("lookup exposed stored routing: %+v", p2.AccountRouting)
	}
	// Fixed allows a batch of accounts but no custom weights.
	for name, routing := range map[string]*AccountRouting{
		"unknown mode":      {Mode: "random", Accounts: []string{"a"}},
		"empty mode":        {Accounts: []string{"a"}},
		"fixed zero":        {Mode: "fixed"},
		"fixed weights":     {Mode: "fixed", Accounts: []string{"a"}, Weights: map[string]int{"a": 2}},
		"weighted empty":    {Mode: "weighted"},
		"duplicate account": {Mode: "weighted", Accounts: []string{"a", " a "}},
		"unknown weight":    {Mode: "weighted", Accounts: []string{"a"}, Weights: map[string]int{"b": 1}},
		"zero weight":       {Mode: "weighted", Accounts: []string{"a"}, Weights: map[string]int{"a": 0}},
	} {
		if err := (&Policy{AccountRouting: routing}).Validate(); err == nil {
			t.Errorf("%s: invalid routing accepted", name)
		}
	}
	// A fixed account routing may hold a batch of accounts.
	if err := s.SetPolicy("k2", &Policy{AccountRouting: &AccountRouting{Mode: "fixed", Accounts: []string{"a", "b"}, Shared: true}}); err != nil {
		t.Fatalf("shared fixed batch routing: %v", err)
	}
	if err := s.SetPolicy("k3", &Policy{AccountRouting: &AccountRouting{Mode: "fixed", Accounts: []string{"a", "b"}}}); err != nil {
		t.Fatalf("fixed batch routing: %v", err)
	}
}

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

// A key's concurrency slot comes back on release, after a failed request and
// after a panic: one HTTP request holds exactly one slot.
func TestBeginTurnConcurrencyReleasesOnEveryPath(t *testing.T) {
	s := NewMemory()
	if err := s.SetPolicy("k", &Policy{MaxConcurrent: 1}); err != nil {
		t.Fatal(err)
	}
	release, err := s.BeginTurn("k")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginTurn("k"); !errors.Is(err, ErrConcurrentLimit) {
		t.Fatalf("second turn = %v, want ErrConcurrentLimit", err)
	}
	var limit *LimitError
	if _, err := s.BeginTurn("k"); !errors.As(err, &limit) || limit.RetryAfter <= 0 {
		t.Fatalf("a concurrency refusal must carry a retry hint, got %v", err)
	}
	release()

	func() {
		release, err := s.BeginTurn("k")
		if err != nil {
			t.Fatalf("a released slot must be reusable: %v", err)
		}
		defer release()
		defer func() { _ = recover() }()
		panic("handler panic")
	}()

	release, err = s.BeginTurn("k")
	if err != nil {
		t.Fatalf("the slot must come back after a panic: %v", err)
	}
	release()
}

// RPM counts a rolling 60 seconds; once the oldest request leaves the window
// the next one is admitted, with a retry hint until then.
func TestBeginTurnRPMWindow(t *testing.T) {
	s := NewMemory()
	if err := s.SetPolicy("k", &Policy{RPM: 2}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	for i := range 2 {
		release, err := s.BeginTurn("k")
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		release()
	}
	_, err := s.BeginTurn("k")
	var limit *LimitError
	if !errors.Is(err, ErrRateLimit) || !errors.As(err, &limit) {
		t.Fatalf("third request = %v, want ErrRateLimit", err)
	}
	if limit.RetryAfter <= 0 || limit.RetryAfter > time.Minute {
		t.Fatalf("RetryAfter = %v, want within a minute", limit.RetryAfter)
	}
	now = now.Add(61 * time.Second)
	release, err := s.BeginTurn("k")
	if err != nil {
		t.Fatalf("after the window: %v", err)
	}
	release()
}

func TestPolicyRejectsNegativeConcurrencyAndRPM(t *testing.T) {
	for _, p := range []Policy{{MaxConcurrent: -1}, {RPM: -1}} {
		if err := p.Validate(); err == nil {
			t.Fatalf("policy %+v must not validate", p)
		}
	}
}

// A key's billing mode is upstream, local or empty (the gateway's), stored
// lowercase; anything else is refused.
func TestPolicyBillingMode(t *testing.T) {
	if err := (Policy{BillingMode: "free"}).Validate(); err == nil {
		t.Fatal("billing_mode free was accepted")
	}
	s := NewMemory()
	if err := s.SetPolicy("k", &Policy{BillingMode: " Local "}); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.Lookup("k"); p == nil || p.BillingMode != "local" {
		t.Fatalf("policy = %+v", p)
	}
}

// Per-key daily usage survives a restart in the same file, and the window
// keeps only the last 31 days.
func TestUsageDaysPersistAndExpire(t *testing.T) {
	file := filepath.Join(t.TempDir(), "policies.json")
	s := NewMemory()
	s.path = file
	s.RecordUsage("k", "2026-01-31", "claude-opus-5-5", 10, 20, 30, 5)
	s.RecordUsage("k", "2026-02-01", "claude-opus-5-5", 1, 2, 3, 4)
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	again, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	days := again.UsageDays("k")
	if len(days) != 2 || days[0].Day != "2026-01-31" || days[1].Day != "2026-02-01" {
		t.Fatalf("days = %+v", days)
	}
	use := days[1].Models["claude-opus-5-5"]
	if use == nil || use.Requests != 1 || use.Input != 1 || use.CacheRead != 2 || use.CacheWrite != 3 || use.Output != 4 {
		t.Fatalf("use = %+v", use)
	}

	// A record 32 days after 2026-02-01 keeps only that day and the new one.
	again.RecordUsage("k", "2026-03-05", "claude-sonnet-5", 7, 0, 0, 1)
	days = again.UsageDays("k")
	if len(days) != 1 || days[0].Day != "2026-03-05" || days[0].Models["claude-sonnet-5"] == nil {
		t.Fatalf("after expiry days = %+v", days)
	}
}

// allowed_ips accepts bare addresses and CIDRs, both families, and rejects
// anything that is neither.
func TestPolicyValidateAllowedIPs(t *testing.T) {
	for _, good := range [][]string{
		{"203.0.113.4"},
		{"203.0.113.0/24"},
		{"2001:db8::1"},
		{"2001:db8::/32"},
		{"::1"},
	} {
		if err := (Policy{AllowedIPs: good}).Validate(); err != nil {
			t.Errorf("%v: %v", good, err)
		}
	}
	for _, bad := range [][]string{
		{""},
		{"not-an-ip"},
		{"10.0.0.0/33"},
		{"2001:db8::/129"},
	} {
		if err := (Policy{AllowedIPs: bad}).Validate(); err == nil {
			t.Errorf("%v was accepted", bad)
		}
	}
}

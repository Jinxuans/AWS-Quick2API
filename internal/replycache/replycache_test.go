package replycache

import (
	"testing"
	"time"
)

func newOn(cfg Config) (*Cache, *time.Time) {
	c := New()
	now := time.Unix(1_000_000, 0)
	c.now = func() time.Time { return now }
	c.SetConfig(cfg)
	return c, &now
}

func TestDisabledCacheNeverHitsOrStores(t *testing.T) {
	c := New()
	c.Store("k", "hello")
	if r := c.Lookup("k"); r.Hit || r.Probe || c.Len() != 0 {
		t.Fatalf("a disabled cache served %+v with %d entries", r, c.Len())
	}
}

func TestStoreThenHitRotatesVariants(t *testing.T) {
	c, _ := newOn(Config{TTL: time.Hour, Variants: 3, Entries: 10})
	c.Store("k", "one")
	c.Store("k", "two")
	c.Store("k", "two") // a repeat adds no variant
	var got []string
	for range 4 {
		r := c.Lookup("k")
		if !r.Hit {
			t.Fatal("expected a hit")
		}
		got = append(got, r.Reply)
	}
	want := []string{"one", "two", "one", "two"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("hits %v, want %v", got, want)
		}
	}
}

func TestVariantsAreBounded(t *testing.T) {
	c, _ := newOn(Config{TTL: time.Hour, Variants: 2, Entries: 10})
	for _, r := range []string{"a", "b", "c"} {
		c.Store("k", r)
	}
	seen := map[string]bool{}
	for range 6 {
		seen[c.Lookup("k").Reply] = true
	}
	if seen["a"] || !seen["b"] || !seen["c"] {
		t.Fatalf("served %v, want only the newest two replies", seen)
	}
}

func TestEntryExpiresAfterTTL(t *testing.T) {
	c, now := newOn(Config{TTL: time.Minute, Variants: 1, Entries: 10})
	c.Store("k", "x")
	*now = now.Add(2 * time.Minute)
	if r := c.Lookup("k"); r.Hit || r.Probe {
		t.Fatalf("an expired entry answered %+v", r)
	}
	if c.Len() != 0 {
		t.Fatal("an expired entry must be dropped")
	}
}

func TestProbeSendsOneRequestUpstreamThenRefreshes(t *testing.T) {
	c, now := newOn(Config{TTL: time.Hour, Probe: 10 * time.Minute, Variants: 1, Entries: 10})
	c.Store("k", "x")
	*now = now.Add(5 * time.Minute)
	if !c.Lookup("k").Hit {
		t.Fatal("inside the probe interval an entry serves hits")
	}
	*now = now.Add(10 * time.Minute)
	if r := c.Lookup("k"); r.Hit || !r.Probe {
		t.Fatalf("past the probe interval got %+v, want a probe", r)
	}
	c.Store("k", "x") // the upstream confirmed it
	if !c.Lookup("k").Hit {
		t.Fatal("a verified entry serves hits again")
	}
}

func TestForgetDropsAProbedEntry(t *testing.T) {
	c, now := newOn(Config{TTL: time.Hour, Probe: time.Minute, Variants: 1, Entries: 10})
	c.Store("k", "x")
	*now = now.Add(2 * time.Minute)
	if !c.Lookup("k").Probe {
		t.Fatal("want a probe")
	}
	c.Forget("k")
	if r := c.Lookup("k"); r.Hit || r.Probe {
		t.Fatalf("a forgotten entry answered %+v", r)
	}
}

func TestZeroProbeNeverProbes(t *testing.T) {
	c, now := newOn(Config{TTL: 24 * time.Hour, Variants: 1, Entries: 10})
	c.Store("k", "x")
	*now = now.Add(20 * time.Hour)
	if r := c.Lookup("k"); !r.Hit {
		t.Fatalf("got %+v, want a hit", r)
	}
}

func TestLeastRecentlyUsedEntryIsEvicted(t *testing.T) {
	c, _ := newOn(Config{TTL: time.Hour, Variants: 1, Entries: 2})
	c.Store("a", "1")
	c.Store("b", "2")
	c.Lookup("a") // a is now the most recent
	c.Store("c", "3")
	if c.Lookup("b").Hit || !c.Lookup("a").Hit || !c.Lookup("c").Hit {
		t.Fatal("the least recently used entry (b) must be the one evicted")
	}
}

func TestLoweringTheConfigTrimsAtOnce(t *testing.T) {
	c, _ := newOn(Config{TTL: time.Hour, Variants: 3, Entries: 3})
	for _, k := range []string{"a", "b", "c"} {
		c.Store(k, "1")
		c.Store(k, "2")
	}
	c.SetConfig(Config{TTL: time.Hour, Variants: 1, Entries: 1})
	if c.Len() != 1 {
		t.Fatalf("%d entries after lowering the bound to 1", c.Len())
	}
	c.SetConfig(Config{})
	if c.Len() != 0 || c.Enabled() {
		t.Fatal("turning the cache off must drop everything")
	}
}

func TestKeyBoundariesMatter(t *testing.T) {
	if Key("ab", "c") == Key("a", "bc") {
		t.Fatal("the key must tell apart parts that concatenate alike")
	}
	if Key("a", "b") != Key("a", "b") {
		t.Fatal("the key must be stable")
	}
}

func TestEmptyReplyIsNotStored(t *testing.T) {
	c, _ := newOn(Config{TTL: time.Hour, Variants: 1, Entries: 10})
	c.Store("k", "")
	if c.Len() != 0 {
		t.Fatal("an empty reply must not be cached")
	}
}

package tokens

import (
	"math"
	"sync"
	"time"
)

// Bill is what a prompt costs under prompt caching: the tokens read from the
// cache, written to it (for five minutes or for an hour), and processed
// without it.
type Bill struct {
	Input        int
	CacheRead    int
	CacheWrite   int // written for five minutes
	CacheWrite1h int // written for an hour
}

// Rules are how a prompt is cached.
type Rules struct {
	// Automatic caches every prefix of every prompt, the way OpenAI does: a
	// request reads the longest prefix a recent one sent, in steps of
	// automaticStep tokens, and writing costs nothing extra. Without it only
	// the prefixes the client marked (cache_control) are written, the way
	// Anthropic does.
	Automatic bool
	// MinTokens is the shortest prefix the cache keeps.
	MinTokens int
}

const (
	// lookback is how many blocks up to a breakpoint Anthropic searches for
	// a cached prefix.
	lookback = 20
	// automaticTTL is how long an automatically cached prefix lasts unused.
	automaticTTL = 5 * time.Minute
	// automaticStep is how finely an automatic cache read is counted.
	automaticStep = 128
	// maxEntries bounds the prefixes one scope keeps; past it, the expired
	// ones go, then any.
	maxEntries = 1 << 16
	// sweepEvery spaces the sweeps that drop expired prefixes everywhere.
	sweepEvery = time.Minute
)

// Cache keeps the prompt prefixes each scope (an API key and a model) has in
// the cache Anthropic or OpenAI would keep for it, so that a request is
// billed as either would bill it. It lives in memory: a restart empties it,
// and the next request of each conversation writes its prefix again.
type Cache struct {
	mu      sync.Mutex
	scopes  map[string]map[[2]uint64]cacheEntry
	sweepAt time.Time
	now     func() time.Time
}

type cacheEntry struct {
	ttl     time.Duration // how long it lasts unused
	expires time.Time
}

// NewCache returns an empty cache.
func NewCache() *Cache {
	return &Cache{scopes: map[string]map[[2]uint64]cacheEntry{}, now: time.Now}
}

// Price returns what p costs in scope now. Its commit records the prefixes
// the request wrote and refreshes the one it read; call it once the request
// is billed, and a request that failed before anything was billed leaves the
// cache as it was.
func (c *Cache) Price(scope string, p Prompt, rules Rules) (Bill, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if now.After(c.sweepAt) {
		c.sweep(now)
	}
	entries := c.scopes[scope]
	cached := func(i int) bool {
		e, ok := entries[p.blocks[i].prefix]
		return ok && now.Before(e.expires)
	}
	total := 0.0
	if len(p.blocks) > 0 {
		total = p.blocks[len(p.blocks)-1].end
	}
	minimum := float64(rules.MinTokens)
	var once sync.Once
	if rules.Automatic {
		read := -1
		for i := len(p.blocks) - 1; i >= 0; i-- {
			if cached(i) {
				read = i
				break
			}
		}
		bill := Bill{}
		if read >= 0 {
			bill.CacheRead = int(math.Floor(p.blocks[read].end/automaticStep) * automaticStep)
		}
		bill.Input = max(0, round(total)-bill.CacheRead)
		return bill, func() {
			once.Do(func() {
				c.record(scope, func(entries map[[2]uint64]cacheEntry, now time.Time) {
					for _, b := range p.blocks {
						if b.end >= minimum {
							entries[b.prefix] = cacheEntry{ttl: automaticTTL, expires: now.Add(automaticTTL)}
						}
					}
				})
			})
		}
	}

	// The longest cached prefix up to lookback blocks before a breakpoint.
	read := -1
	for i, b := range p.blocks {
		if b.ttl == 0 {
			continue
		}
		for j := i; j > i-lookback && j > read && j >= 0; j-- {
			if cached(j) {
				read = j
				break
			}
		}
	}
	covered := 0.0
	if read >= 0 {
		covered = p.blocks[read].end
	}
	readTokens := covered
	// Each breakpoint past the read writes what lies between it and the
	// prefix before it, for the breakpoint's time to live.
	var write5m, write1h float64
	var writes []int
	for i, b := range p.blocks {
		if b.ttl == 0 || i <= read || b.end < minimum {
			continue
		}
		if b.ttl >= time.Hour {
			write1h += b.end - covered
		} else {
			write5m += b.end - covered
		}
		covered = b.end
		writes = append(writes, i)
	}
	bill := Bill{CacheRead: round(readTokens), CacheWrite: round(write5m), CacheWrite1h: round(write1h)}
	bill.Input = max(0, round(total)-bill.CacheRead-bill.CacheWrite-bill.CacheWrite1h)
	return bill, func() {
		once.Do(func() {
			c.record(scope, func(entries map[[2]uint64]cacheEntry, now time.Time) {
				if read >= 0 {
					// A hit keeps the prefix for its time to live again.
					if e, ok := entries[p.blocks[read].prefix]; ok {
						e.expires = now.Add(e.ttl)
						entries[p.blocks[read].prefix] = e
					}
				}
				for _, i := range writes {
					b := p.blocks[i]
					ttl := b.ttl
					if e, ok := entries[b.prefix]; ok && now.Before(e.expires) && e.ttl > ttl {
						ttl = e.ttl
					}
					entries[b.prefix] = cacheEntry{ttl: ttl, expires: now.Add(ttl)}
				}
			})
		})
	}
}

// record changes scope's prefixes under the lock and keeps them within
// maxEntries.
func (c *Cache) record(scope string, change func(map[[2]uint64]cacheEntry, time.Time)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	entries := c.scopes[scope]
	if entries == nil {
		entries = map[[2]uint64]cacheEntry{}
		c.scopes[scope] = entries
	}
	change(entries, now)
	if len(entries) <= maxEntries {
		return
	}
	for name, e := range entries {
		if !now.Before(e.expires) {
			delete(entries, name)
		}
	}
	for name := range entries {
		if len(entries) <= maxEntries*3/4 {
			break
		}
		delete(entries, name)
	}
}

// sweep drops every expired prefix and every scope left empty.
func (c *Cache) sweep(now time.Time) {
	for scope, entries := range c.scopes {
		for name, e := range entries {
			if !now.Before(e.expires) {
				delete(entries, name)
			}
		}
		if len(entries) == 0 {
			delete(c.scopes, scope)
		}
	}
	c.sweepAt = now.Add(sweepEvery)
}

// Package replycache keeps the replies of short, self-contained requests (a
// greeting, a one-line arithmetic probe) so that a repeat is answered without
// a Quick session.
//
// A hit must not hide an outage. The caller checks that an account could serve
// the request before it asks for a hit, and every entry is re-verified
// against Quick once its probe interval passes: Lookup then reports a miss
// with Probe set, the caller runs the request upstream and Store refreshes the
// entry, or Forget drops it after a failure.
package replycache

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

// Config sets how the cache behaves. The zero value is a disabled cache.
type Config struct {
	// TTL is how long an entry lives after it was last verified; <= 0 turns
	// the cache off.
	TTL time.Duration
	// Probe is how long after its last verification an entry stops serving
	// hits, so that the next request goes upstream and re-verifies it;
	// <= 0 never probes.
	Probe time.Duration
	// Variants is how many different replies one request keeps; hits rotate
	// through them. At least 1.
	Variants int
	// Entries bounds the number of requests kept, least recently used out
	// first. At least 1.
	Entries int
}

func (c Config) normalized() Config {
	if c.Variants < 1 {
		c.Variants = 1
	}
	if c.Entries < 1 {
		c.Entries = 1
	}
	return c
}

type entry struct {
	key      string
	replies  []string
	next     int       // variant the next hit serves
	verified time.Time // when an upstream reply last confirmed the entry
	elem     *list.Element
}

// Cache is safe for concurrent use.
type Cache struct {
	mu      sync.Mutex
	cfg     Config
	entries map[string]*entry
	lru     *list.List // front = most recently used; values are *entry
	now     func() time.Time
}

// New returns a disabled cache; call SetConfig to turn it on.
func New() *Cache {
	return &Cache{
		entries: make(map[string]*entry),
		lru:     list.New(),
		now:     time.Now,
	}
}

// SetConfig applies a new configuration. Turning the cache off drops every
// entry; lowering Variants or Entries trims at once.
func (c *Cache) SetConfig(cfg Config) {
	cfg = cfg.normalized()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cfg = cfg
	if cfg.TTL <= 0 {
		c.entries = make(map[string]*entry)
		c.lru.Init()
		return
	}
	for _, e := range c.entries {
		if len(e.replies) > cfg.Variants {
			e.replies = e.replies[len(e.replies)-cfg.Variants:]
			e.next = 0
		}
	}
	for len(c.entries) > cfg.Entries {
		c.evictOldestLocked()
	}
}

// Enabled reports whether the cache is on.
func (c *Cache) Enabled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfg.TTL > 0
}

// Len is how many requests are cached.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Key hashes the parts of a request that decide its reply. Each part is
// length-prefixed so that ("ab", "c") and ("a", "bc") differ.
func Key(parts ...string) string {
	h := sha256.New()
	var n [8]byte
	for _, p := range parts {
		l := uint64(len(p))
		for i := range n {
			n[i] = byte(l >> (8 * i))
		}
		h.Write(n[:])
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Result is the outcome of a Lookup.
type Result struct {
	// Reply is the cached reply when Hit.
	Reply string
	// Hit reports that Reply may be served.
	Hit bool
	// Probe reports an entry that is due for re-verification: no hit, the
	// caller runs the request upstream and calls Store with a successful
	// reply, or Forget after a failure.
	Probe bool
}

// Lookup looks the key up. A hit moves the entry to the front of the LRU and
// rotates through its variants.
func (c *Cache) Lookup(key string) Result {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cfg.TTL <= 0 {
		return Result{}
	}
	e := c.entries[key]
	if e == nil {
		return Result{}
	}
	now := c.now()
	age := now.Sub(e.verified)
	if age > c.cfg.TTL {
		c.removeLocked(e)
		return Result{}
	}
	if c.cfg.Probe > 0 && age > c.cfg.Probe {
		return Result{Probe: true}
	}
	if len(e.replies) == 0 {
		return Result{}
	}
	reply := e.replies[e.next%len(e.replies)]
	e.next = (e.next + 1) % len(e.replies)
	c.lru.MoveToFront(e.elem)
	return Result{Reply: reply, Hit: true}
}

// Store records a reply the upstream produced for key. It refreshes the
// entry's verification time and adds the reply as a variant when it is new;
// once Variants replies are held the oldest one makes room.
func (c *Cache) Store(key, reply string) {
	if reply == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cfg.TTL <= 0 {
		return
	}
	now := c.now()
	e := c.entries[key]
	if e == nil {
		e = &entry{key: key}
		e.elem = c.lru.PushFront(e)
		c.entries[key] = e
		for len(c.entries) > c.cfg.Entries {
			c.evictOldestLocked()
		}
	} else {
		c.lru.MoveToFront(e.elem)
	}
	e.verified = now
	for _, existing := range e.replies {
		if existing == reply {
			return
		}
	}
	e.replies = append(e.replies, reply)
	if len(e.replies) > c.cfg.Variants {
		e.replies = e.replies[len(e.replies)-c.cfg.Variants:]
	}
	e.next = 0
}

// Forget drops the key, for a request that failed upstream when it was probed,
// and reports whether there was an entry to drop.
func (c *Cache) Forget(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[key]
	if e == nil {
		return false
	}
	c.removeLocked(e)
	return true
}

func (c *Cache) removeLocked(e *entry) {
	delete(c.entries, e.key)
	c.lru.Remove(e.elem)
}

func (c *Cache) evictOldestLocked() {
	back := c.lru.Back()
	if back == nil {
		return
	}
	c.removeLocked(back.Value.(*entry))
}

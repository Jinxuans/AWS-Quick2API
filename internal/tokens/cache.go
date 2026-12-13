package tokens

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash/crc32"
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
// billed as either would bill it. It lives in memory; Save and Load carry it
// across a restart.
type Cache struct {
	mu      sync.Mutex
	scopes  map[scopeID]map[[2]uint64]cacheEntry
	sweepAt time.Time
	now     func() time.Time
	// changed says a request wrote to the cache since the last Save or
	// Load; saveMu keeps a slow save from landing after a later one.
	changed bool
	saveMu  sync.Mutex
}

type cacheEntry struct {
	ttl     time.Duration // how long it lasts unused
	expires time.Time
}

// scopeID names a scope by its SHA-256 cut to 128 bits, so neither the cache
// nor the file it is saved to holds the API key a scope names.
type scopeID [16]byte

func scopeOf(scope string) scopeID {
	sum := sha256.Sum256([]byte(scope))
	return scopeID(sum[:16])
}

// NewCache returns an empty cache.
func NewCache() *Cache {
	return &Cache{scopes: map[scopeID]map[[2]uint64]cacheEntry{}, now: time.Now}
}

// Price returns what p costs in scope now. Its commit records the prefixes
// the request wrote and refreshes the one it read; call it once the request
// is billed, and a request that failed before anything was billed leaves the
// cache as it was.
func (c *Cache) Price(scope string, p Prompt, rules Rules) (Bill, func()) {
	id := scopeOf(scope)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if now.After(c.sweepAt) {
		c.sweep(now)
	}
	entries := c.scopes[id]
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
				c.record(id, func(entries map[[2]uint64]cacheEntry, now time.Time) {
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
			c.record(id, func(entries map[[2]uint64]cacheEntry, now time.Time) {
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
func (c *Cache) record(scope scopeID, change func(map[[2]uint64]cacheEntry, time.Time)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	entries := c.scopes[scope]
	if entries == nil {
		entries = map[[2]uint64]cacheEntry{}
		c.scopes[scope] = entries
	}
	change(entries, now)
	c.changed = true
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

// A saved cache is cacheMagic, then each scope: its scopeID, the number of
// its prefixes and each prefix (its name, its time to live in seconds and
// when it expires in Unix milliseconds, both varints), and last the CRC-32C
// of everything before it. The magic's last byte is the format's version;
// prefixHash's names are part of the format.
var (
	cacheMagic    = []byte("quick2api prompt cache\x01")
	cacheChecksum = crc32.MakeTable(crc32.Castagnoli)
	errDamaged    = errors.New("the saved prompt cache is damaged")
)

// smallestEntry is the fewest bytes a saved prefix takes.
const smallestEntry = 16 + 1 + 1

// Save hands write the cache's unexpired prefixes when a request wrote to it
// since the last save or Load; it calls nothing otherwise. A write that
// fails leaves them due for the next save.
func (c *Cache) Save(write func([]byte) error) error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	c.mu.Lock()
	if !c.changed {
		c.mu.Unlock()
		return nil
	}
	data := c.encode(c.now())
	c.changed = false
	c.mu.Unlock()
	if err := write(data); err != nil {
		c.mu.Lock()
		c.changed = true
		c.mu.Unlock()
		return err
	}
	return nil
}

func (c *Cache) encode(now time.Time) []byte {
	size := len(cacheMagic) + crc32.Size
	for _, entries := range c.scopes {
		size += len(scopeID{}) + binary.MaxVarintLen64 + len(entries)*(16+2*binary.MaxVarintLen64)
	}
	out := make([]byte, 0, size)
	out = append(out, cacheMagic...)
	for id, entries := range c.scopes {
		live := 0
		for _, e := range entries {
			if now.Before(e.expires) {
				live++
			}
		}
		if live == 0 {
			continue
		}
		out = append(out, id[:]...)
		out = binary.AppendUvarint(out, uint64(live))
		for name, e := range entries {
			if !now.Before(e.expires) {
				continue
			}
			out = binary.LittleEndian.AppendUint64(out, name[0])
			out = binary.LittleEndian.AppendUint64(out, name[1])
			out = binary.AppendUvarint(out, uint64(e.ttl/time.Second))
			out = binary.AppendVarint(out, e.expires.UnixMilli())
		}
	}
	return binary.LittleEndian.AppendUint32(out, crc32.Checksum(out, cacheChecksum))
}

// Load replaces the cache with the unexpired prefixes data holds, as Save
// handed them over. Data it cannot read leaves the cache as it was.
func (c *Cache) Load(data []byte) error {
	if len(data) < len(cacheMagic)+crc32.Size || !bytes.Equal(data[:len(cacheMagic)], cacheMagic) {
		return errors.New("not a saved prompt cache of this version")
	}
	body := data[:len(data)-crc32.Size]
	if crc32.Checksum(body, cacheChecksum) != binary.LittleEndian.Uint32(data[len(body):]) {
		return errDamaged
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	scopes := map[scopeID]map[[2]uint64]cacheEntry{}
	for r := body[len(cacheMagic):]; len(r) > 0; {
		if len(r) < len(scopeID{}) {
			return errDamaged
		}
		id := scopeID(r[:len(scopeID{})])
		r = r[len(id):]
		count, n := binary.Uvarint(r)
		if n <= 0 || count > uint64(len(r)-n)/smallestEntry {
			return errDamaged
		}
		r = r[n:]
		entries := make(map[[2]uint64]cacheEntry, min(count, maxEntries))
		for range count {
			if len(r) < 16 {
				return errDamaged
			}
			name := [2]uint64{binary.LittleEndian.Uint64(r), binary.LittleEndian.Uint64(r[8:])}
			r = r[16:]
			ttl, n := binary.Uvarint(r)
			if n <= 0 {
				return errDamaged
			}
			r = r[n:]
			expires, n := binary.Varint(r)
			if n <= 0 {
				return errDamaged
			}
			r = r[n:]
			e := cacheEntry{ttl: time.Duration(ttl) * time.Second, expires: time.UnixMilli(expires)}
			if now.Before(e.expires) && len(entries) < maxEntries {
				entries[name] = e
			}
		}
		if len(entries) > 0 {
			scopes[id] = entries
		}
	}
	c.scopes = scopes
	c.changed = false
	c.sweepAt = now.Add(sweepEvery)
	return nil
}

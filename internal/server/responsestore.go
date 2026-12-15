package server

import (
	"bytes"
	"container/heap"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// responseStoreTTL is how long a stored response may be chained from or
	// read back. Long enough for an agent's multi-turn run, short enough that
	// a shared gateway does not hold conversations for a day.
	responseStoreTTL = time.Hour
	// responseStoreMaxBytes bounds the whole store by the size of the JSON it
	// holds; the oldest entry is evicted first.
	responseStoreMaxBytes = 64 << 20
	// responseStoreKeyMaxBytes bounds one inference key. A heavy customer is
	// evicted within its own share before it can push another customer out.
	responseStoreKeyMaxBytes = 16 << 20
)

// storedResponse is one response a client may chain from: the object it was
// given, the input items this turn added, and the id of the response before
// it. Keeping only the new items makes a long conversation cost one entry per
// turn instead of a copy of the whole chain.
type storedResponse struct {
	id string
	// keyHash namespaces the entry; deadline is when it may no longer be
	// chained from, moved forward each time a chain through it resolves.
	keyHash  string
	deadline time.Time
	parent   string
	object   map[string]any
	input    []json.RawMessage
	size     int
}

// expiryQueue orders the stored responses by deadline. Every entry is queued
// exactly once; refreshing a walked chain moves its deadlines and repairs the
// queue in place (heap.Fix), so its size stays the store's.
type expiryQueue struct {
	store *responseStore
	ids   []string
	index map[string]int
}

func (q *expiryQueue) Len() int { return len(q.ids) }

func (q *expiryQueue) Less(i, j int) bool {
	return q.store.entries[q.ids[i]].deadline.Before(q.store.entries[q.ids[j]].deadline)
}

func (q *expiryQueue) Swap(i, j int) {
	q.ids[i], q.ids[j] = q.ids[j], q.ids[i]
	q.index[q.ids[i]] = i
	q.index[q.ids[j]] = j
}

func (q *expiryQueue) Push(x any) {
	id := x.(string)
	q.index[id] = len(q.ids)
	q.ids = append(q.ids, id)
}

func (q *expiryQueue) Pop() any {
	last := len(q.ids) - 1
	id := q.ids[last]
	q.ids = q.ids[:last]
	delete(q.index, id)
	return id
}

// responseStore keeps recent Responses API responses in memory for
// previous_response_id and GET /v1/responses/{id}. Entries are namespaced by
// the hash of the inference key that created them: one customer must never
// read or chain from another customer's conversation.
type responseStore struct {
	mu          sync.Mutex
	ttl         time.Duration
	maxBytes    int
	keyMaxBytes int
	now         func() time.Time
	// debug logs the entries a key cannot keep; the console's debug switch.
	debug    atomic.Bool
	entries  map[string]*storedResponse
	order    []string            // every id, oldest first
	keyOrder map[string][]string // one key's ids, oldest first
	bytes    int
	keyBytes map[string]int
	expiries expiryQueue // every live id, earliest deadline first
}

// SetResponseStoreDebug turns on the response store's debug logging: an entry
// refused because a key cannot hold it.
func (s *Server) SetResponseStoreDebug(on bool) { s.responses.debug.Store(on) }

func newResponseStore() *responseStore {
	store := &responseStore{
		ttl:         responseStoreTTL,
		maxBytes:    responseStoreMaxBytes,
		keyMaxBytes: responseStoreKeyMaxBytes,
		now:         time.Now,
		entries:     make(map[string]*storedResponse),
		keyOrder:    make(map[string][]string),
		keyBytes:    make(map[string]int),
	}
	store.expiries = expiryQueue{store: store, index: make(map[string]int)}
	return store
}

// put stores one finished response under its key, chained to parent, for one
// TTL from now. It reports the deadline and whether the entry was kept.
func (s *responseStore) put(id, keyHash, parent string, object map[string]any, input []json.RawMessage) (time.Time, bool) {
	return s.insert(id, keyHash, parent, object, input, time.Time{})
}

// insert stores one response. A zero deadline means one TTL from now; an
// entry whose deadline has passed is not stored. An entry larger than the
// share one key may hold is not stored either: keeping it would evict every
// other conversation for nothing.
func (s *responseStore) insert(id, keyHash, parent string, object map[string]any, input []json.RawMessage, deadline time.Time) (time.Time, bool) {
	if id == "" || object == nil {
		return time.Time{}, false
	}
	encoded, err := json.Marshal(object)
	if err != nil {
		return time.Time{}, false
	}
	// The output items live inside the object's own JSON, so only this turn's
	// new input is counted beside it: every item is counted exactly once.
	size := len(encoded)
	for _, item := range input {
		size += len(item)
	}
	// An entry larger than one key's share can never be kept: storing it would
	// evict every other answer that key has, and then itself.
	if limit := min(s.maxBytes, s.keyMaxBytes); size > limit {
		if s.debug.Load() {
			log.Printf("[responses] response %s is %d bytes, over the %d-byte budget one key holds; not stored", id, size, limit)
		}
		return time.Time{}, false
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if deadline.IsZero() {
		deadline = s.now().Add(s.ttl)
	}
	s.expireLocked()
	if !s.now().Before(deadline) {
		return time.Time{}, false
	}
	s.dropLocked([]string{id})
	s.entries[id] = &storedResponse{
		id: id, keyHash: keyHash, deadline: deadline, parent: parent,
		object: object, input: input, size: size,
	}
	s.order = append(s.order, id)
	s.keyOrder[keyHash] = append(s.keyOrder[keyHash], id)
	s.bytes += size
	s.keyBytes[keyHash] += size
	heap.Push(&s.expiries, id)

	// A key over its own share loses its oldest entries first; other keys are
	// untouched until the global bound is exceeded. Each bound drops its whole
	// prefix in one pass instead of rewriting the order slice per entry.
	s.trimKeyLocked(keyHash)
	s.trimGlobalLocked()
	return deadline, true
}

// responseTail is one stored response as a successor process receives it
// (handoff.go): everything put needs to rebuild the entry, with the deadline
// it had, so a chain is neither shortened nor stretched by the move.
type responseTail struct {
	ID       string            `json:"id"`
	KeyHash  string            `json:"key_hash"`
	Parent   string            `json:"parent,omitempty"`
	Object   json.RawMessage   `json:"object"`
	Input    []json.RawMessage `json:"input,omitempty"`
	Deadline int64             `json:"deadline_unix_nano"`
}

func newResponseTail(id, keyHash, parent string, object map[string]any, input []json.RawMessage, deadline time.Time) (responseTail, bool) {
	encoded, err := json.Marshal(object)
	if err != nil {
		return responseTail{}, false
	}
	return responseTail{ID: id, KeyHash: keyHash, Parent: parent, Object: encoded, Input: input, Deadline: deadline.UnixNano()}, true
}

// export lists the live entries oldest first, so importing them in order
// recreates the store's eviction order and every parent before its children.
func (s *responseStore) export() []responseTail {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	out := make([]responseTail, 0, len(s.order))
	for _, id := range s.order {
		entry, ok := s.entries[id]
		if !ok {
			continue
		}
		if tail, ok := newResponseTail(entry.id, entry.keyHash, entry.parent, entry.object, entry.input, entry.deadline); ok {
			out = append(out, tail)
		}
	}
	return out
}

// importTail stores an exported entry under this store's own limits: one that
// has expired, or that no longer fits a key's share, is dropped like any put.
func (s *responseStore) importTail(t responseTail) error {
	// Numbers stay as written, so an id or timestamp past 2^53 survives the move.
	decoder := json.NewDecoder(bytes.NewReader(t.Object))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil {
		return fmt.Errorf("response %s: %w", t.ID, err)
	}
	s.insert(t.ID, t.KeyHash, t.Parent, object, t.Input, time.Unix(0, t.Deadline))
	return nil
}

// trimKeyLocked drops one key's oldest entries until it fits its own share.
func (s *responseStore) trimKeyLocked(keyHash string) {
	over := s.keyBytes[keyHash] - s.keyMaxBytes
	if over <= 0 {
		return
	}
	var drop []string
	for _, id := range s.keyOrder[keyHash] {
		if over <= 0 {
			break
		}
		entry, ok := s.entries[id]
		if !ok {
			continue
		}
		over -= entry.size
		drop = append(drop, id)
	}
	s.dropLocked(drop)
}

// trimGlobalLocked drops the store's oldest entries until it fits maxBytes.
func (s *responseStore) trimGlobalLocked() {
	over := s.bytes - s.maxBytes
	if over <= 0 {
		return
	}
	var drop []string
	for _, id := range s.order {
		if over <= 0 {
			break
		}
		entry, ok := s.entries[id]
		if !ok {
			continue
		}
		over -= entry.size
		drop = append(drop, id)
	}
	s.dropLocked(drop)
}

// get resolves id for the key that created it. A chain is only usable while
// every ancestor is still stored: a partial chain would answer a different
// conversation, so an evicted ancestor makes the descendant not found.
func (s *responseStore) get(id, keyHash string) (*storedResponse, []json.RawMessage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	chain := make([]*storedResponse, 0, 4)
	seen := make(map[string]bool, 4)
	current := id
	// A chain cannot be longer than the store: entries and seen already stop a
	// corrupt one, and this only bounds the walk if both ever fail.
	for hops := 0; ; hops++ {
		if hops >= len(s.entries) || seen[current] {
			return nil, nil, false
		}
		seen[current] = true
		entry, ok := s.entries[current]
		if !ok {
			return nil, nil, false
		}
		if s.expiredLocked(entry) {
			s.dropLocked([]string{current})
			return nil, nil, false
		}
		if entry.keyHash != keyHash {
			return nil, nil, false
		}
		chain = append(chain, entry)
		if entry.parent == "" {
			break
		}
		current = entry.parent
	}
	// The conversation is alive: keep it and every response it chained from
	// for another TTL, so an active agent run never loses its root.
	deadline := s.now().Add(s.ttl)
	for _, entry := range chain {
		entry.deadline = deadline
		heap.Fix(&s.expiries, s.expiries.index[entry.id])
	}
	items := make([]json.RawMessage, 0, len(chain)*2)
	for i := len(chain) - 1; i >= 0; i-- {
		items = append(items, chain[i].input...)
		items = append(items, responseOutputItems(chain[i].object)...)
	}
	return chain[0], items, true
}

func (s *responseStore) delete(id, keyHash string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.entries[id]
	if !ok || entry.keyHash != keyHash || s.expiredLocked(entry) {
		return false
	}
	s.dropLocked([]string{id})
	return true
}

func (s *responseStore) expiredLocked(entry *storedResponse) bool {
	return !s.now().Before(entry.deadline)
}

// expireLocked drops every entry whose deadline has passed. The queue orders
// them, so the whole expired cohort leaves in one pass, and dropLocked rewrites
// the order indexes once instead of once per entry.
func (s *responseStore) expireLocked() {
	var expired []string
	for len(s.expiries.ids) > 0 {
		entry, ok := s.entries[s.expiries.ids[0]]
		if ok && !s.expiredLocked(entry) {
			break
		}
		expired = append(expired, heap.Pop(&s.expiries).(string))
	}
	s.dropLocked(expired)
}

// dropLocked removes the named entries and rewrites each order index once, so
// dropping a cohort costs one pass instead of one copy per entry.
func (s *responseStore) dropLocked(ids []string) {
	if len(ids) == 0 {
		return
	}
	drop := make(map[string]bool, len(ids))
	touched := make(map[string]bool, len(ids))
	for _, id := range ids {
		if drop[id] {
			continue
		}
		entry, ok := s.entries[id]
		if !ok {
			continue
		}
		drop[id] = true
		if i, queued := s.expiries.index[id]; queued {
			heap.Remove(&s.expiries, i)
		}
		delete(s.entries, id)
		s.bytes -= entry.size
		s.keyBytes[entry.keyHash] -= entry.size
		if s.keyBytes[entry.keyHash] <= 0 {
			delete(s.keyBytes, entry.keyHash)
		}
		touched[entry.keyHash] = true
	}
	if len(drop) == 0 {
		return
	}
	s.order = removeStoredIDs(s.order, drop)
	for keyHash := range touched {
		ids, ok := s.keyOrder[keyHash]
		if !ok {
			continue
		}
		if ids = removeStoredIDs(ids, drop); len(ids) == 0 {
			delete(s.keyOrder, keyHash)
		} else {
			s.keyOrder[keyHash] = ids
		}
	}
}

// removeStoredIDs drops the named ids in one pass, keeping the order.
func removeStoredIDs(ids []string, drop map[string]bool) []string {
	kept := ids[:0]
	for _, id := range ids {
		if !drop[id] {
			kept = append(kept, id)
		}
	}
	return kept
}

// responseOutputItems reads the output items out of a stored response object.
func responseOutputItems(object map[string]any) []json.RawMessage {
	outputs, _ := object["output"].([]any)
	items := make([]json.RawMessage, 0, len(outputs))
	for _, output := range outputs {
		encoded, err := json.Marshal(output)
		if err != nil {
			continue
		}
		items = append(items, encoded)
	}
	return items
}

// responseInputItems turns a request's input into items: a plain string is one
// user message, an array is its items, and anything else has none.
func responseInputItems(raw json.RawMessage) []json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err == nil {
		return items
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil || text == "" {
		return nil
	}
	content, _ := json.Marshal(text)
	item, _ := json.Marshal(map[string]any{"type": "message", "role": "user", "content": json.RawMessage(content)})
	return []json.RawMessage{item}
}

// appendResponseInput is the input of a turn that names previous_response_id:
// the stored chain, then this turn's own input.
func appendResponseInput(chain []json.RawMessage, raw json.RawMessage) (json.RawMessage, error) {
	items := make([]json.RawMessage, 0, len(chain)+2)
	items = append(items, chain...)
	items = append(items, responseInputItems(raw)...)
	return json.Marshal(items)
}

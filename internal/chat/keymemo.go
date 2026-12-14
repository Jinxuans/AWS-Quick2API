package chat

import (
	"crypto/sha256"
	"encoding"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash"
	"hash/maphash"
	"sync"
)

// keyMemo remembers how far Key's SHA-256 got through each history it keyed:
// the hash's state after the history's messages, named by the identity and
// the messages (historyName). The messages come ahead of the model and the
// system prompt in what Key hashes, so the key of a history the memo names, or
// of one extending it, starts from that state and encodes and hashes only the
// messages after it, whatever its model and system prompt.
//
// A request takes several keys of one history (its account's and its sticky
// key, the conversation log's, at its start and its end), and a conversation's
// next turn extends the history its last turn keyed: encoding and hashing every
// history whole was 14% of the gateway's CPU (production, 2026-12-14).
type keyMemo struct {
	seeds [2]maphash.Seed
	limit int
	mu    sync.Mutex
	// states holds at most limit names; old is the generation before.
	states, old map[historyName][]byte
}

// historyName names an identity and the messages after it: 128 bits of
// randomly seeded hash, so two histories share a name with a chance of 2^-128.
type historyName [2]uint64

// keyMemoLimit bounds the memo to two generations of 16,384 states of 108
// bytes, about 6 MB; a request adds a few.
const keyMemoLimit = 1 << 14

var keyStates = newKeyMemo(keyMemoLimit)

func newKeyMemo(limit int) *keyMemo {
	return &keyMemo{
		seeds:  [2]maphash.Seed{maphash.MakeSeed(), maphash.MakeSeed()},
		limit:  limit,
		states: make(map[historyName][]byte),
		old:    make(map[historyName][]byte),
	}
}

// key is Key of normalized messages: the SHA-256 of
// {"identity":…,"messages":[…],"model":…,"system":…} as json.Marshal writes
// that object, the messages canonical.
func (k *keyMemo) key(identity, model, system string, messages []Message) string {
	names := k.names(identity, messages)
	h := sha256.New()
	from := k.resume(h, names)
	if from == 0 {
		h.Write([]byte(`{"identity":`))
		h.Write(jsonString(identity))
		h.Write([]byte(`,"messages":[`))
	}
	for i := from; i < len(messages); i++ {
		if i > 0 {
			h.Write([]byte{','})
		}
		encoded, _ := json.Marshal(canonicalMessage(messages[i]))
		h.Write(encoded)
	}
	if from < len(messages) {
		k.remember(names[len(messages)], h)
	}
	h.Write([]byte(`],"model":`))
	h.Write(jsonString(model))
	h.Write([]byte(`,"system":`))
	h.Write(jsonString(system))
	h.Write([]byte{'}'})
	return hex.EncodeToString(h.Sum(nil))
}

func jsonString(s string) []byte {
	encoded, _ := json.Marshal(s)
	return encoded
}

// resume sets h to the state after the longest prefix of the history the memo
// names and returns that prefix's length; with none it returns 0 and leaves h
// as it was.
func (k *keyMemo) resume(h hash.Hash, names []historyName) int {
	k.mu.Lock()
	defer k.mu.Unlock()
	for n := len(names) - 1; n > 0; n-- {
		state, ok := k.states[names[n]]
		if !ok {
			if state, ok = k.old[names[n]]; ok {
				k.put(names[n], state)
			}
		}
		if ok {
			// A state MarshalBinary made for a SHA-256 always restores.
			_ = h.(encoding.BinaryUnmarshaler).UnmarshalBinary(state)
			return n
		}
	}
	return 0
}

func (k *keyMemo) remember(name historyName, h hash.Hash) {
	state, err := h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return
	}
	k.mu.Lock()
	k.put(name, state)
	k.mu.Unlock()
}

// put adds a state, starting a new generation when the current one is full.
func (k *keyMemo) put(name historyName, state []byte) {
	if len(k.states) >= k.limit {
		clear(k.old)
		k.old, k.states = k.states, k.old
	}
	k.states[name] = state
}

// names names the history's prefixes: names[n] is identity and messages[:n].
func (k *keyMemo) names(identity string, messages []Message) []historyName {
	var w nameWriter
	w.a.SetSeed(k.seeds[0])
	w.b.SetSeed(k.seeds[1])
	names := make([]historyName, len(messages)+1)
	w.write(appendNameString(w.buf[:0], identity))
	names[0] = w.sum()
	for i, message := range messages {
		w.write(appendNameBlocks(appendNameString(w.buf[:0], message.Role), message.Blocks))
		names[i+1] = w.sum()
	}
	return names
}

// nameWriter hashes a history for its name, a message at a time.
type nameWriter struct {
	a, b maphash.Hash
	buf  []byte
}

func (w *nameWriter) write(message []byte) {
	w.a.Write(message)
	w.b.Write(message)
	w.buf = message
}

func (w *nameWriter) sum() historyName { return historyName{w.a.Sum64(), w.b.Sum64()} }

// appendNameBlocks writes every field canonicalMessage reads, of every block
// whatever its type, so two histories whose keys could differ never share a
// name; each value is preceded by its length, so no two histories write the
// same bytes.
func appendNameBlocks(buf []byte, blocks []Block) []byte {
	buf = binary.LittleEndian.AppendUint64(buf, uint64(len(blocks)))
	for _, block := range blocks {
		buf = appendNameString(buf, block.Type)
		buf = appendNameString(buf, block.Text)
		buf = appendNameString(buf, block.ID)
		buf = appendNameString(buf, block.Name)
		buf = binary.LittleEndian.AppendUint64(buf, uint64(len(block.Input)))
		buf = append(buf, block.Input...)
		buf = appendNameString(buf, block.ToolUseID)
		if block.IsError {
			buf = append(buf, 1)
		} else {
			buf = append(buf, 0)
		}
		buf = appendNameString(buf, block.Digest)
		buf = appendNameBlocks(buf, block.Content)
	}
	return buf
}

func appendNameString(buf []byte, s string) []byte {
	buf = binary.LittleEndian.AppendUint64(buf, uint64(len(s)))
	return append(buf, s...)
}

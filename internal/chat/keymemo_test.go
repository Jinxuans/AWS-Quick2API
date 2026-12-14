package chat

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

// referenceKey is Key without the memo: the whole object encoded and hashed
// at once, as Key was before keyMemo.
func referenceKey(identity, model, system string, messages []Message) string {
	normalized := Normalize(messages)
	list := make([]any, 0, len(normalized))
	for _, message := range normalized {
		list = append(list, canonicalMessage(message))
	}
	encoded, _ := json.Marshal(map[string]any{"identity": identity, "model": model, "system": system, "messages": list})
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func checkKey(t *testing.T, memo *keyMemo, identity, model, system string, messages []Message) {
	t.Helper()
	if got, want := memo.key(identity, model, system, Normalize(messages)), referenceKey(identity, model, system, messages); got != want {
		t.Fatalf("key of %d messages (identity %q, model %q) = %s, hashing the whole history gives %s", len(messages), identity, model, got, want)
	}
}

// keyAlphabet holds what JSON escapes or HTML-escapes, multi-byte characters,
// a line separator and a byte that is not UTF-8.
var keyAlphabet = []string{"a", "b", " ", "\n", "\"", "\\", "<", ">", "&", "é", "中", "😀", "\u2028", "\x00", "\xff", "..."}

func randomText(r *rand.Rand) string {
	var b strings.Builder
	for range r.IntN(12) {
		b.WriteString(keyAlphabet[r.IntN(len(keyAlphabet))])
	}
	return b.String()
}

func randomToolID(r *rand.Rand) string {
	uuid := fmt.Sprintf("%08x-%04x-4%03x-8%03x-%012x", r.Uint32(), r.IntN(1<<16), r.IntN(1<<12), r.IntN(1<<12), r.Int64N(1<<48))
	switch r.IntN(4) {
	case 0:
		return "toolu_" + uuid
	case 1:
		return strings.ToUpper(strings.ReplaceAll(uuid, "-", ""))
	case 2:
		return "call_" + randomText(r)
	}
	return uuid
}

// randomMessage is a message of role with a few blocks of the kinds a
// conversation has, some of them cache-marked or empty.
func randomMessage(r *rand.Rand, role string) Message {
	message := Message{Role: role}
	if role == "assistant" && r.IntN(3) == 0 {
		message.Thinking = randomText(r)
	}
	for range 1 + r.IntN(3) {
		var block Block
		switch kind := r.IntN(5); {
		case kind == 0 && role == "assistant":
			inputs := []string{`{"path":"a.go","n":1.50}`, `{"b":[1,2,{"c":null}],"a":true}`, `not json`, ``}
			block = Block{Type: "tool_use", ID: randomToolID(r), Name: randomText(r), Input: json.RawMessage(inputs[r.IntN(len(inputs))])}
		case kind == 0:
			block = Block{Type: "tool_result", ToolUseID: randomToolID(r), IsError: r.IntN(2) == 0,
				Content: []Block{text(randomText(r)), {Type: "image", Digest: "sha256:" + randomText(r)}}}
		case kind == 1:
			block = Block{Type: "image", Digest: "url:" + randomText(r)}
		default:
			block = text(randomText(r))
		}
		if r.IntN(4) == 0 {
			block.Cache = "5m"
		}
		message.Blocks = append(message.Blocks, block)
	}
	return message
}

// The memo must give every key that hashing the whole history gives: as a
// conversation grows turn by turn, for every key a request takes of its
// prefix and of its history, for a history edited partway, and across the
// memo's generations, which turn over many times here.
func TestKeyMatchesHashingTheWholeHistory(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	memo := newKeyMemo(16)
	for range 30 {
		system := randomText(r)
		var history []Message
		for range 12 {
			roles := []string{"user", "assistant"}
			if r.IntN(5) == 0 {
				// Two messages of one role, which Normalize may merge.
				roles = []string{"user", "assistant", "assistant"}
			}
			for _, role := range roles {
				history = append(history, randomMessage(r, role))
			}
			for _, identity := range []string{"acct", ""} {
				for _, model := range []string{"smart", ""} {
					checkKey(t, memo, identity, model, system, history[:len(history)-1])
					checkKey(t, memo, identity, model, system, history)
				}
			}
		}
		edited := slices.Clone(history)
		at := r.IntN(len(edited))
		edited[at] = randomMessage(r, edited[at].Role)
		checkKey(t, memo, "acct", "smart", system, edited)
		checkKey(t, memo, "acct", "smart", system, history)
		checkKey(t, memo, "acct", "smart", system+"x", history)
	}
	checkKey(t, memo, "acct", "smart", "sys", nil)
	// Normalize merges these two replies only once the first's placeholder
	// text is gone: a history and its prefix normalize differently.
	call := Block{Type: "tool_use", ID: "c1", Name: "Read", Input: json.RawMessage(`{}`)}
	merging := []Message{
		{Role: "user", Blocks: []Block{text("go")}},
		{Role: "assistant", Blocks: []Block{call}},
		{Role: "assistant", Blocks: []Block{text("..."), {Type: "tool_use", ID: "c2", Name: "Read", Input: json.RawMessage(`{}`)}}},
	}
	for n := range len(merging) + 1 {
		checkKey(t, memo, "acct", "smart", "sys", merging[:n])
	}
	if got, want := Key("acct", "smart", "sys", merging), referenceKey("acct", "smart", "sys", merging); got != want {
		t.Fatalf("Key = %s, want %s", got, want)
	}
}

func cloneMessages(messages []Message) []Message {
	out := slices.Clone(messages)
	for i := range out {
		out[i].Blocks = cloneBlocks(out[i].Blocks)
	}
	return out
}

func cloneBlocks(blocks []Block) []Block {
	out := slices.Clone(blocks)
	for i := range out {
		out[i].Input = slices.Clone(out[i].Input)
		out[i].Content = cloneBlocks(out[i].Content)
	}
	return out
}

// mutations changes, one at a time, every field of v and of the blocks inside
// it, calling try after each change and undoing it before the next.
func mutations(t *testing.T, path string, v reflect.Value, try func(string)) {
	t.Helper()
	for i := range v.NumField() {
		field, name := v.Field(i), path+"."+v.Type().Field(i).Name
		saved := reflect.New(field.Type()).Elem()
		saved.Set(field)
		switch {
		case field.Kind() == reflect.String:
			field.SetString(field.String() + "x")
		case field.Kind() == reflect.Bool:
			field.SetBool(!field.Bool())
		case field.Type() == reflect.TypeFor[json.RawMessage]():
			field.SetBytes([]byte(`{"mutated":true}`))
		case field.Type() == reflect.TypeFor[[]Block]():
			for j := range field.Len() {
				mutations(t, fmt.Sprintf("%s[%d]", name, j), field.Index(j), try)
			}
			field.Set(reflect.Append(field, reflect.ValueOf(text("added"))))
		case field.Type() == reflect.TypeFor[*Image]():
			field.Set(reflect.ValueOf(&Image{Name: "x", Data: []byte("x")}))
		default:
			t.Fatalf("%s: no mutation for a %s; teach the test one", name, field.Type())
		}
		try(name)
		field.Set(saved)
	}
}

// The memo resumes a history only where Key would encode the same, so a
// message that differs from a keyed one in any field a key reads must never be
// taken for it. Every field is changed in turn: one canonicalMessage starts
// reading without nameWriter writing it fails here.
func TestKeyMemoTellsApartMessagesThatDifferInAnyField(t *testing.T) {
	base := []Message{
		{Role: "user", Blocks: []Block{text("read a.go"), {Type: "image", Digest: "sha256:aa"}}},
		{Role: "assistant", Blocks: []Block{text("Reading."), {Type: "tool_use", ID: "c1", Name: "Read", Input: json.RawMessage(`{"path":"a.go"}`)}}},
		{Role: "user", Blocks: []Block{{Type: "tool_result", ToolUseID: "c1", Content: []Block{text("package a"), {Type: "image", Digest: "sha256:bb"}}}}},
	}
	memo := newKeyMemo(keyMemoLimit)
	checkKey(t, memo, "acct", "smart", "sys", base)
	tried := 0
	for i := range base {
		history := cloneMessages(base)
		mutations(t, fmt.Sprintf("messages[%d]", i), reflect.ValueOf(&history[i]).Elem(), func(name string) {
			tried++
			if got, want := memo.key("acct", "smart", "sys", Normalize(history)), referenceKey("acct", "smart", "sys", history); got != want {
				t.Fatalf("with %s changed the memo gives the key of the history before: %s, want %s", name, got, want)
			}
		})
	}
	if tried < 30 {
		t.Fatalf("only %d fields were changed", tried)
	}
}

// Requests key their histories concurrently, sharing one memo.
func TestKeyMemoIsSafeForConcurrentUse(t *testing.T) {
	memo := newKeyMemo(8)
	var wg sync.WaitGroup
	errs := make(chan string, 8)
	for g := range 8 {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(uint64(g%2), 7))
			var history []Message
			for range 40 {
				history = append(history, randomMessage(r, "user"), randomMessage(r, "assistant"))
				if got, want := memo.key("acct", "smart", "sys", Normalize(history)), referenceKey("acct", "smart", "sys", history); got != want {
					errs <- fmt.Sprintf("goroutine %d, %d messages: %s, want %s", g, len(history), got, want)
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

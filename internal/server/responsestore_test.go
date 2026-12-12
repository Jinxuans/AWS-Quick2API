package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// requestKeyHashFor is requestKeyHash without a request: tests name a key.
func requestKeyHashFor(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16])
}

// joinRaw concatenates stored items so a test can search them.
func joinRaw(items []json.RawMessage) []byte {
	var joined strings.Builder
	for _, item := range items {
		joined.Write(item)
	}
	return []byte(joined.String())
}

// textReply makes the stub answer every user message with one short turn.
func textReply(ws *websocket.Conn, payload map[string]any) {
	gatewayFrame(ws, "text_delta", map[string]any{"delta": "Hello."})
	gatewayFrame(ws, "turn_usage", map[string]any{"input_tokens": 10, "output_tokens": 2})
	gatewayFrame(ws, "message_complete", map[string]any{"text": "Hello."})
}

// postResponses sends a Responses request with key and returns the recorder.
func postResponses(t *testing.T, srv *Server, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, request)
	return recorder
}

func responseIDFrom(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var response struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.ID == "" {
		t.Fatalf("no response id in %d %s", w.Code, w.Body.String())
	}
	return response.ID
}

// A response is stored by default and can be fetched and deleted by the key
// that made it; a chained turn resolves the whole conversation from the store
// while each entry holds only its own new input.
func TestResponsesChainingAndFetch(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = textReply

	first := postResponses(t, srv, "sk-test", `{"model":"quick-smart","input":"hi"}`)
	if first.Code != http.StatusOK {
		t.Fatalf("turn 1 = %d %s", first.Code, first.Body.String())
	}
	firstID := responseIDFrom(t, first)

	fetched := serve(t, srv, http.MethodGet, "/v1/responses/"+firstID, "sk-test", "", nil)
	if fetched.Code != http.StatusOK || !strings.Contains(fetched.Body.String(), firstID) {
		t.Fatalf("fetch = %d %s", fetched.Code, fetched.Body.String())
	}

	second := postResponses(t, srv, "sk-test", `{"model":"quick-smart","previous_response_id":"`+firstID+`","input":"again"}`)
	if second.Code != http.StatusOK {
		t.Fatalf("turn 2 = %d %s", second.Code, second.Body.String())
	}
	secondID := responseIDFrom(t, second)
	if secondID == firstID {
		t.Fatal("a chained turn must be a new response")
	}

	third := postResponses(t, srv, "sk-test", `{"model":"quick-smart","previous_response_id":"`+secondID+`","input":"once more"}`)
	if third.Code != http.StatusOK {
		t.Fatalf("turn 3 = %d %s", third.Code, third.Body.String())
	}
	thirdID := responseIDFrom(t, third)

	// The stored chain carries every earlier turn, so a later turn could be
	// replayed from it alone.
	entry, chain, ok := srv.responses.get(thirdID, requestKeyHashFor("sk-test"))
	if !ok {
		t.Fatal("turn 3 was not stored")
	}
	texts := string(joinRaw(chain))
	for _, want := range []string{"hi", "again", "once more", "Hello."} {
		if !strings.Contains(texts, want) {
			t.Fatalf("resolved chain lost %q: %s", want, texts)
		}
	}
	// The entry itself holds one turn, not a copy of the conversation.
	if entry.parent != secondID || strings.Contains(string(joinRaw(entry.input)), "hi") {
		t.Fatalf("entry duplicates the chain: parent %q input %s", entry.parent, joinRaw(entry.input))
	}

	deleted := serve(t, srv, http.MethodDelete, "/v1/responses/"+thirdID, "sk-test", "", nil)
	if deleted.Code != http.StatusOK || !strings.Contains(deleted.Body.String(), `"deleted":true`) {
		t.Fatalf("delete = %d %s", deleted.Code, deleted.Body.String())
	}
	if after := serve(t, srv, http.MethodGet, "/v1/responses/"+thirdID, "sk-test", "", nil); after.Code != http.StatusNotFound {
		t.Fatalf("fetch after delete = %d %s", after.Code, after.Body.String())
	}
}

// A streamed turn is stored too, from the terminal event's response object.
func TestResponsesStreamIsStored(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = textReply

	streamed := postResponses(t, srv, "sk-test", `{"model":"quick-smart","input":"hi","stream":true}`)
	if streamed.Code != http.StatusOK {
		t.Fatalf("stream = %d %s", streamed.Code, streamed.Body.String())
	}
	var id string
	for _, frame := range namedFrames(streamed.Body.String()) {
		if response, ok := frame.data["response"].(map[string]any); ok && frame.event == "response.completed" {
			id, _ = response["id"].(string)
		}
	}
	if id == "" {
		t.Fatalf("no terminal response in %s", streamed.Body.String())
	}
	if fetched := serve(t, srv, http.MethodGet, "/v1/responses/"+id, "sk-test", "", nil); fetched.Code != http.StatusOK {
		t.Fatalf("fetch streamed = %d %s", fetched.Code, fetched.Body.String())
	}
}

// store:false leaves nothing behind, so neither chaining nor fetching works.
func TestResponsesStoreFalse(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = textReply

	turn := postResponses(t, srv, "sk-test", `{"model":"quick-smart","input":"hi","store":false}`)
	if turn.Code != http.StatusOK {
		t.Fatalf("turn = %d %s", turn.Code, turn.Body.String())
	}
	id := responseIDFrom(t, turn)
	if fetched := serve(t, srv, http.MethodGet, "/v1/responses/"+id, "sk-test", "", nil); fetched.Code != http.StatusNotFound {
		t.Fatalf("stored despite store:false: %d %s", fetched.Code, fetched.Body.String())
	}
	chained := postResponses(t, srv, "sk-test", `{"model":"quick-smart","previous_response_id":"`+id+`","input":"again"}`)
	if chained.Code != http.StatusBadRequest || !strings.Contains(chained.Body.String(), "previous_response_not_found") {
		t.Fatalf("chained from an unstored response = %d %s", chained.Code, chained.Body.String())
	}
}

// An unknown id is the client's mistake and says so in OpenAI's shape.
func TestResponsesPreviousNotFound(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	w := postResponses(t, srv, "sk-test", `{"model":"quick-smart","previous_response_id":"resp_missing","input":"hi"}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"code":"previous_response_not_found"`) ||
		!strings.Contains(w.Body.String(), "Previous response with id 'resp_missing' not found.") {
		t.Fatalf("unknown previous = %d %s", w.Code, w.Body.String())
	}
}

// One customer must never read or chain from another customer's response.
func TestResponsesKeyIsolation(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	cfg := *srv.conf()
	cfg.APIKeys = append(cfg.APIKeys, "sk-other")
	srv.cfg.Store(&cfg)
	stub.onUser = textReply

	turn := postResponses(t, srv, "sk-test", `{"model":"quick-smart","input":"hi"}`)
	if turn.Code != http.StatusOK {
		t.Fatalf("turn = %d %s", turn.Code, turn.Body.String())
	}
	id := responseIDFrom(t, turn)

	fetched := serve(t, srv, http.MethodGet, "/v1/responses/"+id, "sk-other", "", nil)
	if fetched.Code != http.StatusNotFound {
		t.Fatalf("another key fetched it: %d %s", fetched.Code, fetched.Body.String())
	}
	chained := postResponses(t, srv, "sk-other", `{"model":"quick-smart","previous_response_id":"`+id+`","input":"again"}`)
	if chained.Code != http.StatusBadRequest || !strings.Contains(chained.Body.String(), "previous_response_not_found") {
		t.Fatalf("another key chained from it: %d %s", chained.Code, chained.Body.String())
	}
	if deleted := serve(t, srv, http.MethodDelete, "/v1/responses/"+id, "sk-other", "", nil); deleted.Code != http.StatusNotFound {
		t.Fatalf("another key deleted it: %d %s", deleted.Code, deleted.Body.String())
	}
}

// storedObject is a response object with one output item, as the sinks build.
func storedObject(id string) map[string]any {
	return map[string]any{
		"id": id, "object": "response",
		"output": []any{map[string]any{
			"type": "message", "role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": "ok"}},
		}},
	}
}

func storedInput(text string) []json.RawMessage {
	encoded, _ := json.Marshal(map[string]any{"type": "message", "role": "user", "content": text})
	return []json.RawMessage{encoded}
}

// The store bounds itself by TTL and by total bytes, dropping the oldest first.
func TestResponseStoreBounds(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := newResponseStore()
	store.now = func() time.Time { return now }

	store.put("resp_1", "k", "", storedObject("resp_1"), storedInput("one"))
	now = now.Add(31 * time.Minute)
	store.put("resp_2", "k", "", storedObject("resp_2"), storedInput("two"))
	if _, _, ok := store.get("resp_2", "k"); !ok {
		t.Fatal("an entry inside the TTL was dropped")
	}
	now = now.Add(30 * time.Minute)
	if _, _, ok := store.get("resp_1", "k"); ok {
		t.Fatal("an entry past the TTL survived")
	}
	if _, _, ok := store.get("resp_2", "k"); !ok {
		t.Fatal("a live entry was expired with an older one")
	}

	// Fill past the total bound; the oldest entry goes first.
	store = newResponseStore()
	store.now = func() time.Time { return now }
	big := strings.Repeat("x", 1500)
	store.put("resp_a", "k", "", storedObject("resp_a"), storedInput(big))
	entrySize := store.entries["resp_a"].size
	store.maxBytes = entrySize * 2
	for _, id := range []string{"resp_b", "resp_c", "resp_d"} {
		store.put(id, "k", "", storedObject(id), storedInput(big))
	}
	if store.bytes > store.maxBytes {
		t.Fatalf("store holds %d bytes, bound is %d", store.bytes, store.maxBytes)
	}
	if _, _, ok := store.get("resp_a", "k"); ok {
		t.Fatal("the oldest entry was not evicted")
	}
	if _, _, ok := store.get("resp_d", "k"); !ok {
		t.Fatal("the newest entry was evicted")
	}
}

// One heavy customer is evicted inside its own share; the other customers'
// entries survive even though the total bound is far from reached.
func TestResponseStoreKeyFairness(t *testing.T) {
	store := newResponseStore()
	big := strings.Repeat("x", 1500)
	store.put("heavy_0", "heavy", "", storedObject("heavy_0"), storedInput(big))
	entrySize := store.entries["heavy_0"].size
	store.keyMaxBytes = entrySize * 2
	store.maxBytes = entrySize * 100

	for i := 1; i < 10; i++ {
		id := fmt.Sprintf("heavy_%d", i)
		store.put(id, "heavy", "", storedObject(id), storedInput(big))
	}
	store.put("light_1", "light-1", "", storedObject("light_1"), storedInput("small"))
	store.put("light_2", "light-2", "", storedObject("light_2"), storedInput("small"))

	if kept := len(store.keyOrder["heavy"]); kept != 2 {
		t.Fatalf("heavy key kept %d entries, want 2 (its own budget)", kept)
	}
	if _, _, ok := store.get("heavy_0", "heavy"); ok {
		t.Fatal("the heavy key's oldest entry survived its own budget")
	}
	for id, key := range map[string]string{"light_1": "light-1", "light_2": "light-2"} {
		if _, _, ok := store.get(id, key); !ok {
			t.Fatalf("%s was evicted for another key's load", id)
		}
	}
}

// A chain is only usable while every ancestor is stored: a partial chain would
// answer a different conversation.
func TestResponseStoreEvictedAncestor(t *testing.T) {
	store := newResponseStore()
	store.put("resp_a", "k", "", storedObject("resp_a"), storedInput("first"))
	store.put("resp_b", "k", "resp_a", storedObject("resp_b"), storedInput("second"))
	if _, chain, ok := store.get("resp_b", "k"); !ok || len(chain) != 4 {
		t.Fatalf("chain = %d items, ok=%v", len(chain), ok)
	}
	store.delete("resp_a", "k")
	if _, _, ok := store.get("resp_b", "k"); ok {
		t.Fatal("a descendant of an evicted entry resolved")
	}
}

// A long conversation costs one entry per turn: each entry holds its own new
// input and a parent id, never a copy of the chain.
func TestResponseStoreLinearMemory(t *testing.T) {
	store := newResponseStore()
	parent := ""
	const turns = 50
	for i := range turns {
		id := fmt.Sprintf("resp_%02d", i)
		store.put(id, "k", parent, storedObject(id), storedInput(strings.Repeat("x", 200)))
		parent = id
	}
	_, chain, ok := store.get("resp_49", "k")
	if !ok {
		t.Fatal("the last turn did not resolve")
	}
	if len(chain) != turns*2 {
		t.Fatalf("chain = %d items, want %d (input and output per turn)", len(chain), turns*2)
	}
	// Quadratic storage would be about turns^2/2 * 200 bytes (~250 KB).
	if store.bytes > turns*800 {
		t.Fatalf("50 turns hold %d bytes, want one entry per turn", store.bytes)
	}
}

// The chain is the stored input, then the stored output, then the new input.
func TestAppendResponseInput(t *testing.T) {
	chain := append(storedInput("first"), json.RawMessage(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}`))
	chained, err := appendResponseInput(chain, json.RawMessage(`"second"`))
	if err != nil {
		t.Fatal(err)
	}
	var items []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(chained, &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[0].Role != "user" || items[1].Role != "assistant" || items[2].Role != "user" {
		t.Fatalf("chain = %s", chained)
	}
	if !strings.Contains(string(items[2].Content), "second") {
		t.Fatalf("new input missing from chain: %s", chained)
	}
}

// REVIEW: an entry larger than one key's share but smaller than the whole
// store evicts every other entry of that key, and then itself.
func TestReviewOversizedStoredResponseWipesTheKey(t *testing.T) {
	s := newResponseStore()
	s.keyMaxBytes = 4000
	s.maxBytes = 40000
	small := map[string]any{"id": "x", "output": []any{map[string]any{"type": "message", "content": "hi"}}}
	for i := range 5 {
		s.put("resp_small"+string(rune('a'+i)), "k1", "", small, nil)
	}
	big := map[string]any{"id": "big", "output": []any{map[string]any{"type": "message", "content": strings.Repeat("x", 6000)}}}
	s.put("resp_big", "k1", "", big, nil)
	left := 0
	for i := range 5 {
		if _, _, ok := s.get("resp_small"+string(rune('a'+i)), "k1"); ok {
			left++
		}
	}
	_, _, bigKept := s.get("resp_big", "k1")
	if left != 5 {
		t.Fatalf("one oversized response evicted %d of the key's 5 stored responses (and was kept: %v)", 5-left, bigKept)
	}
}

// REVIEW: expiring many entries at once is quadratic under the store's one
// mutex (removeStoredID copies the order slice for every dropped entry).
func TestReviewResponseStoreMassExpiryStallsTheStore(t *testing.T) {
	s := newResponseStore()
	clock := time.Now()
	s.now = func() time.Time { return clock }
	object := map[string]any{"id": "x", "output": []any{}}
	const n = 40000
	for i := range n {
		key := []string{"k1", "k2", "k3", "k4"}[i%4]
		s.put("resp_"+strings.Repeat("0", 8)+strconv.Itoa(i), key, "", object, nil)
	}
	clock = clock.Add(2 * time.Hour)
	started := time.Now()
	s.put("resp_next", "k1", "", object, nil)
	took := time.Since(started)
	t.Logf("one put that expired %d entries held the store lock for %s", n, took)
	if took > 200*time.Millisecond {
		t.Fatalf("one put held the response store's lock for %s", took)
	}
}

// REVIEW: a conversation chained with previous_response_id fails once it has
// more than responseChainMaxHops responses, although every one is stored.
func TestReviewLongResponseChainIsNotFound(t *testing.T) {
	s := newResponseStore()
	object := map[string]any{"id": "x", "output": []any{map[string]any{"type": "message", "content": "ok"}}}
	parent := ""
	for i := range 300 {
		id := "resp_" + strconv.Itoa(i)
		s.put(id, "k1", parent, object, nil)
		parent = id
	}
	if _, _, ok := s.get(parent, "k1"); !ok {
		t.Fatalf("turn 300 of a stored chain is not found")
	}
}

// A conversation that keeps chaining stays stored: resolving a chain refreshes
// the TTL of every entry it walked, so an active conversation never loses its
// root an hour after it started.
func TestResponseStoreChainSlidesTheTTL(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := newResponseStore()
	store.now = func() time.Time { return now }
	store.put("resp_a", "k", "", storedObject("resp_a"), storedInput("first"))
	store.put("resp_b", "k", "resp_a", storedObject("resp_b"), storedInput("second"))

	// Two hours of activity in 20-minute steps, each resolving the chain.
	for step := range 6 {
		now = now.Add(20 * time.Minute)
		if _, _, ok := store.get("resp_b", "k"); !ok {
			t.Fatalf("the chain was lost after step %d (%s of activity), its root expired",
				step, time.Duration(step+1)*20*time.Minute)
		}
	}
	// An entry the walk does not touch still expires on its own schedule.
	store.put("resp_idle", "other", "", storedObject("resp_idle"), storedInput("idle"))
	now = now.Add(responseStoreTTL + time.Minute)
	if _, _, ok := store.get("resp_idle", "other"); ok {
		t.Fatal("an entry nobody chained from survived its TTL")
	}
	// The queue holds one deadline per entry, refreshed in place.
	if len(store.expiries.ids) != len(store.entries) {
		t.Fatalf("expiry queue holds %d entries, store holds %d", len(store.expiries.ids), len(store.entries))
	}
	for id := range store.entries {
		if idx, ok := store.expiries.index[id]; !ok || store.expiries.ids[idx] != id {
			t.Fatalf("entry %s is missing from the expiry queue (index %d, ok %v)", id, idx, ok)
		}
	}
}

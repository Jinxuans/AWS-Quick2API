package quick

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
)

// chunkEnvelope is one _chunked_frame whose data is the JSON string literal
// data.
func chunkEnvelope(id string, index, total int, data string) string {
	return fmt.Sprintf(`{"type": "_chunked_frame", "chunk_id": %q, "chunk_index": %d, "total_chunks": %d, "data": %s}`, id, index, total, data)
}

func jsonString(text string) string {
	encoded, _ := json.Marshal(text)
	return string(encoded)
}

// chunkFrames splits frame into n parts the way a JavaScript server slices
// a string, by UTF-16 code unit, so a part may end inside a surrogate pair;
// like JSON.stringify, it escapes such a lone half.
func chunkFrames(id, frame string, n int) []string {
	units := utf16.Encode([]rune(frame))
	parts := make([]string, n)
	for i := range parts {
		var data strings.Builder
		data.WriteByte('"')
		for _, unit := range units[len(units)*i/n : len(units)*(i+1)/n] {
			switch {
			case unit == '"' || unit == '\\':
				data.WriteByte('\\')
				data.WriteByte(byte(unit))
			case unit >= 0x20 && unit < 0x7f:
				data.WriteByte(byte(unit))
			default:
				fmt.Fprintf(&data, `\u%04x`, unit)
			}
		}
		data.WriteByte('"')
		parts[i] = chunkEnvelope(id, i, n, data.String())
	}
	return parts
}

// Parts out of order and repeated make the frame whole once, the moment the
// last missing part arrives, also when a slice ends inside a surrogate pair.
func TestChunkAssemblerReassemblesOutOfOrderAndRepeatedParts(t *testing.T) {
	frame := `{"type":"message_complete","payload":{"text":"emoji 😀, 中文 and \"quotes\"\n"}}`
	for _, n := range []int{1, 3, len(utf16.Encode([]rune(frame)))} {
		parts := chunkFrames("c1", frame, n)
		var a chunkAssembler
		var whole []byte
		// Last part first, every part but the completing one twice.
		for i := n - 1; i >= 0; i-- {
			sends := 2
			if i == 0 {
				sends = 1
			}
			for range sends {
				if whole != nil {
					t.Fatalf("n=%d: whole before the last part", n)
				}
				var dropped []string
				if whole, dropped = a.add([]byte(parts[i])); len(dropped) > 0 {
					t.Fatalf("n=%d: dropped %v", n, dropped)
				}
			}
		}
		if string(whole) != frame || len(a.sets) != 0 || a.bytes != 0 {
			t.Fatalf("n=%d: reassembled %q (sets=%d bytes=%d), want %q", n, whole, len(a.sets), a.bytes, frame)
		}
	}
	// Quick may put the fields in the payload instead.
	var a chunkAssembler
	nested := `{"type": "_chunked_frame", "payload": {"chunk_id": "c2", "chunk_index": 0, "total_chunks": 1, "data": "{\"type\":\"keepalive\"}"}}`
	if whole, dropped := a.add([]byte(nested)); string(whole) != `{"type":"keepalive"}` || len(dropped) > 0 {
		t.Fatalf("fields in the payload: whole=%q dropped=%v", whole, dropped)
	}
}

// A frame whose parts contradict each other or do not make JSON is dropped
// with a reason, holding nothing back.
func TestChunkAssemblerDropsMalformedFrames(t *testing.T) {
	part := func(id string, index, total int, data string) string {
		return chunkEnvelope(id, index, total, jsonString(data))
	}
	for _, tc := range []struct {
		name  string
		parts []string
	}{
		{"index past total", []string{part("c", 0, 2, "{"), part("c", 2, 2, "}")}},
		{"negative index", []string{part("c", -1, 2, "{")}},
		{"total changes", []string{part("c", 0, 2, "{"), part("c", 1, 3, "}")}},
		{"too many parts", []string{part("c", 0, maxChunkParts+1, "{")}},
		{"no chunk_id", []string{`{"type": "_chunked_frame", "chunk_index": 0, "total_chunks": 1, "data": "{}"}`}},
		{"data not a string", []string{`{"type": "_chunked_frame", "chunk_id": "c", "chunk_index": 0, "total_chunks": 1, "data": {"a": 1}}`}},
		{"no index", []string{`{"type": "_chunked_frame", "chunk_id": "c", "total_chunks": 1, "data": "{}"}`}},
		{"not JSON once whole", []string{part("c", 0, 2, `{"a":`), part("c", 1, 2, "nope")}},
	} {
		var a chunkAssembler
		var dropped []string
		for _, raw := range tc.parts {
			whole, reasons := a.add([]byte(raw))
			if whole != nil {
				t.Fatalf("%s: returned a frame %q", tc.name, whole)
			}
			dropped = append(dropped, reasons...)
		}
		if len(dropped) != 1 || len(a.sets) != 0 || a.bytes != 0 {
			t.Fatalf("%s: dropped=%v sets=%d bytes=%d, want one reason and nothing held", tc.name, dropped, len(a.sets), a.bytes)
		}
	}
}

// Incomplete frames are bounded in size, in number and in age.
func TestChunkAssemblerBoundsIncompleteFrames(t *testing.T) {
	t.Run("oversize", func(t *testing.T) {
		var a chunkAssembler
		// Two of these fill the bound exactly, quotes included.
		half := jsonString(strings.Repeat("x", maxChunkBytes/2-2))
		for i, step := range []struct{ part, dropped string }{
			{chunkEnvelope("small", 0, 2, `"{"`), ""},
			{chunkEnvelope("big", 0, 3, half), ""},
			// The other frames make room for a large one first.
			{chunkEnvelope("big", 1, 3, half), "chunk_id=small: evicted"},
			{chunkEnvelope("big", 2, 3, `"}"`), "chunk_id=big: larger than"},
		} {
			whole, dropped := a.add([]byte(step.part))
			got := strings.Join(dropped, "; ")
			if whole != nil || len(dropped) > 1 || (step.dropped == "") != (got == "") || !strings.Contains(got, step.dropped) {
				t.Fatalf("step %d: whole=%t dropped=%v, want %q", i, whole != nil, dropped, step.dropped)
			}
		}
		if len(a.sets) != 0 || a.bytes != 0 {
			t.Fatalf("an oversized frame left sets=%d bytes=%d", len(a.sets), a.bytes)
		}
	})
	t.Run("count", func(t *testing.T) {
		var a chunkAssembler
		for i := range maxChunkSets + 1 {
			_, dropped := a.add([]byte(chunkEnvelope(fmt.Sprintf("s%d", i), 0, 2, `"{"`)))
			switch {
			case i < maxChunkSets && len(dropped) > 0:
				t.Fatalf("set %d dropped %v", i, dropped)
			case i == maxChunkSets && (len(dropped) != 1 || !strings.Contains(dropped[0], "chunk_id=s0: evicted")):
				t.Fatalf("the oldest set must make room, dropped %v", dropped)
			}
		}
		if whole, _ := a.add([]byte(chunkEnvelope("s1", 1, 2, `"}"`))); string(whole) != "{}" {
			t.Fatalf("a kept set must still complete, got %q", whole)
		}
	})
	t.Run("age", func(t *testing.T) {
		var a chunkAssembler
		a.add([]byte(chunkEnvelope("stale", 0, 2, `"{"`)))
		a.sets["stale"].started = time.Now().Add(-2 * chunkSetTTL)
		if _, dropped := a.add([]byte(chunkEnvelope("fresh", 0, 2, `"{"`))); len(dropped) != 1 || !strings.Contains(dropped[0], "chunk_id=stale: still missing 1 of 2 parts") {
			t.Fatalf("a stale set must be dropped, dropped %v", dropped)
		}
		if len(a.sets) != 1 || a.bytes != len(`"{"`) {
			t.Fatalf("sets=%d bytes=%d, want only the fresh one", len(a.sets), a.bytes)
		}
	})
}

// A permission request and a long reply's message_complete that arrive split
// are handled as if they came whole: the request is approved with its body
// echoed, and the snapshot completes the turn instead of stalling it.
func TestConversationReassemblesChunkedFrames(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	alias := toolAlias("read_file")
	text := strings.Repeat("A long reply 😀 with \"quotes\".\n", 300)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		split := func(id, frame string, n int) {
			parts := chunkFrames(id, frame, n)
			// Last part first, one part twice.
			_ = emitRawInnerFrame(ws, parts[n-1])
			for i := n - 1; i >= 0; i-- {
				_ = emitRawInnerFrame(ws, parts[i])
			}
		}
		split("p1", ownPermissionRequest(connectorName, alias, payload), 3)
		_ = emitInnerFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": text}})
		_ = emitInnerFrame(ws, map[string]any{"type": "turn_usage", "payload": map[string]any{"input_tokens": 10, "output_tokens": 900}})
		complete, _ := json.Marshal(map[string]any{"type": "message_complete", "payload": map[string]any{"text": text}})
		split("m1", string(complete), 7)
	}
	tools := []chat.Tool{{Name: "read_file", Schema: json.RawMessage(`{"type":"object"}`)}}
	manager.SetStreamIdleTimeout(2 * time.Second)
	events, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), toolTurn([]chat.Message{userText("write a lot")}, tools))
	if err != nil {
		t.Fatalf("turn failed: %v", err)
	}
	collected := collectEvents(t, events)
	if got := replyText(t, collected); got != text {
		t.Fatalf("reply = %d bytes, want %d", len(got), len(text))
	}
	if last := collected[len(collected)-1]; last.Kind != "complete" {
		t.Fatalf("the reassembled message_complete must end the turn, last event %+v", last)
	}
	permissions := gateway.awaitPermissions(t, 1)
	want := `{"params":{"name":"` + alias + `","arguments":{"path":"a.go"},"_quickwork":{"trace_id":"t1"}}}`
	if len(permissions) != 1 || permissions[0]["type"] != "tool_approval" || permissions[0]["params"] != want {
		t.Fatalf("the reassembled permission request must be approved with its body, got %v", permissions)
	}
}

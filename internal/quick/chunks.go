package quick

import (
	"encoding/json"
	"fmt"
	"time"
)

// Quick splits a downstream frame too large to send whole into
// _chunked_frame envelopes, each carrying one numbered slice of the frame's
// JSON text. A long reply's message_complete is one: dropped, the turn would
// wait for it until the idle timeout. Ported from aws-quick2api's
// ChunkedFrameAssembler (see NOTICE).
const (
	chunkedFrameType = "_chunked_frame"

	// A split frame waits for its parts within these bounds: the parts of one
	// frame, the bytes all incomplete frames hold together (one frame is at
	// most one event-stream message), the frames incomplete at once, and how
	// long one may stay incomplete.
	maxChunkParts = 512
	maxChunkBytes = maxEventStreamMessageSize
	maxChunkSets  = 8
	chunkSetTTL   = time.Minute
)

// chunkPart is one _chunked_frame. Its fields come beside the type, where
// aws-quick2api reads them, or inside the payload. data stays a JSON string
// literal until the frame is whole: a slice may end inside a UTF-16
// surrogate pair, whose halves decode only together.
type chunkPart struct {
	ID    string          `json:"chunk_id"`
	Index *int            `json:"chunk_index"`
	Total *int            `json:"total_chunks"`
	Data  json.RawMessage `json:"data"`
}

func decodeChunkPart(raw []byte) (chunkPart, error) {
	var frame struct {
		chunkPart
		Payload *chunkPart `json:"payload"`
	}
	if err := json.Unmarshal(raw, &frame); err != nil {
		return chunkPart{}, err
	}
	part := frame.chunkPart
	if part.ID == "" && frame.Payload != nil {
		part = *frame.Payload
	}
	switch {
	case part.ID == "":
		return part, fmt.Errorf("part has no chunk_id")
	case part.Total == nil || *part.Total < 1 || *part.Total > maxChunkParts:
		return part, fmt.Errorf("total_chunks is not 1 to %d", maxChunkParts)
	case part.Index == nil || *part.Index < 0 || *part.Index >= *part.Total:
		return part, fmt.Errorf("chunk_index is not 0 to total_chunks-1")
	case len(part.Data) < 2 || part.Data[0] != '"':
		return part, fmt.Errorf("data is not a string")
	}
	return part, nil
}

// chunkAssembler reassembles split frames for one socket's read loop. Parts
// may arrive out of order or twice.
type chunkAssembler struct {
	sets  map[string]*chunkSet
	bytes int // data held by all incomplete frames
	count int // frames begun, numbering each set
}

type chunkSet struct {
	parts   []json.RawMessage // by chunk_index; nil until it arrives
	missing int
	bytes   int
	// seq orders sets by age; the clock may give two the same started.
	seq     int
	started time.Time
}

// add takes one _chunked_frame and returns the frame's JSON once its last
// part is in. dropped says why each frame this call gave up on was dropped:
// a part that breaks its frame's shape or the size bound, a frame whose
// text is no JSON, or an incomplete frame evicted as stale or for room.
func (a *chunkAssembler) add(raw []byte) (whole []byte, dropped []string) {
	drop := func(id, reason string) {
		if set, ok := a.sets[id]; ok {
			a.bytes -= set.bytes
			delete(a.sets, id)
		}
		dropped = append(dropped, "chunk_id="+id+": "+reason)
	}
	part, err := decodeChunkPart(raw)
	if err != nil {
		drop(part.ID, err.Error())
		return nil, dropped
	}
	now := time.Now()
	for id, set := range a.sets {
		if now.Sub(set.started) > chunkSetTTL {
			drop(id, fmt.Sprintf("still missing %d of %d parts after %s", set.missing, len(set.parts), chunkSetTTL))
		}
	}
	id, index, total := part.ID, *part.Index, *part.Total
	set := a.sets[id]
	if set == nil {
		if len(a.sets) >= maxChunkSets {
			oldest := ""
			for other, candidate := range a.sets {
				if oldest == "" || candidate.seq < a.sets[oldest].seq {
					oldest = other
				}
			}
			drop(oldest, fmt.Sprintf("evicted: more than %d frames incomplete", maxChunkSets))
		}
		if a.sets == nil {
			a.sets = make(map[string]*chunkSet)
		}
		a.count++
		set = &chunkSet{parts: make([]json.RawMessage, total), missing: total, seq: a.count, started: now}
		a.sets[id] = set
	}
	if total != len(set.parts) {
		drop(id, fmt.Sprintf("total_chunks changed from %d to %d", len(set.parts), total))
		return nil, dropped
	}
	if set.parts[index] != nil {
		return nil, dropped
	}
	if a.bytes+len(part.Data) > maxChunkBytes {
		// The other incomplete frames give way: one frame alone may use the
		// whole bound.
		for other := range a.sets {
			if other != id {
				drop(other, "evicted for a larger frame")
			}
		}
		if a.bytes+len(part.Data) > maxChunkBytes {
			drop(id, fmt.Sprintf("larger than %d bytes", maxChunkBytes))
			return nil, dropped
		}
	}
	set.parts[index] = part.Data
	set.missing--
	set.bytes += len(part.Data)
	a.bytes += len(part.Data)
	if set.missing > 0 {
		return nil, dropped
	}
	a.bytes -= set.bytes
	delete(a.sets, id)
	literal := make([]byte, 0, set.bytes+2)
	literal = append(literal, '"')
	for _, data := range set.parts {
		literal = append(literal, data[1:len(data)-1]...)
	}
	literal = append(literal, '"')
	var text string
	if err := json.Unmarshal(literal, &text); err != nil || !json.Valid([]byte(text)) {
		dropped = append(dropped, "chunk_id="+id+": reassembled text is not JSON")
		return nil, dropped
	}
	return []byte(text), dropped
}

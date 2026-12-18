package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"quick2api/internal/quick"
	"quick2api/internal/telemetry"
)

// Seamless update (internal/seamless): a successor process serves while this
// one finishes the requests it already has. From BeginHandoff on, this
// process owns no shared state any more: what its requests still produce
// (statistics, key usage, stored responses) goes to the successor as tails,
// and nothing is written to a file the successor has taken over.

const (
	// requestTailKind carries the bookkeeping of one finished request or served
	// attempt (requestTail).
	requestTailKind = "server.request"
	// responseTailKind carries one stored response (responseTail).
	responseTailKind = "server.response"
	// convlogTailPrefix is the namespace convlog owns.
	convlogTailPrefix = "convlog."
)

// handoffState is what BeginHandoff switches. mu orders each bookkeeping
// call against BeginHandoff: a call either completes locally before the
// switch (and is in what the successor reads) or goes out as a tail after it.
type handoffState struct {
	mu   sync.RWMutex
	send func(kind string, v any)
	// done is set with send. It is read without mu by the paths that only
	// need to know nothing may be written any more.
	done atomic.Bool
}

// requestTail is the bookkeeping of one request: exactly one field is set.
type requestTail struct {
	Chat   *chatTail   `json:"chat,omitempty"`
	Served *servedTail `json:"served,omitempty"`
}

// servedTail is one attempt's report of the model that served it.
type servedTail struct {
	Account string           `json:"account"`
	Mode    string           `json:"mode"`
	Usage   *quick.TurnUsage `json:"usage,omitempty"`
}

// chatTail is one finished request as recordChatMetrics saw it. The key is
// named by its digest: the successor finds it in its own configuration, so
// the secret itself never travels.
type chatTail struct {
	ID           string                `json:"id"`
	Model        string                `json:"model,omitempty"`
	CatalogModel string                `json:"catalog_model,omitempty"`
	Account      string                `json:"account,omitempty"`
	Stream       bool                  `json:"stream,omitempty"`
	At           int64                 `json:"at_unix_nano"`
	LatencyNs    int64                 `json:"latency_ns"`
	Status       string                `json:"status"`
	HTTPStatus   int                   `json:"http_status"`
	Usage        *quick.TurnUsage      `json:"usage,omitempty"`
	Local        *quick.TurnUsage      `json:"local,omitempty"`
	BilledLocal  bool                  `json:"billed_local,omitempty"`
	ToolCalls    int                   `json:"tool_calls,omitempty"`
	TTFTNs       int64                 `json:"ttft_ns,omitempty"`
	SessionID    string                `json:"session_id,omitempty"`
	SessionNew   bool                  `json:"session_new,omitempty"`
	KeyDigest    string                `json:"key_digest,omitempty"`
	Cached       bool                  `json:"cached,omitempty"`
	Warm         bool                  `json:"warm,omitempty"`
	QuotaLoads   []telemetry.QuotaLoad `json:"quota_loads,omitempty"`
}

func newChatTail(m chatMetrics, at time.Time) chatTail {
	t := chatTail{
		ID: m.id, Model: m.model, CatalogModel: m.catalogModel, Account: m.account, Stream: m.stream,
		At: at.UnixNano(), LatencyNs: int64(at.Sub(m.started)), Status: m.status, HTTPStatus: m.httpStatus,
		Usage: m.usage, Local: m.local, BilledLocal: m.billedLocal, ToolCalls: m.toolCalls, TTFTNs: int64(m.ttft),
		SessionID: m.sessionID, SessionNew: m.sessionNew, Cached: m.cached, Warm: m.warm, QuotaLoads: m.quotaLoads,
	}
	if m.apiKey != "" {
		t.KeyDigest = keyDigest(m.apiKey)
	}
	return t
}

// metrics rebuilds the request so that applying it books what applying the
// original would have: the start is placed one latency before the original
// moment.
func (t chatTail) metrics(s *Server) chatMetrics {
	m := chatMetrics{
		id: t.ID, model: t.Model, catalogModel: t.CatalogModel, account: t.Account, stream: t.Stream,
		started: time.Unix(0, t.At).Add(-time.Duration(t.LatencyNs)), status: t.Status, httpStatus: t.HTTPStatus,
		usage: t.Usage, local: t.Local, billedLocal: t.BilledLocal, toolCalls: t.ToolCalls, ttft: time.Duration(t.TTFTNs),
		sessionID: t.SessionID, sessionNew: t.SessionNew, cached: t.Cached, warm: t.Warm, quotaLoads: t.QuotaLoads,
	}
	if t.KeyDigest != "" {
		// A key removed since the request started no longer has a policy to charge.
		for _, key := range s.conf().APIKeys {
			if keyDigest(key) == t.KeyDigest {
				m.apiKey = key
				break
			}
		}
	}
	return m
}

// keyDigest names an inference key without holding it.
func keyDigest(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:16])
}

// BeginHandoff turns this process into the predecessor of one that serves
// from now on. The requests that still reach it, on connections accepted
// before its listeners closed, are served like the ones in flight, each
// closing its connection; the stored responses are sent to the successor, and
// from here on this process neither writes a state file nor keeps its own
// books: send carries what its remaining requests produce.
// The state files are written for the last time under the same lock that
// switches the books, so a request finishing meanwhile is either in the files
// the successor reads or goes out as a tail; nothing falls between the two.
// The error is the failed saves; the handoff has happened regardless.
func (s *Server) BeginHandoff(send func(kind string, v any)) error {
	if send == nil {
		return nil
	}
	s.handoff.mu.Lock()
	err := s.saveBooks()
	s.handoff.send = send
	s.handoff.done.Store(true)
	for _, tail := range s.responses.export() {
		send(responseTailKind, tail)
	}
	s.handoff.mu.Unlock()
	s.adminAuth.freeze()
	s.convlog.BeginHandoff(send)
	return err
}

// handedOff reports whether BeginHandoff ran: no state file may be written.
func (s *Server) handedOff() bool { return s.handoff.done.Load() }

// AdoptTail applies a tail the predecessor sent, as if this process had done
// the work itself. It reports false for kinds that are not the server's or
// convlog's.
func (s *Server) AdoptTail(kind string, raw json.RawMessage) (bool, error) {
	switch {
	case kind == requestTailKind:
		var t requestTail
		if err := json.Unmarshal(raw, &t); err != nil {
			return true, fmt.Errorf("%s: %w", kind, err)
		}
		if t.Chat != nil {
			s.applyChatMetrics(t.Chat.metrics(s), time.Unix(0, t.Chat.At))
		}
		if t.Served != nil {
			s.served.record(t.Served.Account, t.Served.Mode, t.Served.Usage)
		}
		return true, nil
	case kind == responseTailKind:
		var t responseTail
		if err := json.Unmarshal(raw, &t); err != nil {
			return true, fmt.Errorf("%s: %w", kind, err)
		}
		return true, s.responses.importTail(t)
	case strings.HasPrefix(kind, convlogTailPrefix):
		return s.convlog.AdoptTail(kind, raw)
	}
	return false, nil
}

// recordServed notes which model served an attempt (servedModels.record), or
// hands the note to the successor, whose alerts would otherwise fire twice.
func (s *Server) recordServed(accountID, agentMode string, usage *quick.TurnUsage) {
	s.handoff.mu.RLock()
	defer s.handoff.mu.RUnlock()
	if send := s.handoff.send; send != nil {
		if servedModel(usage) != "" {
			send(requestTailKind, requestTail{Served: &servedTail{Account: accountID, Mode: agentMode, Usage: usage}})
		}
		return
	}
	s.served.record(accountID, agentMode, usage)
}

// putResponse stores a finished response, and after BeginHandoff sends it to
// the successor too: a client may chain from it on the successor.
func (s *Server) putResponse(id, keyHash, parent string, object map[string]any, input []json.RawMessage) {
	s.handoff.mu.RLock()
	defer s.handoff.mu.RUnlock()
	deadline, stored := s.responses.put(id, keyHash, parent, object, input)
	if send := s.handoff.send; send != nil && stored {
		if tail, ok := newResponseTail(id, keyHash, parent, object, input, deadline); ok {
			send(responseTailKind, tail)
		}
	}
}

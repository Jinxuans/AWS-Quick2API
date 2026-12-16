package quick

import (
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
)

// A seamless update runs two processes for a while: the successor serves every
// new request, the predecessor finishes the turns it has, and the few that
// still reach it on connections it accepted before its listeners closed. They
// share the accounts' Quick connections, and the sessions the predecessor
// leaves behind must reach the successor.
//
// The predecessor calls BeginHandoff once its listeners are closed. Every
// session idle in its pool goes dormant, and the state file the successor reads
// at start lists them with the dormant and deleting ones the predecessor
// already had. What happens afterwards travels as tails, which the successor
// feeds to AdoptTail: the connections the predecessor still holds (tailHeld),
// each one it opens (tailAcquire) and each one it frees (tailRelease), a
// session whose turn ended idle (tailDormant) and a delete it cannot send
// itself (tailDelete). A session whose turn ends waiting for tool results is
// closed and deleted at once: the client's results go to the successor, which
// cannot resume it.
//
// The predecessor does not see the successor's connections, so both may take
// an account's last free one at the same moment; Quick refuses one of the two
// dials, which the gateway answers like any connection limit (a lowered cap
// and another account).

// Tail kinds of the handoff, each with the payload below it.
const (
	tailHeld    = "quick.held"    // heldTail
	tailAcquire = "quick.acquire" // accountTail
	tailRelease = "quick.release" // accountTail
	tailDormant = "quick.dormant" // dormantState
	tailDelete  = "quick.delete"  // deleteState

	// reasonHandoff is the dormant reason of a session the predecessor
	// handed over, and the close reason of the sessions it ends instead.
	reasonHandoff = "handoff"
)

// heldTail names the sockets the predecessor held on an account when it began
// the handoff.
type heldTail struct {
	Account string `json:"account"`
	N       int    `json:"n"`
}

// accountTail names the account a socket of the predecessor was opened or
// freed on.
type accountTail struct {
	Account string `json:"account"`
}

// handoffMode is the state of a manager that began a handoff.
type handoffMode struct {
	send func(kind string, v any)
	// sealed is set once the state file is the last of its sessions: a
	// session that goes dormant after it is a tail instead (dormantMu).
	sealed bool
}

// BeginHandoff hands the manager's sessions and connections to the successor
// that takes over: the warm spares stop, the pool's idle sessions go dormant
// and are saved in the state file for the last time, and every connection
// opened or closed from now on is reported. The turns in flight run on, and
// their sessions are not deletes in the file; a turn that arrives later dials
// a session of its own, which goes to the successor when it ends. send carries
// the tails, in order.
func (m *Manager) BeginHandoff(send func(kind string, v any)) {
	h := &handoffMode{send: send}
	m.dormantMu.Lock()
	first := m.handoff.CompareAndSwap(nil, h)
	m.dormantMu.Unlock()
	if !first {
		return
	}
	m.stopSpares()
	m.retirePool()
	m.dormantMu.Lock()
	h.sealed = true
	m.dormantMu.Unlock()
	m.handOverState(h)
	m.announceHeld(h)
}

// retirePool takes every pooled session out: the resumable ones go dormant,
// the rest are closed and deleted.
func (m *Manager) retirePool() {
	m.sessionsMu.Lock()
	pooled := m.sessions
	m.sessions = make(map[string]*sessionEntry)
	m.sessionsMu.Unlock()
	for key, entry := range pooled {
		m.retire(entry, key, reasonHandoff)
	}
}

// handOverState writes the state file for the last time and gives up what it
// lists: the successor owns the dormant sessions and the deletes from here on.
// Without a state file, or when it cannot be written, they go as tails.
func (m *Manager) handOverState(h *handoffMode) {
	m.stateMu.Lock()
	state := m.snapshotState()
	written := false
	if m.statePath != "" {
		if err := m.writeStateLocked(state); err != nil {
			log.Printf("[quick-ws] handoff: save session state: %v; sending the sessions to the successor directly", err)
		} else {
			written = true
		}
	}
	// Nothing writes the file after the successor read it.
	m.statePath = ""
	m.stateMu.Unlock()
	m.dormantMu.Lock()
	m.dormant = make(map[string]*dormantSession)
	m.pendingDeletes = make(map[string][]pendingDelete)
	m.dormantMu.Unlock()
	log.Printf("[quick-ws] handoff: %d dormant sessions and %d pending deletes go to the successor", len(state.Dormant), len(state.Deletes))
	if written {
		return
	}
	for _, d := range state.Dormant {
		h.send(tailDormant, d)
	}
	for _, d := range state.Deletes {
		h.send(tailDelete, d)
	}
}

// announceHeld tells the successor how many sockets each account still holds
// here, and from then on reports every one that opens or closes. Counting and
// the switch happen under one lock, so a socket is either in the count or
// reported, never both.
func (m *Manager) announceHeld(h *handoffMode) {
	var held []heldTail
	m.slotMu.Lock()
	m.slotSend = h.send
	for accountID, s := range m.slots {
		if s.live > 0 {
			held = append(held, heldTail{Account: accountID, N: s.live})
		}
	}
	m.slotMu.Unlock()
	slices.SortFunc(held, func(a, b heldTail) int { return strings.Compare(a.Account, b.Account) })
	for _, t := range held {
		h.send(tailHeld, t)
	}
}

// AdoptTail applies a tail the predecessor sent; handled is false for a kind
// that is not the manager's.
func (m *Manager) AdoptTail(kind string, raw json.RawMessage) (handled bool, err error) {
	switch kind {
	case tailHeld:
		var t heldTail
		if err := json.Unmarshal(raw, &t); err != nil || t.Account == "" {
			return true, fmt.Errorf("tail %s: %q is not an account's held sockets", kind, raw)
		}
		m.adjustForeign(t.Account, t.N)
	case tailAcquire, tailRelease:
		var t accountTail
		if err := json.Unmarshal(raw, &t); err != nil || t.Account == "" {
			return true, fmt.Errorf("tail %s: %q is not an account", kind, raw)
		}
		delta := 1
		if kind == tailRelease {
			delta = -1
		}
		m.adjustForeign(t.Account, delta)
	case tailDormant:
		var d dormantState
		if err := json.Unmarshal(raw, &d); err != nil {
			return true, fmt.Errorf("tail %s: %w", kind, err)
		}
		m.adoptDormant(d)
	case tailDelete:
		var d deleteState
		if err := json.Unmarshal(raw, &d); err != nil {
			return true, fmt.Errorf("tail %s: %w", kind, err)
		}
		if exists, _ := m.accountUsable(d.Account); exists {
			m.queueDeleteSince(d.Account, d.Thread, d.Since)
		}
	default:
		return false, nil
	}
	return true, nil
}

// adoptDormant files a session the predecessor's turn left idle. A key the
// manager already holds, pooled or dormant, was served by a newer session: the
// predecessor's is deleted instead.
func (m *Manager) adoptDormant(d dormantState) {
	m.sessionsMu.Lock()
	_, pooled := m.sessions[d.Key]
	m.sessionsMu.Unlock()
	m.dormantMu.Lock()
	_, dormant := m.dormant[d.Key]
	m.dormantMu.Unlock()
	if pooled || dormant {
		m.queueDeleteSince(d.Account, d.Thread, d.Since)
		return
	}
	m.placeDormant(d, reasonHandoff, time.Now())
}

// adjustForeign moves the number of connections of the account that the
// predecessor holds. A freed connection goes to the first request waiting.
func (m *Manager) adjustForeign(accountID string, delta int) {
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	m.slotsLocked(accountID).foreign += delta
	if delta < 0 {
		m.freedLocked(accountID)
	}
}

// ReleaseForeignAll frees every connection still counted for the predecessor,
// which has exited and closed them.
func (m *Manager) ReleaseForeignAll() {
	m.slotMu.Lock()
	defer m.slotMu.Unlock()
	for accountID, s := range m.slots {
		if s.foreign != 0 {
			s.foreign = 0
			m.freedLocked(accountID)
		}
	}
}

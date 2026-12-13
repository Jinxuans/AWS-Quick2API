package quick

import (
	"context"
	"fmt"
	"log"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
)

// A conversation whose cloud session sits dormant on an account (its socket
// closed to free a connection, sessions.go) resumes by reattaching a socket,
// which needs a free connection of that account. When every connection is in
// use the request used to move to another account at once, and the history
// was imported there: a prompt-cache write of the whole history, minutes of
// import (production 2026-12-14: 534k tokens, about $3, 60-80 s against
// 7-25 s for a reply on a live session). For a long history the request waits
// a few seconds for a connection of the account first; a short one is cheaper
// to import than to wait for and switches as before.
const (
	// defaultAffinityWait is how long such a request waits for a connection.
	defaultAffinityWait = 5 * time.Second
	// defaultAffinityMinTokens is the estimated history size from which it
	// waits. At the 534k-token imports seen in production a cache write costs
	// about $5.6 per million tokens and an import takes 61-84 s, so 50k
	// tokens is about 30 cents and 6-8 s of import: the wait is worth its
	// few seconds from there up, below it the import is cheaper than the wait.
	defaultAffinityMinTokens = 50_000
	// affinityPoll is how often the wait looks again for a connection that
	// became free without a release: a busy session finishing its turn is
	// only retirable from then on.
	affinityPoll = 100 * time.Millisecond
	// imageTokenEstimate is what an image counts for in a history estimate.
	imageTokenEstimate = 1600
)

// SetAffinityWait sets how long a request whose dormant session sits on a
// full account waits for a connection of it before moving to another account,
// and the estimated history size in tokens from which it waits. A wait <= 0
// switches at once, as before.
func (m *Manager) SetAffinityWait(wait time.Duration, minTokens int) {
	m.affinityWait.Store(int64(max(wait, 0)))
	m.affinityMinTokens.Store(int64(max(minTokens, 0)))
}

// AffinityWait reports the wait and the history size from which it applies.
func (m *Manager) AffinityWait() (wait time.Duration, minTokens int) {
	return time.Duration(m.affinityWait.Load()), int(m.affinityMinTokens.Load())
}

// estimateHistoryTokens is the size of a conversation's system prompt and
// messages in tokens, from their bytes (bytesPerToken) and a flat charge per
// image. It only has to tell a long history from a short one.
func estimateHistoryTokens(system string, messages []chat.Message) int {
	bytes := len(system)
	images := 0
	var walk func(blocks []chat.Block)
	walk = func(blocks []chat.Block) {
		for _, block := range blocks {
			bytes += len(block.Text) + len(block.Name) + len(block.Input)
			if block.Type == "image" || block.Image != nil {
				images++
			}
			walk(block.Content)
		}
	}
	for _, message := range messages {
		walk(message.Blocks)
	}
	return bytes/bytesPerToken + images*imageTokenEstimate
}

// dormantThread is the thread of the account's dormant session for key, ""
// when it has none or the session is past its time to live. It takes nothing:
// the turn that goes on to reattach takes it.
func (m *Manager) dormantThread(key, accountID string) string {
	m.dormantMu.Lock()
	defer m.dormantMu.Unlock()
	rec := m.dormant[key]
	if rec == nil || rec.accountID != accountID || m.dormantTTL <= 0 || time.Since(rec.since) > m.dormantTTL {
		return ""
	}
	return rec.thread
}

// awaitAffinitySlot holds a request whose conversation has a dormant session
// on acct, an account with no free connection and nothing to retire for one,
// until the account has a connection or the affinity wait ends. It returns
// nil when the turn should go on (the account has a connection, or the
// request does not wait: nothing dormant, a free account, a short history),
// the connection limit when the wait ended without one, so that the caller
// moves the request to another account, and the context's error when the
// client left; the route says what the request waited for. It holds no lock
// while it waits and takes no connection: the dial that follows does, and may
// still lose it to another request.
func (m *Manager) awaitAffinitySlot(ctx context.Context, acct auth.Account, req TurnRequest, key string, messages []chat.Message) (Route, error) {
	wait, minTokens := m.AffinityWait()
	if wait <= 0 {
		return Route{}, nil
	}
	thread := m.dormantThread(key, acct.ID)
	if thread == "" || !m.Saturated(acct.ID) {
		return Route{}, nil
	}
	tokens := estimateHistoryTokens(req.System, messages)
	if tokens < minTokens {
		return Route{}, nil
	}
	route := Route{Path: "reattach", Reason: "dormant", Detail: "waited for a connection", Thread: thread}
	start := time.Now()
	got, err := m.waitForSlot(ctx, acct.ID, wait)
	waited := time.Since(start).Round(time.Millisecond)
	tag := fmt.Sprintf("account=%s thread=%s req=%s", acct.ID, thread, req.RequestID)
	switch {
	case err != nil:
		log.Printf("[quick-ws] %s: the client left after waiting %s for a connection to resume its dormant session (about %d tokens of history)", tag, waited, tokens)
		return route, err
	case got:
		log.Printf("[quick-ws] %s: waited %s for a connection to resume its dormant session (about %d tokens of history) and got one", tag, waited, tokens)
		return route, nil
	}
	log.Printf("[quick-ws] %s: waited %s for a connection to resume its dormant session (about %d tokens of history) and got none; moving it to another account, which imports the history", tag, waited, tokens)
	return route, connectionLimit(fmt.Sprintf("all Quick connections of account %s were still in use after waiting %s", acct.ID, waited))
}

// waitForSlot waits up to d for the account to have a connection a dial can
// take: one free, one closing, or a session to retire for it. It reports
// whether it has one when it returns, or the context's error. It holds no
// lock while it waits.
func (m *Manager) waitForSlot(ctx context.Context, accountID string, d time.Duration) (bool, error) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	poll := time.NewTicker(affinityPoll)
	defer poll.Stop()
	for {
		if !m.Saturated(accountID) {
			return true, nil
		}
		m.slotMu.Lock()
		freed := m.slotFreed
		m.slotMu.Unlock()
		select {
		case <-freed:
		case <-poll.C:
		case <-timer.C:
			return !m.Saturated(accountID), nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

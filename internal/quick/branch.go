package quick

import (
	"context"
	"log"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
)

// A request whose history leaves a pooled session's history at one of its
// user messages need not import the whole history into a new session. The
// gateway edits that user message instead (edit_message, the desktop app's
// "edit" and "regenerate"): Quick branches the session there, keeping
// everything before it with a warm prompt cache, and the branch becomes the
// conversation's session. Clients get there through side requests that reuse
// the conversation's history (omp's recap, Claude Code's away summary), a
// retried or edited message, or a reply they stopped.
//
// A fork point is one user message the gateway can edit. Only user messages
// without tool results qualify: Quick forks only at a message, and the tool
// calls a model made cannot be recreated by the client.

// defaultSettleWait bounds how long a stopped reply may take to end before its
// session is closed instead of kept for branching. Quick answers a stop
// within a few seconds.
const defaultSettleWait = 30 * time.Second

// stickStopped marks a prefix whose session had its reply stopped: it is kept
// only for branching.
const stickStopped = "stopped"

type forkPoint struct {
	conv *conversation
	// message is the Quick message_id of the user message; thread is the
	// session it lives on, which the edit names.
	message string
	thread  string
}

// forkableMessage reports a user message the gateway can edit or send as an
// edit: text or images, no tool results.
func forkableMessage(message chat.Message) bool {
	if message.Role != "user" || len(message.ResultBlocks()) > 0 {
		return false
	}
	for _, block := range message.Blocks {
		if (block.Type == "text" && block.Text != "") || block.Type == "image" {
			return true
		}
	}
	return false
}

// addFork records that editing messageID on thread branches c's session after
// the history key names (a chat.Chain key).
func (m *Manager) addFork(c *conversation, key, messageID, thread string) {
	if key == "" || messageID == "" || thread == "" {
		return
	}
	m.forksMu.Lock()
	defer m.forksMu.Unlock()
	if c.closed.Load() {
		return
	}
	if fp, ok := m.forks[key]; !ok || fp.conv != c {
		c.forkKeys = append(c.forkKeys, key)
	}
	m.forks[key] = forkPoint{conv: c, message: messageID, thread: thread}
}

// dropForks forgets c's fork points; its session is gone.
func (m *Manager) dropForks(c *conversation) {
	m.forksMu.Lock()
	defer m.forksMu.Unlock()
	for _, key := range c.forkKeys {
		if fp, ok := m.forks[key]; ok && fp.conv == c {
			delete(m.forks, key)
		}
	}
	c.forkKeys = nil
}

// importForks records the fork points of a freshly imported history; keys is
// its chat.Chain.
func (m *Manager) importForks(c *conversation, imported []chat.Message, keys []string) {
	for index, message := range imported {
		if index > 0 && forkableMessage(message) {
			m.addFork(c, keys[index], historyMessageID(c.thread, index, message), c.thread)
		}
	}
}

// takeFork takes the idle pooled session with a fork point at key out of the
// pool. A session whose stopped reply is still ending is waited for.
func (m *Manager) takeFork(ctx context.Context, key, accountID string) (*conversation, forkPoint, bool) {
	for range 2 {
		m.forksMu.Lock()
		fp, ok := m.forks[key]
		var settling chan struct{}
		if ok {
			settling = fp.conv.settling
		}
		m.forksMu.Unlock()
		if !ok || fp.conv.acct.ID != accountID || fp.conv.closed.Load() {
			return nil, forkPoint{}, false
		}
		if settling != nil {
			select {
			case <-settling:
				continue
			case <-ctx.Done():
			case <-time.After(m.settleWait):
			}
			return nil, forkPoint{}, false
		}
		if !m.takeConversation(fp.conv) {
			return nil, forkPoint{}, false
		}
		return fp.conv, fp, true
	}
	return nil, forkPoint{}, false
}

// takeConversation removes c from the pool if it is there and not waiting for
// tool results.
func (m *Manager) takeConversation(c *conversation) bool {
	m.sessionsMu.Lock()
	defer m.sessionsMu.Unlock()
	for key, entry := range m.sessions {
		if entry.conv != c {
			continue
		}
		if entry.waiting() || c.closed.Load() {
			return false
		}
		delete(m.sessions, key)
		return true
	}
	return false
}

// branchConversation serves a request on a branch of a pooled session when
// the request's history ends where a fork point starts: its last message
// replaces that user message. ok is false when no session can.
func (m *Manager) branchConversation(ctx context.Context, acct auth.Account, req TurnRequest, stickKey string, messages []chat.Message, last chat.Message) (conv *conversation, route Route, ok bool, err error) {
	if len(messages) < 2 || !forkableMessage(last) || len(req.Images) > 0 {
		return nil, Route{}, false, nil
	}
	prefix := messages[:len(messages)-1]
	key := chat.Chain(accountIdentity(acct), req.AgentMode, req.System, prefix)[len(prefix)]
	conv, fp, found := m.takeFork(ctx, key, acct.ID)
	if !found {
		return nil, Route{}, false, nil
	}
	// After takeFork: a stopped reply's session says so once it settled.
	reason, detail := m.missReason(stickKey, acct.ID)
	route = Route{Path: "branch", Reason: reason, Detail: detail, Thread: fp.thread}
	conv.req.Store(req.RequestID)
	registry, err := newToolRegistry(req.Tools)
	if err != nil {
		conv.close("invalid_tools")
		return nil, route, true, err
	}
	conv.registry = registry
	if err := conv.register(ctx); err != nil {
		conv.close("register_failed")
		return nil, route, true, err
	}
	conv.edit = &fp
	conv.branchOnly = false
	conv.chain, conv.chainLen = key, len(prefix)
	conv.importedResults = false
	conv.textPrefix = ""
	// The session leaves the history it held for this request's.
	m.markStick(conv.currentStickKey(), conv, stickAdvanced)
	conv.stickKey.Store(stickKey)
	m.claimStick(stickKey, conv, stickInUse)
	return conv, route, true, nil
}

// branchFailed is an edit Quick could not branch: the conversation closes and
// the turn is retried, which imports the history instead.
func branchFailed(cause error) *UpstreamError {
	return &UpstreamError{Kind: "error", Code: "branch_failed", Msg: "Quick cloud could not branch the session: " + cause.Error(), Retryable: true}
}

// branchSession is the session a tree frame says the edit created.
func branchSession(payload map[string]any) string {
	if branch, ok := payload["new_branch"].(map[string]any); ok {
		if id := stringField(branch, "sessionId"); id != "" {
			return id
		}
	}
	return stringField(payload, "active_branch_id")
}

// prefixChain is the chat.Chain key of messages[:len(messages)-1].
func (c *conversation) prefixChain(identity string, req TurnRequest, messages []chat.Message) string {
	if c.chainLen == len(messages)-1 {
		return c.chain
	}
	return chat.Chain(identity, req.AgentMode, req.System, messages)[len(messages)-1]
}

// advanceChain records that the session now holds messages plus reply.
func (c *conversation) advanceChain(identity string, req TurnRequest, messages []chat.Message, reply chat.Message) {
	var key string
	switch c.chainLen {
	case len(messages):
		key = c.chain
	case len(messages) - 1:
		key = chat.ChainNext(c.chain, messages[len(messages)-1])
	default:
		key = chat.Chain(identity, req.AgentMode, req.System, messages)[len(messages)]
	}
	c.chain, c.chainLen = chat.ChainNext(key, reply), len(messages)+1
}

// leave handles a client that left mid-reply: the reply is stopped, and the
// session is kept for branching at the stopped user message when forkKey
// names it (the history before it), otherwise closed. The fork point is
// recorded before the reply ends, so a request arriving meanwhile waits for
// the session instead of importing.
func (c *conversation) leave(forkKey string) {
	c.stopGeneration()
	if forkKey == "" || len(c.pending) > 0 || c.branchPending {
		// A tool call nobody will answer keeps Quick waiting; before Quick
		// names the branch an edit made, the stop reached the wrong session.
		c.close("client_gone")
		return
	}
	m := c.mgr
	m.forksMu.Lock()
	c.settling = make(chan struct{})
	m.settlingConvs[c] = struct{}{}
	m.forksMu.Unlock()
	m.addFork(c, forkKey, c.lastUserID, c.thread)
	go c.settleStopped()
}

// settleStopped waits for Quick to end the stopped reply, then pools the
// session for branching only: no client history matches it, as it holds the
// stopped message, the partial reply and Quick's "You stopped the response"
// note. Editing before the reply ends mixes its remaining frames into the
// edit's. It owns the socket's events, as the turn goroutine did.
func (c *conversation) settleStopped() {
	m := c.mgr
	defer func() {
		m.forksMu.Lock()
		settling := c.settling
		c.settling = nil
		delete(m.settlingConvs, c)
		m.forksMu.Unlock()
		close(settling)
	}()
	if !c.awaitStopped(m.settleWait) || isClosed(m.janitorStop) {
		c.close("client_gone")
		return
	}
	c.branchOnly = true
	c.chainLen = -1
	c.current = ""
	c.textPrefix = ""
	m.markStick(c.currentStickKey(), c, stickStopped)
	// Pooled under a key no request history produces, as one-shot so a full
	// account retires it first and never keeps it dormant; takeFork finds it.
	c.publishSession("stopped:"+NewUUID(), nil, true)
}

// awaitStopped consumes the stopped reply's frames until Quick ends it.
func (c *conversation) awaitStopped(wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-timer.C:
			return false
		case batch, ok := <-c.batches:
			if !ok {
				return false
			}
			for _, event := range batch {
				c.noteInbound(event.kind)
				switch event.kind {
				case "permission_request":
					if _, err := c.permission(event); err != nil {
						return false
					}
				case "tool_call", "error", "stream_ended", "turn_failed", "session_error", "stream_error":
					// A tool call nobody will answer or a broken stream:
					// the session cannot be kept.
					return false
				case "turn_aborted":
					return true
				case "turn_usage":
					// Evidence for an open question: whether Quick reports the
					// usage of a reply it was asked to stop. A stopped turn's
					// usage reaches no client either way.
					if usage := parseUsage(event.payload); usage != nil {
						log.Printf("[quick-ws] usage after stop_generation %s in=%d cr=%d cw=%d out=%d",
							c.logTag(), usage.InputTokens, usage.CacheReadTokens, usage.CacheWriteTokens, usage.OutputTokens)
					}
				case "message_complete":
					if event.payload["continuation_expected"] != true {
						return true
					}
				}
			}
		}
	}
}

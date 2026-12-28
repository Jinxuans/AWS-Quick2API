package quick

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"quick2api/internal/auth"
	"quick2api/internal/chat"
	"quick2api/internal/clientversion"
	"quick2api/internal/netguard"
	"quick2api/internal/netproxy"
)

// AuthError indicates an HTTP 401/403 from the Quick AIDP gateway (token rejected).
type AuthError struct {
	Status int
	Msg    string
}

func (e *AuthError) Error() string {
	return fmt.Sprintf("quick auth error (%d): %s", e.Status, e.Msg)
}

// AttachmentRejectedError is a file Quick refused because of what it is (an
// unsupported type) or what it holds (a DLP policy block): the caller's file
// is the problem, not the account or the service.
type AttachmentRejectedError struct {
	Msg string
}

func (e *AttachmentRejectedError) Error() string { return e.Msg }

// Attachment represents a cloud attachment reference on user_message.
type Attachment struct {
	Type          string `json:"type"`
	Name          string `json:"name"`
	Size          int    `json:"size"`
	MimeType      string `json:"mimeType"`
	Path          string `json:"path,omitempty"`
	AttachmentID  string `json:"attachmentId,omitempty"`
	ContentSha256 string `json:"contentSha256,omitempty"`
	Data          string `json:"data,omitempty"`
}

// TurnUsage holds token and model metadata emitted by Quick's turn_usage frame.
type TurnUsage struct {
	InputTokens      int     `json:"input_tokens"`
	OutputTokens     int     `json:"output_tokens"`
	CacheReadTokens  int     `json:"cache_read_tokens"`
	CacheWriteTokens int     `json:"cache_write_tokens"`
	TotalTokens      int     `json:"total_tokens"`
	Model            string  `json:"model"`
	ResolvedModelID  string  `json:"resolved_model_id"`
	ServedModelID    string  `json:"served_model_id"`
	CostUSD          float64 `json:"cost_usd"`
	ContextWindow    int     `json:"context_window"`
	// StagedOutputTokens is the part of OutputTokens that answered the
	// staged parts of a prompt (stagedTurn): Quick acknowledging each part
	// before the reply. Set on the attempt's total (usageTotal.event).
	StagedOutputTokens int `json:"-"`
	// CacheWrite1hTokens is the part of CacheWriteTokens cached for an hour
	// rather than five minutes. Quick never reports it; a usage the gateway
	// bills from its own count sets it (server/billing.go).
	CacheWrite1hTokens int `json:"-"`
}

// add sums another model call's billed tokens and cost into u; the model and
// context fields stay u's.
func (u *TurnUsage) add(o TurnUsage) {
	u.InputTokens += o.InputTokens
	u.OutputTokens += o.OutputTokens
	u.CacheReadTokens += o.CacheReadTokens
	u.CacheWriteTokens += o.CacheWriteTokens
	u.TotalTokens += o.TotalTokens
	u.CostUSD += o.CostUSD
}

// sameCounts reports frames equal in every count and in cost.
func (u TurnUsage) sameCounts(o TurnUsage) bool {
	return u.InputTokens == o.InputTokens && u.OutputTokens == o.OutputTokens &&
		u.CacheReadTokens == o.CacheReadTokens && u.CacheWriteTokens == o.CacheWriteTokens &&
		u.TotalTokens == o.TotalTokens && u.CostUSD == o.CostUSD
}

// costTolerance is how far apart two reports of one charge may be. Quick sends
// cost_usd as a decimal, and a total frame's cost is the decimal sum of the
// calls it covers: 0.1 + 0.2 is 0.30000000000000004 here and 0.3 there, so an
// exact comparison misses the total and bills the calls a second time.
const costTolerance = 1e-9

// coversCost reports u at least o in cost, within costTolerance: absolutely
// for small costs, relative to o for large ones.
func (u TurnUsage) coversCost(o TurnUsage) bool {
	return u.CostUSD >= o.CostUSD-math.Max(costTolerance, math.Abs(o.CostUSD)*costTolerance)
}

// covers reports a frame at least o in every count and in cost, as a running
// total that includes o would be.
func (u TurnUsage) covers(o TurnUsage) bool {
	return u.InputTokens >= o.InputTokens && u.OutputTokens >= o.OutputTokens &&
		u.CacheReadTokens >= o.CacheReadTokens && u.CacheWriteTokens >= o.CacheWriteTokens &&
		u.coversCost(o)
}

// usageTotal is what one attempt cost. An attempt sends several user messages
// when it stages a prompt, and Quick answers each with model calls of its
// own: consecutive messages on one thread report their own usage, not a
// running total (livetest T frames.log:78 and :115: cr 0 / cw 60,954, then
// cr 60,954 / cw 435, each with its own cost), so the messages are added.
//
// The reply to one message makes several model calls when Quick runs one of
// its own tools between two of them, and no capture shows how it reports
// them: every turn_usage frame carries the same ten fields, and the message id
// on the envelope names the message, not the call (livetest T: two calls of
// one message, both id=msg-48a71af7, on two requests). Added, a running total
// would be billed twice; so a frame at least the message's usage so far in
// every count and in cost is taken for that total and replaces it, and any
// other frame is added. Replacing can only under-report: a small first call
// that a later one covers. A frame equal to the one before it in every count
// and in cost is a repeat, counted but not taken. The model and context fields
// come from the last frame naming them.
type usageTotal struct {
	// done is the usage of the messages answered before the current one,
	// message the current one's, from taken frames.
	done    TurnUsage
	message TurnUsage
	taken   int
	// models holds the model and context fields.
	models   TurnUsage
	previous *TurnUsage
	// frames counts the frames that carried usage, repeats among them;
	// summed and cumulative record how frames after a message's first were
	// taken.
	frames     int
	repeats    int
	summed     bool
	cumulative bool
}

// add counts one frame's usage and says how it was taken: "repeat",
// "summed", "cumulative", or "first" for the first of its message.
func (t *usageTotal) add(u TurnUsage) string {
	t.frames++
	if t.previous != nil && t.previous.sameCounts(u) {
		t.repeats++
		return "repeat"
	}
	t.previous = &u
	how := "first"
	switch {
	case t.taken == 0:
		t.message.add(u)
	case u.covers(t.message):
		t.message = TurnUsage{}
		t.message.add(u)
		t.cumulative = true
		how = "cumulative"
	default:
		t.message.add(u)
		t.summed = true
		how = "summed"
	}
	t.taken++
	if u.Model != "" {
		t.models.Model = u.Model
	}
	if u.ResolvedModelID != "" {
		t.models.ResolvedModelID = u.ResolvedModelID
	}
	if u.ServedModelID != "" {
		t.models.ServedModelID = u.ServedModelID
	}
	if u.ContextWindow > 0 {
		t.models.ContextWindow = u.ContextWindow
	}
	return how
}

// endMessage closes the current message: the next frame is another
// message's first.
func (t *usageTotal) endMessage() {
	t.done.add(t.message)
	t.message = TurnUsage{}
	t.taken = 0
}

// mode says how frames after a message's first were taken: "single" when no
// message had more than one, "summed", "cumulative", or "mixed" for both.
func (t *usageTotal) mode() string {
	switch {
	case t.summed && t.cumulative:
		return "mixed"
	case t.summed:
		return "summed"
	case t.cumulative:
		return "cumulative"
	}
	return "single"
}

// event is the turn_usage event reporting the usage so far.
func (t *usageTotal) event() StreamEvent {
	sum := t.models
	sum.add(t.done)
	sum.add(t.message)
	sum.StagedOutputTokens = t.done.OutputTokens
	return StreamEvent{Kind: "turn_usage", Usage: &sum, UsageFrames: t.frames, UsageRepeats: t.repeats, UsageMode: t.mode()}
}

// StreamEvent represents a single normalized event delivered to a turn consumer.
type StreamEvent struct {
	Kind string // "text_delta", "thinking_delta", "tool_use", "turn_usage", "sent", "complete", "error", "guardrail_blocked", "usage_blocked", "rate_limited", "tool_start", "diagnostic"
	Text string
	Tool *ToolUse
	// Usage is the attempt's usage so far ("turn_usage"): the model calls
	// Quick reported in it, staged parts included, combined as usageTotal
	// says.
	// UsageFrames counts the turn_usage frames that carried usage,
	// UsageRepeats those of them taken for a repeat and not added, and
	// UsageMode says how the others were combined (usageTotal.mode).
	Usage        *TurnUsage
	UsageFrames  int
	UsageRepeats int
	UsageMode    string
	ErrorCode    string
	ErrorMsg     string
	Retryable    bool
	FailedFrame  string
	// TurnFatal marks a terminal error frame Quick sent with turn_fatal=true:
	// the cloud turn failed and cannot continue.
	TurnFatal bool
	ToolName  string
	// Frames is the number of frames that carried the turn upstream ("sent").
	Frames int
	// Reply is the assistant message the turn produced ("complete"); nil for a
	// reasoning-only reply, which is not replayable history.
	Reply *chat.Message
	// Pooled reports that the cloud session stays reusable ("complete").
	Pooled bool
	// Diag is log-only evidence about the attempt ("diagnostic").
	Diag *Diagnostic
	// OverflowTokens and OverflowLimit carry a context overflow's estimated
	// request tokens and the staging ceiling, so the HTTP layer can word each
	// protocol's error from numbers instead of parsing the message.
	OverflowTokens int
	OverflowLimit  int
}

// Manager manages Quick cloud conversations and account-level REST calls.
type Manager struct {
	store *auth.Store
	// proxyURL and debug change at runtime (runtime.go); quotaEvery is set
	// when the quota refresher starts (quota.go).
	proxyURL   atomic.Value // string
	debug      atomic.Bool
	quotaEvery atomic.Int64 // time.Duration
	// outpostEvery steers the device-record janitor (outposts.go).
	outpostEvery atomic.Int64 // time.Duration
	outpostPar   atomic.Int64 // accounts cleaned at once; 0 reads as 1
	// outpostMu guards outpostBusy: the accounts whose device records are
	// being read or cleaned.
	outpostMu   sync.Mutex
	outpostBusy map[string]bool
	// isolationEvery steers the agent files and memory guard (isolation.go);
	// isolationBusy holds the accounts being checked, isolationQueued those
	// waiting for the check after a turn with Quick's own tools.
	isolationEvery  atomic.Int64 // time.Duration
	isolationBusy   sync.Map
	isolationQueued sync.Map
	idleTimeout     time.Duration
	baseTr          *http.Transport

	clientMu    sync.Mutex
	httpClients map[string]*http.Client // keyed by effective resolved proxy URL
	// gwMu guards gwHosts, the enterprise gateway discovery cache.
	gwMu    sync.Mutex
	gwHosts map[string]gatewayHostEntry
	// reservedMu guards reserved, accounts exclusively bound to API keys that
	// the global warm-spare pool must not dial or hand out.
	reservedMu sync.RWMutex
	reserved   map[string]bool

	mu          sync.Mutex
	sessionTTL  time.Duration
	maxSessions int
	heartbeat   time.Duration
	// warm holds the pre-dialed spare sockets and warmTTL how long an unused
	// one is kept (0: the pool is off); the arrivals decide how many are held
	// (warm.go).
	warm    warmPool
	warmTTL atomic.Int64 // time.Duration

	// liveConvs counts conversation sockets whose reader is still running.
	liveConvs atomic.Int64
	// preloadByReq counts the misses of each request that is retrying after
	// one, so a request gives up after preloadRetries (tools.go).
	preloadReqMu sync.Mutex
	preloadByReq map[string]*requestMisses
	// turns runs every turn's goroutine and cleanup the background work of
	// each closed conversation (socket close, device release and removal).
	// Close waits for the turns first, so the sessions they publish and the
	// conversations they close are part of the shutdown, then for the
	// cleanups (closing.go).
	turns, cleanup closingGroup

	sessionsMu sync.Mutex
	sessions   map[string]*sessionEntry
	// pendingTools names the account holding the session that waits for each
	// tool call (sessionsMu). A request carrying its results takes that
	// session by its calls (takePending), so it has to reach that account:
	// another one imports the history instead and the session waits out
	// pendingRetire.
	pendingTools map[string]string

	stickMu sync.Mutex
	stick   map[string]stickyAccount

	// slotMu guards per-account connection accounting (slots.go) and the
	// queue of requests waiting for a connection, oldest first.
	slotMu    sync.Mutex
	slots     map[string]*accountSlots
	maxConns  int
	slotFreed chan struct{} // closed and replaced on every slot release
	waiting   []*waiter
	// slotSend reports each taken and released slot to the successor once BeginHandoff
	// counted the held ones (slotMu).
	slotSend func(kind string, v any)

	// handoff is set once BeginHandoff ran (handoff.go); its sealed flag is
	// guarded by dormantMu.
	handoff atomic.Pointer[handoffMode]

	// actorMu guards actors, each account's user ARN (accountActor).
	actorMu sync.Mutex
	actors  map[string]accountActor

	// pendingRetire is how long a session waits for tool results before its
	// connection may be needed elsewhere (slots.go); 0 never.
	pendingRetire atomic.Int64 // time.Duration
	// orphanGrace is how long a session waiting for tool results is kept
	// after another request shows its conversation went on without them
	// (retireOrphans); 0 retires it at once.
	orphanGrace atomic.Int64 // time.Duration
	// affinityWait is how long a request whose dormant session sits on a
	// full account waits for a connection of it before moving to another
	// account, when its history has at least affinityMinTokens estimated
	// tokens (affinity.go); 0 never waits.
	affinityWait      atomic.Int64 // time.Duration
	affinityMinTokens atomic.Int64

	// dormantMu guards cloud sessions kept without a socket (dormant.go) and
	// sessions waiting for a session_delete.
	dormantMu      sync.Mutex
	dormant        map[string]*dormantSession
	dormantTTL     time.Duration
	pendingDeletes map[string][]pendingDelete

	// forksMu guards the user messages pooled sessions can branch at
	// (branch.go), each conversation's forkKeys and settling, and the
	// conversations whose stopped reply is still ending.
	forksMu       sync.Mutex
	forks         map[string]forkPoint
	settlingConvs map[*conversation]struct{}
	// settleWait bounds how long a stopped reply may take to end before its
	// session is closed instead of kept for a branch.
	settleWait time.Duration

	// liveMu guards live: the conversations holding a cloud session,
	// pooled or serving a turn (state.go).
	liveMu sync.Mutex
	live   map[*conversation]struct{}
	// stateMu guards the session state file (state.go): its path, "" when
	// disabled, the bytes written last, the buffer the next save goes into,
	// and the encoder that remembers the last save's entries.
	stateMu   sync.Mutex
	statePath string
	stateLast []byte
	stateNext []byte
	stateEnc  stateEncoder
	stateKick chan struct{}
	// stateDone closes when the state writer exits.
	stateDone chan struct{}

	janitorStop chan struct{}
	closeOnce   sync.Once
}

// surfaceType is the client surface the gateway reports to Quick: the
// Windows desktop app, whose version clientversion holds.
const surfaceType = "QUICK_WORK_DESKTOP_WINDOWS"

// NewManager creates a Quick transport manager.
func NewManager(store *auth.Store, proxyURL string, debug bool) (*Manager, error) {
	if err := netproxy.Validate(proxyURL); err != nil {
		return nil, err
	}
	baseTr := &http.Transport{
		MaxIdleConns:        32,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 15 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	m := &Manager{
		store:          store,
		idleTimeout:    120 * time.Second,
		baseTr:         baseTr,
		httpClients:    make(map[string]*http.Client),
		gwHosts:        make(map[string]gatewayHostEntry),
		sessionTTL:     10 * time.Minute,
		maxSessions:    4,
		heartbeat:      defaultHeartbeat,
		sessions:       make(map[string]*sessionEntry),
		pendingTools:   make(map[string]string),
		stick:          make(map[string]stickyAccount),
		slots:          make(map[string]*accountSlots),
		maxConns:       defaultMaxConnections,
		slotFreed:      make(chan struct{}),
		actors:         make(map[string]accountActor),
		dormant:        make(map[string]*dormantSession),
		dormantTTL:     defaultDormantTTL,
		pendingDeletes: make(map[string][]pendingDelete),
		forks:          make(map[string]forkPoint),
		settlingConvs:  make(map[*conversation]struct{}),
		settleWait:     defaultSettleWait,
		live:           make(map[*conversation]struct{}),
		stateKick:      make(chan struct{}, 1),
		stateDone:      make(chan struct{}),
		janitorStop:    make(chan struct{}),
	}
	m.proxyURL.Store(strings.TrimSpace(proxyURL))
	m.debug.Store(debug)
	m.pendingRetire.Store(int64(defaultPendingRetire))
	m.orphanGrace.Store(int64(defaultOrphanGrace))
	m.SetAffinityWait(defaultAffinityWait, defaultAffinityMinTokens)
	go m.janitor()
	return m, nil
}

// imageHTTP is shared so remote image fetches reuse connections. Image URLs come from API
// callers, so the client only dials public addresses (no loopback, LAN or metadata service).
var imageHTTP = netguard.PublicHTTPClient(15 * time.Second)

// imageClient fetches remote image URLs for attachment upload.
func (m *Manager) imageClient() *http.Client {
	return imageHTTP
}

func (m *Manager) effectiveProxy(acct auth.Account) string {
	return netproxy.Resolve(acct.ProxyURL, m.globalProxy())
}

func (m *Manager) httpClientForProxy(effectiveProxy string) (*http.Client, error) {
	m.clientMu.Lock()
	defer m.clientMu.Unlock()
	if c, ok := m.httpClients[effectiveProxy]; ok {
		return c, nil
	}
	tr, err := netproxy.NewTransport(m.baseTr, effectiveProxy)
	if err != nil {
		return nil, err
	}
	c := &http.Client{Transport: tr, Timeout: 35 * time.Second}
	m.httpClients[effectiveProxy] = c
	return c, nil
}

// SetStreamIdleTimeout configures the per-turn idle watchdog duration (<=0 disables).
func (m *Manager) SetStreamIdleTimeout(d time.Duration) {
	m.mu.Lock()
	m.idleTimeout = d
	m.mu.Unlock()
}

func (m *Manager) getIdleTimeout() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.idleTimeout
}

// Close ends every pooled conversation and removes their temporary devices.
// With the session state file enabled, resumable sessions are kept for the
// next process and the file is written last; otherwise every cloud session
// is deleted.
func (m *Manager) Close() {
	m.closeOnce.Do(func() {
		m.stopSpares()
		close(m.janitorStop)
		// A server drains its requests before it closes the manager, which
		// ends their turns soon after; a turn still running would publish
		// its session after the pool was swept, or close a conversation
		// whose cleanup nobody waits for.
		if !m.turns.Close(turnDrainWait) {
			log.Printf("[quick-ws] shutdown: turns still running after %s", turnDrainWait)
		}
		if m.stateEnabled() {
			<-m.stateDone
		}
		m.closeSessions()
	})
}

// turnDrainWait bounds how long Close waits for the turns still running.
const turnDrainWait = 5 * time.Second

// ActiveConnections returns the number of live conversation WebSockets,
// pooled and in flight.
func (m *Manager) ActiveConnections() int {
	return int(m.liveConvs.Load())
}

// InvalidateConn closes every pooled conversation for an account (after a
// 401, token refresh or proxy change), forgets its dormant sessions and stops
// routing its prefixes there.
func (m *Manager) InvalidateConn(accountID string) {
	m.forgetActor(accountID)
	m.dropSpare(accountID, "invalidated")
	var stale []*conversation
	m.sessionsMu.Lock()
	for key, entry := range m.sessions {
		if entry.accountID == accountID {
			stale = append(stale, entry.conv)
			delete(m.sessions, key)
		}
	}
	m.sessionsMu.Unlock()
	m.dropDormant(accountID)
	if len(stale) > 0 {
		// The sockets are still authenticated; use one to delete the dormant
		// sessions before they all close.
		m.drainDeletes(accountID, stale[0])
	}
	for _, conv := range stale {
		conv.close("invalidated")
	}
	m.stickMu.Lock()
	for key, entry := range m.stick {
		if entry.accountID == accountID {
			entry.state = stickInvalidated
			m.stick[key] = entry
		}
	}
	m.stickMu.Unlock()
}

// ReconcileReload closes pooled conversations only for accounts that were removed,
// disabled, or changed outbound proxy, leaving unchanged healthy accounts intact.
func (m *Manager) ReconcileReload(res auth.ReloadResult) {
	seen := make(map[string]bool)
	for _, list := range [][]string{res.Removed, res.Disabled, res.ProxyChanged} {
		for _, id := range list {
			if id != "" && !seen[id] {
				seen[id] = true
				m.InvalidateConn(id)
			}
		}
	}
}

// FetchIdentity opens a short-lived AIDP socket, records the account's email
// and display name from Quick's `connected` frame and closes it again. No
// socket is kept per account: conversations open their own.
func (m *Manager) FetchIdentity(ctx context.Context, acct auth.Account) error {
	if acct.IsGateway() {
		return m.fetchGatewayIdentity(ctx, acct)
	}
	tenant, err := url.Parse(acct.TenantURL)
	if err != nil || tenant.Host == "" {
		return fmt.Errorf("invalid tenant_url for %s", acct.ID)
	}
	scheme := "wss"
	if tenant.Scheme == "http" {
		// Local stand-ins and tests use plain HTTP.
		scheme = "ws"
	}
	working := NewUUID()
	outpost := stableOutpostID(acct)
	query := url.Values{}
	query.Set("surfaceType", surfaceType)
	query.Set("token", acct.AccessToken)
	query.Set("outpostId", outpost)
	query.Set("workingSessionId", working)
	query.Set("replayContext", newReplayContext())
	query.Set("channel", channelName)
	endpoint := url.URL{
		Scheme:   scheme,
		Host:     tenant.Host,
		Path:     "/streaming/quickwork-chat-bidirectional-stream",
		RawQuery: query.Encode(),
	}

	effectiveProxy := m.effectiveProxy(acct)
	dialer := websocket.Dialer{
		HandshakeTimeout: 25 * time.Second,
		ReadBufferSize:   wsReadBufferSize,
		WriteBufferSize:  wsWriteBufferSize,
		WriteBufferPool:  wsWriteBufferPool,
	}
	if err := netproxy.ConfigureWebSocketDialer(&dialer, effectiveProxy); err != nil {
		return err
	}
	headers := http.Header{}
	setQuickWSHeaders(headers, acct, outpost, working)
	ws, resp, err := dialer.DialContext(ctx, endpoint.String(), headers)
	if err != nil {
		if resp != nil {
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				return &AuthError{Status: resp.StatusCode, Msg: "websocket handshake rejected"}
			}
			return fmt.Errorf("ws dial failed (http %d): %w", resp.StatusCode, netproxy.SanitizeError(err, effectiveProxy))
		}
		return fmt.Errorf("ws dial failed: %w", netproxy.SanitizeError(err, effectiveProxy))
	}
	defer ws.Close()
	stopWatch := context.AfterFunc(ctx, func() { _ = ws.Close() })
	defer stopWatch()
	ws.SetReadLimit(wsReadLimit)
	_ = ws.SetReadDeadline(time.Now().Add(25 * time.Second))

	connectPayload := map[string]any{
		"actor_id":    "",
		"surfaceType": surfaceType,
		"outpostId":   outpost,
		"appVersion":  clientversion.Version,
	}
	addDesktopCapabilities(connectPayload)
	frame, err := EncodeAIDPFrame(map[string]any{
		"type":    "session_connect",
		"payload": connectPayload,
	})
	if err != nil {
		return err
	}
	_ = ws.SetWriteDeadline(time.Now().Add(20 * time.Second))
	if err := ws.WriteMessage(websocket.BinaryMessage, frame); err != nil {
		return fmt.Errorf("send session_connect: %w", err)
	}

	var decoder EventStreamDecoder
	for {
		messageType, data, err := ws.ReadMessage()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("waiting for Quick connected frame: %w", err)
		}
		if messageType != websocket.BinaryMessage {
			continue
		}
		msgs, decodeErr := decoder.Feed(data)
		for _, raw := range msgs {
			event := DecodeAIDPEvent(raw)
			if event == nil {
				continue
			}
			if event.IsError {
				return errors.New(event.ErrorString())
			}
			var envelope struct {
				Type    string          `json:"type"`
				Payload json.RawMessage `json:"payload"`
			}
			if json.Unmarshal(event.RawJSON, &envelope) != nil || envelope.Type != "connected" {
				continue
			}
			email, name, awsAccountID, externalID := parseConnectedUserProfile(envelope.Payload)
			if m.store != nil && (email != "" || name != "" || awsAccountID != "" || externalID != "") {
				m.store.UpdateProfile(acct.ID, email, name, awsAccountID, externalID)
			}
			return nil
		}
		if decodeErr != nil {
			return fmt.Errorf("waiting for Quick connected frame: %w", decodeErr)
		}
	}
}

// FetchUsage reads the account's profile/usage quota snapshot.
func (m *Manager) FetchUsage(ctx context.Context, acct auth.Account) (map[string]any, error) {
	raw, err := m.invokeAgent(ctx, acct, http.MethodGet, "profile/usage", nil)
	if err != nil {
		return nil, err
	}
	var usage map[string]any
	if err := json.Unmarshal(raw, &usage); err != nil {
		return nil, fmt.Errorf("profile/usage returned no object: %w", err)
	}
	if acct.IsGateway() {
		// Enterprise profile/usage returns subscription: null; the plan
		// edition lives on currentUser. Carry it as subscription_type when
		// Quick omits one, and persist it on the account after the first read.
		edition := strings.TrimSpace(acct.Edition)
		if edition == "" {
			if user, uerr := m.gatewayCurrentUser(ctx, acct); uerr == nil {
				edition = strings.TrimSpace(user.Edition)
				if edition != "" && m.store != nil {
					m.store.UpdateEdition(acct.ID, edition)
				}
			}
		}
		if edition != "" {
			sub, ok := usage["subscription"].(map[string]any)
			if !ok || sub == nil {
				sub = map[string]any{}
				usage["subscription"] = sub
			}
			if st, _ := sub["subscription_type"].(string); strings.TrimSpace(st) == "" {
				sub["subscription_type"] = edition
			}
		}
	}
	return usage, nil
}

type parsedQuotaWindow struct {
	used, limit, percent int
	resetsAt             int64
	resumeMin            int
}

// parseQuotaWindow reads one profile/usage bucket. percent is null in some
// enterprise overage_monthly responses, so it is derived from used/limit when
// absent (floor, so a nearly full window stays under 100%).
func parseQuotaWindow(v any) (parsedQuotaWindow, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return parsedQuotaWindow{}, false
	}
	w := parsedQuotaWindow{
		used:      toInt(m["used"]),
		limit:     toInt(m["limit"]),
		percent:   toInt(m["percent"]),
		resetsAt:  toInt64(m["resets_at"]),
		resumeMin: toInt(m["resume_in_minutes"]),
	}
	if m["percent"] == nil && w.limit > 0 {
		w.percent = w.used * 100 / w.limit
	}
	return w, true
}

// ParseQuota converts a raw profile/usage response map into a structured auth.QuotaInfo.
func ParseQuota(raw map[string]any) *auth.QuotaInfo {
	if len(raw) == 0 {
		return nil
	}
	q := &auth.QuotaInfo{UpdatedAt: time.Now().Unix()}
	hasAny := false
	monthly, hasMonthly := parseQuotaWindow(raw["monthly"])
	overage, hasOverage := parseQuotaWindow(raw["overage_monthly"])
	switch {
	case hasMonthly:
		q.MonthlyUsed = monthly.used
		q.MonthlyLimit = monthly.limit
		q.MonthlyPercent = monthly.percent
		q.MonthlyResetsAt = monthly.resetsAt
		hasAny = true
		if hasOverage {
			q.OverageUsed = overage.used
			q.OverageLimit = overage.limit
			q.OveragePercent = overage.percent
			q.OverageResetsAt = overage.resetsAt
			hasAny = true
		}
	case hasOverage:
		// Organization/Enterprise accounts omit monthly and report the
		// plan's monthly agent-hour entitlement under overage_monthly (for
		// example Enterprise: 18 hours = 1080 minutes). Use it as the monthly
		// window, but as a soft limit: usage beyond it is billable overage,
		// not a hard quota stop.
		q.MonthlyUsed = overage.used
		q.MonthlyLimit = overage.limit
		q.MonthlyPercent = overage.percent
		q.MonthlyResetsAt = overage.resetsAt
		q.MonthlySoft = true
		hasAny = true
	}
	if s, ok := parseQuotaWindow(raw["session"]); ok {
		q.SessionUsed = s.used
		q.SessionLimit = s.limit
		q.SessionPercent = s.percent
		q.SessionResetsAt = s.resetsAt
		q.SessionResumeMin = s.resumeMin
		hasAny = true
	}
	if sub, ok := raw["subscription"].(map[string]any); ok {
		if st, ok := sub["subscription_type"].(string); ok {
			q.SubscriptionType = st
			hasAny = true
		}
		if ft, ok := sub["free_trial_metadata"].(map[string]any); ok {
			if st, ok := ft["status"].(string); ok {
				q.TrialStatus = st
				hasAny = true
			}
			// expiry_date is Unix seconds (1799578158 on 2026-12-12).
			if at := toInt64(ft["expiry_date"]); at > 0 {
				if at > 1e12 {
					at /= 1000
				}
				q.TrialExpiresAt = at
			}
		}
	}
	if !hasAny {
		return nil
	}
	return q
}

func toInt(v any) int {
	return int(toInt64(v))
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int64:
		return n
	case int:
		return int64(n)
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i
		}
	}
	return 0
}

// ProbeProxy tests an account's resolved outbound proxy against a fixed HTTPS IP endpoint
// without sending any provider credentials.
func (m *Manager) ProbeProxy(ctx context.Context, acct auth.Account, targetURL string) (egressIP string, latencyMs int64, err error) {
	if strings.TrimSpace(targetURL) == "" {
		targetURL = "https://api.ipify.org?format=json"
	}
	effProxy := m.effectiveProxy(acct)
	hc, err := m.httpClientForProxy(effProxy)
	if err != nil {
		return "", 0, err
	}
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return "", 0, err
	}
	start := time.Now()
	resp, err := hc.Do(req)
	if err != nil {
		return "", 0, netproxy.SanitizeError(err, effProxy)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", 0, fmt.Errorf("proxy probe returned HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		IP string `json:"ip"`
	}
	ipStr := strings.TrimSpace(string(body))
	if json.Unmarshal(body, &parsed) == nil && parsed.IP != "" {
		ipStr = strings.TrimSpace(parsed.IP)
	}
	if net.ParseIP(ipStr) == nil {
		return "", 0, errors.New("proxy probe did not return a valid IP address")
	}
	return ipStr, time.Since(start).Milliseconds(), nil
}

// UploadAttachment uploads binary bytes (e.g. an image) to AIDP upload-attachment and returns an Attachment.
func (m *Manager) UploadAttachment(ctx context.Context, acct auth.Account, name, mimeType string, data []byte) (Attachment, error) {
	if acct.IsGateway() {
		return Attachment{}, &AttachmentRejectedError{Msg: "attachments are not supported on enterprise SSO (Gateway) accounts"}
	}
	if name == "" {
		name = "image.png"
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	sum := sha256.Sum256(data)
	shaHex := hex.EncodeToString(sum[:])

	q := url.Values{}
	q.Set("name", name)
	q.Set("contentType", mimeType)
	q.Set("contentLength", fmt.Sprintf("%d", len(data)))

	endpoint := fmt.Sprintf("%s/integration/quick-work/upload-attachment?%s", acct.TenantURL, q.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return Attachment{}, err
	}
	setQuickHeaders(req, acct, "application/octet-stream")
	effProxy := m.effectiveProxy(acct)
	hc, err := m.httpClientForProxy(effProxy)
	if err != nil {
		return Attachment{}, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return Attachment{}, netproxy.SanitizeError(err, effProxy)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Attachment{}, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return Attachment{}, &AuthError{Status: resp.StatusCode, Msg: string(raw)}
	}
	if resp.StatusCode == http.StatusBadRequest && bytes.Contains(raw, []byte("'contentType'")) {
		return Attachment{}, &AttachmentRejectedError{Msg: fmt.Sprintf("Quick does not accept %s attachments", mimeType)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Attachment{}, fmt.Errorf("upload-attachment failed (%d): %s", resp.StatusCode, truncate(string(raw), 300))
	}

	var parsed struct {
		AttachmentID string `json:"attachmentId"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.AttachmentID == "" {
		return Attachment{}, fmt.Errorf("upload-attachment returned no attachmentId: %s", truncate(string(raw), 200))
	}

	attType := "file"
	if strings.HasPrefix(strings.ToLower(mimeType), "image/") {
		attType = "image"
	}
	return Attachment{
		Type:          attType,
		Name:          name,
		Size:          len(data),
		MimeType:      mimeType,
		AttachmentID:  parsed.AttachmentID,
		ContentSha256: shaHex,
	}, nil
}

// UploadAndDeliverAttachment runs the official 3-step Amazon Quick cloud attachment flow:
// 1. POST /integration/quick-work/upload-attachment -> attachmentId
// 2. Poll GET /integration/quick-work/attachment-dlp-status?attachmentId= -> ALLOW
// 3. POST /integration/quick-work/qbs-event (invokeAgent files/upload/{threadID}) -> server path
// Without steps 2-3, Quick's cloud agent cannot read the uploaded attachment bytes.
func (m *Manager) UploadAndDeliverAttachment(ctx context.Context, acct auth.Account, threadID, name, mimeType string, data []byte) (Attachment, error) {
	att, err := m.UploadAttachment(ctx, acct, name, mimeType, data)
	if err != nil {
		return Attachment{}, err
	}
	if err := m.waitAttachmentDLP(ctx, acct, att.AttachmentID); err != nil {
		return Attachment{}, err
	}
	if strings.TrimSpace(threadID) != "" {
		serverPath, err := m.deliverAttachmentToSession(ctx, acct, threadID, att.AttachmentID)
		if err != nil {
			return Attachment{}, err
		}
		att.Path = serverPath
	}
	return att, nil
}

func (m *Manager) waitAttachmentDLP(ctx context.Context, acct auth.Account, attachmentID string) error {
	effProxy := m.effectiveProxy(acct)
	hc, err := m.httpClientForProxy(effProxy)
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("attachmentId", attachmentID)
	endpoint := fmt.Sprintf("%s/integration/quick-work/attachment-dlp-status?%s", acct.TenantURL, q.Encode())

	deadline := time.Now().Add(15 * time.Second)
	for attempt := 0; attempt < 30; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return err
		}
		setQuickHeaders(req, acct, "")
		resp, err := hc.Do(req)
		if err != nil {
			return netproxy.SanitizeError(err, effProxy)
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		resp.Body.Close()
		if rerr != nil {
			return rerr
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return &AuthError{Status: resp.StatusCode, Msg: string(raw)}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("attachment-dlp-status failed (%d): %s", resp.StatusCode, truncate(string(raw), 240))
		}
		var parsed map[string]any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return fmt.Errorf("attachment-dlp-status invalid JSON: %w", err)
		}
		status := strings.ToUpper(strField(parsed, "dlpJobStatus", "DlpJobStatus"))
		action := strings.ToUpper(strField(parsed, "policyAction", "PolicyAction"))
		switch status {
		case "COMPLETED", "SKIPPED", "NOT_APPLICABLE":
			if action == "" || action == "ALLOW" || action == "WARN" {
				return nil
			}
			policyMsg := strField(parsed, "dlpPolicyMessage", "policyMessage")
			if policyMsg == "" {
				policyMsg = "attachment blocked by AWS Quick DLP policy (" + action + ")"
			}
			return &AttachmentRejectedError{Msg: policyMsg}
		case "FAILED", "ERROR":
			return fmt.Errorf("attachment DLP scan failed (%s)", status)
		}
		if time.Now().After(deadline) {
			return errors.New("attachment DLP scan timed out")
		}
		delay := 300 * time.Millisecond
		if attempt >= 4 {
			delay = 500 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	return errors.New("attachment DLP scan did not complete")
}

func (m *Manager) deliverAttachmentToSession(ctx context.Context, acct auth.Account, threadID, attachmentID string) (string, error) {
	env := map[string]any{
		"eventType": "invokeAgent",
		"eventBody": map[string]any{
			"invokeAgent": map[string]any{
				"path": "files/upload/" + url.PathEscape(threadID),
				"queryParams": map[string]string{
					"_method":     "POST",
					"surfaceType": surfaceType,
					"appVersion":  clientversion.Version,
				},
				"body": map[string]any{
					"attachmentId": attachmentID,
				},
				"outpostId":        stableOutpostID(acct),
				"workingSessionId": NewUUID(),
			},
		},
	}
	rawBody, err := json.Marshal(env)
	if err != nil {
		return "", err
	}
	effProxy := m.effectiveProxy(acct)
	hc, err := m.httpClientForProxy(effProxy)
	if err != nil {
		return "", err
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, acct.TenantURL+"/integration/quick-work/qbs-event", bytes.NewReader(rawBody))
		if err != nil {
			return "", err
		}
		setQuickHeaders(req, acct, "application/json")
		resp, err := hc.Do(req)
		if err != nil {
			lastErr = netproxy.SanitizeError(err, effProxy)
			continue
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if rerr != nil {
			lastErr = rerr
			continue
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return "", &AuthError{Status: resp.StatusCode, Msg: string(body)}
		}
		if resp.StatusCode >= 500 && attempt == 0 {
			lastErr = fmt.Errorf("files/upload failed (%d): %s", resp.StatusCode, truncate(string(body), 240))
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", fmt.Errorf("files/upload failed (%d): %s", resp.StatusCode, truncate(string(body), 240))
		}
		serverPath, perr := parseDeliveredAttachmentPath(body)
		if perr != nil {
			return "", perr
		}
		return serverPath, nil
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", errors.New("files/upload delivery failed")
}

func parseDeliveredAttachmentPath(raw []byte) (string, error) {
	var outer map[string]any
	if err := json.Unmarshal(raw, &outer); err != nil {
		return "", fmt.Errorf("files/upload invalid JSON: %w", err)
	}
	if em := strField(outer, "errorMessage"); em != "" {
		return "", fmt.Errorf("files/upload rejected: %s", em)
	}
	var inner any = outer
	if er, ok := outer["eventResponse"].(map[string]any); ok {
		if iar, ok := er["invokeAgentResponse"]; ok && iar != nil {
			inner = iar
		}
	}
	if s, ok := inner.(string); ok {
		var m2 map[string]any
		if err := json.Unmarshal([]byte(s), &m2); err == nil {
			inner = m2
		}
	}
	if m2, ok := inner.(map[string]any); ok {
		if m2["type"] == "api_response" {
			if st := toInt(m2["status"]); st >= 400 {
				return "", fmt.Errorf("files/upload api_response error (%d): %s", st, truncate(strField(m2, "body", "error", "message"), 240))
			}
			if bs, ok := m2["body"].(string); ok {
				var m3 map[string]any
				if err := json.Unmarshal([]byte(bs), &m3); err == nil {
					m2 = m3
				}
			}
		}
		if p := strField(m2, "path"); p != "" {
			return p, nil
		}
		if files, ok := m2["files"].([]any); ok && len(files) > 0 {
			if f0, ok := files[0].(map[string]any); ok {
				if p := strField(f0, "path"); p != "" {
					return p, nil
				}
			}
		}
		if errStr := strField(m2, "error", "message"); errStr != "" {
			return "", fmt.Errorf("files/upload error: %s", errStr)
		}
	}
	return "", fmt.Errorf("files/upload did not return a path: %s", truncate(string(raw), 240))
}

// NewUUID generates a random RFC 4122 v4 UUID string.
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

// parseConnectedUserProfile extracts identity metadata from Quick's WS `connected` payload.user.
func parseConnectedUserProfile(rawPayload json.RawMessage) (email, displayName, awsAccountID, externalID string) {
	if len(rawPayload) == 0 {
		return "", "", "", ""
	}
	var p struct {
		User *struct {
			Sub          string `json:"sub"`
			Email        string `json:"email"`
			Name         string `json:"name"`
			FirstName    string `json:"first_name"`
			LastName     string `json:"last_name"`
			AWSAccountID string `json:"aws_account_id"`
			ExternalID   string `json:"external_id"`
		} `json:"user"`
	}
	if err := json.Unmarshal(rawPayload, &p); err != nil || p.User == nil {
		return "", "", "", ""
	}
	email = strings.TrimSpace(p.User.Email)
	displayName = strings.TrimSpace(p.User.Name)
	if displayName == "" {
		displayName = strings.TrimSpace(strings.TrimSpace(p.User.FirstName) + " " + strings.TrimSpace(p.User.LastName))
	}
	awsAccountID = strings.TrimSpace(p.User.AWSAccountID)
	externalID = strings.TrimSpace(p.User.ExternalID)
	if externalID == "" {
		externalID = strings.TrimSpace(p.User.Sub)
	}
	return email, displayName, awsAccountID, externalID
}

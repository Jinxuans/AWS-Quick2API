package quick

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"quick2api/internal/clientversion"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
	"quick2api/internal/netproxy"
	"quick2api/internal/prompts"
)

const (
	// channelName mirrors the official desktop client, as the version does
	// (internal/clientversion): Quick's cloud gateway gates parts of the
	// agent protocol on them.
	channelName = "prod"

	// stagingTurnTimeout bounds the "OK" acknowledgement of one staged part.
	stagingTurnTimeout = 180 * time.Second
	// defaultTurnLimit bounds a turn whose context has no deadline; the HTTP
	// layer always sets one from its request timeout.
	defaultTurnLimit = 10 * time.Minute
	// turnDeadlineMargin is how long before the request's deadline a turn
	// gives up, so the failure is sent while the client still listens.
	turnDeadlineMargin = 2 * time.Second

	// wsReadLimit admits one maximal event-stream message plus slack for a
	// WebSocket message that also carries the start of the next frame.
	wsReadLimit = maxEventStreamMessageSize + 64*1024

	// defaultHeartbeat keeps idle conversations alive through proxies and load
	// balancers that drop silent connections (commonly after 60 s).
	defaultHeartbeat = 25 * time.Second

	// Socket buffers only bound syscall batching; ReadLimit caps message size.
	// Write buffers come from a shared pool, so idle sockets hold none.
	wsReadBufferSize  = 16 * 1024
	wsWriteBufferSize = 64 * 1024
)

var wsWriteBufferPool = &sync.Pool{}

// DefaultUserLocale is the user_locale reported to Quick when none is set.
const DefaultUserLocale = "en-US"

// DefaultUserTimezone is the user_timezone reported to Quick when none is set.
const DefaultUserTimezone = "UTC"

// InvalidRequestError marks a caller-caused problem that must surface as 400,
// not as an upstream failure.
type InvalidRequestError struct {
	Msg string
}

func (e *InvalidRequestError) Error() string { return e.Msg }

func invalidRequest(message string) error {
	return &InvalidRequestError{Msg: message}
}

// ToolUse is one structured tool call returned to the API client.
type ToolUse struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// TurnRequest is one conversation turn plus everything needed to replay its
// history when no live cloud session exists.
type TurnRequest struct {
	// RequestID is the gateway's request ID; runtime log lines name it.
	RequestID string
	// Customer names the inference key the request came with (a hash, ""
	// for the console's playground). A request only shows that another
	// conversation of the same customer went on (retireOrphans); it never
	// enters a session key.
	Customer string

	// Conversation state.
	AgentMode      string
	ThinkingEffort string
	// UserLocale is the user_locale Quick receives, its fallback reply
	// language when no user-written message decides it.
	UserLocale string
	// UserTimezone is the IANA zone Quick receives as user_timezone; the
	// model reads the user's local date and time from it.
	UserTimezone string
	System       string
	Messages     []chat.Message
	Tools        []chat.Tool
	Images       []chat.Image

	// Directive is appended to this turn only; it never enters the key.
	Directive string
	// ClaudeIdentity adds the identity instruction (prompts.ClaudeIdentity) to this
	// turn's prompt only; it never enters the key.
	ClaudeIdentity bool
	// RedactIdentity replaces the serving account's identity in everything
	// the turn sends the client (redact.go).
	RedactIdentity bool
	// RetryRefusal lets a turn with client tools fail retryably, instead of
	// passing it on, a short reply that only says the tools are unavailable
	// (refusal.go). The gateway sets it while it can still retry the
	// request, so the last attempt's reply passes on as it is.
	RetryRefusal bool
	// Recap marks a request for a summary of the conversation so far, which
	// Quick's own recap answers without touching the session (recap.go).
	Recap bool
	// NoParallelTools ends a reply at its first client tool call even when
	// the step announced more (toolstep.go): the client asked for one call
	// per reply, and the step's other calls come with the next requests.
	NoParallelTools bool
	// NoSticky keeps a turn from claiming the conversation-prefix sticky
	// binding (stick.go), used by the soft scheduler's simple one-shot drain
	// requests so a later continuation does not stick to a low-balance
	// account (docs/internal/gateway-ban-hardening-plan.md task 3).
	NoSticky bool

	// Staging inputs, derived by Turn for oversized frames.
	ThreadID               string
	Text                   string
	CustomPrompt           string
	CompactCustomPrompt    string
	ToolInlineCustomPrompt string
	StageableSystemBody    string
	StageableCustomBody    string
	Attachments            []Attachment
}

type inbound struct {
	kind    string
	payload map[string]any
	// messageID is the frame's top-level message_id: Quick sends it beside
	// the payload, not inside it.
	messageID string
	// raw keeps a permission_request's payload fields as Quick serialized
	// them; the approval echoes the request body byte-for-byte in order.
	raw map[string]json.RawMessage
	// err classifies an "error" event; set by readLoop for every one.
	err *UpstreamError
}

// failure is the error an "error" event carries.
func (e inbound) failure() error {
	if e.err != nil {
		return e.err
	}
	return &UpstreamError{Kind: "error", Code: "upstream_error", Msg: errorMessage(e.payload)}
}

type conversation struct {
	mgr  *Manager
	acct auth.Account
	// actor is the account's QuickSight user ARN, as user-info reported it.
	actor   string
	thread  string
	outpost string
	// deviceName is the display name of the virtual device, which names the
	// tools the model sees after the session the conversation started on.
	deviceName string
	working    string
	ws         *websocket.Conn
	registry   *toolRegistry

	writeMu sync.Mutex
	turnMu  sync.Mutex

	pending    []string
	textPrefix string
	// step counts the client tool calls of the model's current step, which
	// can outlast a reply (toolstep.go); clientNames caches the names the
	// model sees for clientNamesOf's tools. All three belong to runTurn.
	step          toolStep
	clientNames   map[string]bool
	clientNamesOf *toolRegistry
	// registered is read by close() from any goroutine.
	registered atomic.Bool
	// deviceCreated is set once the Quick connection came up: Quick creates
	// a device record for this conversation's outpost even when the client
	// sent no tools and putOutpost was never called, so shutdown removes it
	// too.
	deviceCreated atomic.Bool
	// registeredTools fingerprints the capability last accepted by putOutpost.
	registeredTools string
	current         string
	// importedResults marks a fresh session whose history already ended with
	// tool results; the next turn only asks Quick to continue.
	importedResults bool
	// splitTail is the text the next turn sends when its user message was
	// split, the parts before it imported as history (splitTurnText).
	splitTail string
	// stickKey is the account-free key of the history this conversation
	// currently represents; close() reports its reason there.
	stickKey atomic.Value // string
	// req is the request this conversation serves or last served.
	req atomic.Value // string
	// slot is the account connection this socket holds until readLoop ends.
	slot *slotToken
	// userMsgs counts the user messages the cloud session holds: imported
	// history plus every user_message frame sent, staging parts included. A
	// reattach checks Quick's message_count against it.
	userMsgs int
	// origin is how the session started: "new", "import" or "reattach";
	// turns counts the turns it completed.
	origin string
	turns  int
	// preloadPending watches the first turn until Quick confirms the client
	// tools' skill; a model reply that starts first fails the turn (tools.go).
	preloadPending bool

	// Branching (branch.go). thread is the session the next turn goes to;
	// root is the session the conversation started on once a branch
	// replaced it. Quick deletes a session's branches with it, and the
	// virtual device keeps the root's name. branches lists every branch
	// setThread moved the conversation to, the current one last: a
	// permission request naming any of them is this conversation's
	// (foreignRequest). threadMu guards thread, root and branches for
	// readers off the turn goroutine.
	root     string
	branches []string
	threadMu sync.Mutex
	// chain is the chat.Chain key of the history the cloud session holds
	// and chainLen its message count; -1 when the gateway does not know it.
	chain    string
	chainLen int
	// edit is the fork point the next turn edits instead of appending a user
	// message; branchPending holds from sending that edit until Quick names
	// the branch it made.
	edit          *forkPoint
	branchPending bool
	// lastUserID is the message_id of the user message sent last.
	lastUserID string
	// branchOnly marks a session whose history matches no client history
	// (its reply was stopped): it stays pooled only for its fork points.
	branchOnly bool
	// forkKeys and settling are guarded by the manager's forksMu.
	forkKeys []string
	settling chan struct{}
	// usage sums the usage Quick reported for the turn in flight: its
	// staged parts' model calls and its own (usageTotal).
	usage usageTotal

	// Diagnostics, owned by the goroutine running a turn: when the current
	// turn started, its inbound frames, the permission requests it denied
	// (bounded by maxPermissionDenials), and the last permission answered on
	// this socket, possibly in an earlier turn.
	turnStarted          time.Time
	trail                []trailEntry
	denied               int
	permissions          int
	lastPermission       time.Time
	lastPermissionAction string

	batches chan []inbound
	// done closes when readLoop exits; stop closes when close() runs.
	done      chan struct{}
	stop      chan struct{}
	closeOnce sync.Once
	// closed marks the socket unusable, either closed here or ended upstream.
	closed atomic.Bool
	// lastRead is when the socket last delivered anything, a pong included
	// (unix nanoseconds); pingLoop gives up on a socket silent too long.
	lastRead atomic.Int64
	// noiseDropped counts status-only batches readLoop dropped while no
	// reader drained the queue.
	noiseDropped atomic.Int64
	// spareAge is how long the socket waited as a spare before a conversation
	// took it; 0 for a socket dialed for its own conversation.
	spareAge time.Duration
}

// dialOptions qualify a conversation dial.
type dialOptions struct {
	// resume reattaches the socket to this dormant session's thread and
	// virtual device instead of new ones.
	resume *dormantSession
	// noEvict fails on a full account instead of retiring an idle session.
	noEvict bool
	// onSlot runs under the slot lock as the dial takes its connection slot
	// (see reserveSlot): a spare counts as the account's free connection from
	// that instant on.
	onSlot func()
}

// dial opens a conversation socket. When Quick refuses it for an account that
// the gateway counted as having a free connection, the account's cap drops to
// the sockets the gateway holds and the dial runs once more, retiring an idle
// session for the slot.
func (m *Manager) dial(ctx context.Context, acct auth.Account, req TurnRequest, opts dialOptions) (*conversation, error) {
	conv, err := m.dialConversation(ctx, acct, req, opts)
	if err == nil || opts.noEvict || !IsConnectionLimit(err) {
		return conv, err
	}
	return m.dialConversation(ctx, acct, req, opts)
}

// dialConversation opens a dedicated WebSocket for one conversation. A
// per-conversation socket is what lets Quick route structured tool_call and
// permission_request frames back to this client.
func (m *Manager) dialConversation(ctx context.Context, acct auth.Account, req TurnRequest, opts dialOptions) (*conversation, error) {
	tenant, err := url.Parse(acct.TenantURL)
	if err != nil || tenant.Host == "" {
		return nil, fmt.Errorf("invalid tenant_url for %s", acct.ID)
	}
	registry, err := newToolRegistry(req.Tools)
	if err != nil {
		return nil, err
	}
	outpost := NewUUID()
	thread := NewUUID()
	working := NewUUID()
	device := outpostName(thread)
	if resume := opts.resume; resume != nil {
		outpost, thread, working, device = resume.outpost, resume.thread, resume.working, resume.device
	}

	scheme := "wss"
	if tenant.Scheme == "http" {
		// Local stand-ins and tests use plain HTTP.
		scheme = "ws"
	}
	gateway := acct.IsGateway()
	endpoint := url.URL{
		Scheme: scheme,
		Host:   tenant.Host,
		Path:   "/streaming/quickwork-chat-bidirectional-stream",
	}
	query := url.Values{}
	if gateway {
		endpoint.Path = gatewayWSPath
		query.Set("replayContext", newReplayContext())
		if host, path := m.gatewayWSHost(ctx, acct); host != "" {
			endpoint.Host = host
			if path != "" {
				endpoint.Path = path
			}
		}
	} else {
		query.Set("surfaceType", surfaceType)
		query.Set("token", acct.AccessToken)
		query.Set("outpostId", outpost)
		query.Set("workingSessionId", working)
		query.Set("replayContext", newReplayContext())
		query.Set("channel", channelName)
	}
	endpoint.RawQuery = query.Encode()

	dialer := websocket.Dialer{
		HandshakeTimeout: 25 * time.Second,
		ReadBufferSize:   wsReadBufferSize,
		WriteBufferSize:  wsWriteBufferSize,
		WriteBufferPool:  wsWriteBufferPool,
	}
	effectiveProxy := m.effectiveProxy(acct)
	if err := netproxy.ConfigureWebSocketDialer(&dialer, effectiveProxy); err != nil {
		return nil, err
	}
	headers := http.Header{}
	setQuickWSHeaders(headers, acct, outpost, working)
	if gateway {
		headers.Set("Origin", "file://")
	}
	// The connection comes before any REST call: on a full account the dial
	// fails at once, without a user-info round trip.
	slot, err := m.reserveSlot(ctx, acct.ID, req.RequestID, !opts.noEvict, opts.onSlot)
	if err != nil {
		return nil, err
	}
	actor, err := m.actorOf(ctx, acct)
	if err != nil {
		slot.release()
		return nil, err
	}
	ws, resp, err := dialer.DialContext(ctx, endpoint.String(), headers)
	if err != nil {
		slot.release()
		sanitized := netproxy.SanitizeError(err, effectiveProxy)
		if resp != nil {
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			return nil, httpFailure(resp.StatusCode, "Quick cloud rejected the connection: "+sanitized.Error())
		}
		return nil, networkFailure(fmt.Errorf("ws dial failed: %w", sanitized))
	}
	ws.SetReadLimit(wsReadLimit)

	conv := &conversation{
		mgr:        m,
		acct:       acct,
		actor:      actor,
		thread:     thread,
		outpost:    outpost,
		deviceName: device,
		working:    working,
		ws:         ws,
		registry:   registry,
		slot:       slot,
		batches:    make(chan []inbound, 32),
		done:       make(chan struct{}),
		stop:       make(chan struct{}),
		chainLen:   -1,
	}
	conv.req.Store(req.RequestID)
	m.liveConvs.Add(1)
	if opts.resume != nil {
		// The dormant record is gone from the table; until the socket
		// closes, the state file lists the session through this socket.
		m.trackLive(conv)
	}
	conv.lastRead.Store(time.Now().UnixNano())
	ws.SetPongHandler(func(string) error {
		conv.lastRead.Store(time.Now().UnixNano())
		return nil
	})
	go conv.readLoop()
	go conv.pingLoop(m.heartbeat)
	// Nothing is attached to the thread yet, and a reattach dial must keep the
	// dormant session: setup failures close without deleting.
	if gateway {
		if err := conv.write(map[string]any{
			"type":       "session_connect",
			"session_id": outpost,
		}); err != nil {
			conv.closeKeep("session_connect_send_failed")
			return nil, err
		}
	} else {
		connectPayload := map[string]any{
			"actor_id":    actor,
			"surfaceType": surfaceType,
			"outpostId":   outpost,
			"appVersion":  clientversion.Version,
		}
		addDesktopCapabilities(connectPayload)
		if err := conv.write(map[string]any{
			"type":    "session_connect",
			"payload": connectPayload,
		}); err != nil {
			conv.closeKeep("session_connect_send_failed")
			return nil, err
		}
	}
	if err := conv.write(map[string]any{
		"type":    "federate_status",
		"payload": map[string]any{},
	}); err != nil {
		conv.closeKeep("federate_status_send_failed")
		return nil, err
	}
	if err := conv.waitConnected(ctx); err != nil {
		if IsConnectionLimit(err) {
			m.lowerCap(acct.ID, slot)
		}
		conv.closeKeep("handshake_failed")
		return nil, err
	}
	// The connected conversation now has a device record in Quick even when
	// this client has no tools to register.
	conv.deviceCreated.Store(true)
	if err := conv.register(ctx); err != nil {
		conv.closeKeep("register_failed")
		return nil, err
	}
	return conv, nil
}

// accountActor is an account's user ARN as user-info answered it for token.
type accountActor struct{ token, arn string }

// actorOf is the account's user ARN. user-info answers the same for every
// conversation, so it is asked once per access token: a refreshed token asks
// again, and InvalidateConn forgets the answer after an auth error.
func (m *Manager) actorOf(ctx context.Context, acct auth.Account) (string, error) {
	m.actorMu.Lock()
	known, ok := m.actors[acct.ID]
	m.actorMu.Unlock()
	if ok && known.token == acct.AccessToken {
		return known.arn, nil
	}
	arn, err := m.fetchActor(ctx, acct)
	if err != nil {
		return "", err
	}
	m.actorMu.Lock()
	m.actors[acct.ID] = accountActor{token: acct.AccessToken, arn: arn}
	m.actorMu.Unlock()
	return arn, nil
}

// forgetActor drops the account's user ARN, so the next dial asks again.
func (m *Manager) forgetActor(accountID string) {
	m.actorMu.Lock()
	delete(m.actors, accountID)
	m.actorMu.Unlock()
}

func (m *Manager) fetchActor(ctx context.Context, acct auth.Account) (string, error) {
	if acct.IsGateway() {
		return m.fetchGatewayActor(ctx, acct)
	}
	client, err := m.httpClientForProxy(m.effectiveProxy(acct))
	if err != nil {
		return "", err
	}
	endpoint := strings.TrimRight(acct.TenantURL, "/") + "/integration/quick-work/user-info"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader("{}"))
	if err != nil {
		return "", err
	}
	setQuickHeaders(request, acct, "application/json")
	response, err := client.Do(request)
	if err != nil {
		return "", networkFailure(netproxy.SanitizeError(err, m.effectiveProxy(acct)))
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", httpFailure(response.StatusCode, "user-info failed")
	}
	var identity struct {
		UserARN string `json:"userArn"`
	}
	if err := decodeResponse(ctx, response.Body, m.effectiveProxy(acct), "user-info", &identity); err != nil {
		return "", err
	}
	if strings.TrimSpace(identity.UserARN) == "" {
		return "", errors.New("Quick cloud sign-in has no actor")
	}
	return identity.UserARN, nil
}

func (c *conversation) waitConnected(ctx context.Context) error {
	deadline := time.After(25 * time.Second)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.done:
			return connectionLost("Quick cloud connection closed during startup")
		case <-deadline:
			return &UpstreamError{Kind: "error", Code: "connect_timeout", Msg: "Quick cloud session startup timed out", Retryable: true}
		case batch, ok := <-c.batches:
			if !ok {
				return connectionLost("Quick cloud connection closed during startup")
			}
			for _, event := range batch {
				switch event.kind {
				case "connected", "session_established":
					return nil
				case "error":
					return event.failure()
				}
			}
		}
	}
}

// readLoop has no read deadline: liveness comes from heartbeat write failures,
// the per-turn idle watchdog and the pool's idle TTL, so a quiet upstream never
// kills a pooled conversation.
func (c *conversation) readLoop() {
	defer func() {
		// Without close(), the socket ended under us: Quick dropped it.
		lost := !isClosed(c.stop)
		c.closed.Store(true)
		// done first: a turn woken by the closed batches closes the
		// conversation, and must see the socket gone so that the session's
		// delete is queued for another socket instead of written into this
		// one, where it is lost.
		close(c.done)
		close(c.batches)
		if c.mgr != nil {
			c.mgr.liveConvs.Add(-1)
		}
		c.slot.release()
		if lost && c.mgr != nil {
			c.mgr.socketLost(c, "socket_lost")
		}
	}()
	var decoder EventStreamDecoder
	var chunks chunkAssembler
	for {
		messageType, data, err := c.ws.ReadMessage()
		if err != nil {
			if !c.closed.Load() && c.mgr.debug.Load() {
				log.Printf("[quick-ws] conversation read error %s: %v", c.logTag(), err)
			}
			return
		}
		c.lastRead.Store(time.Now().UnixNano())
		if messageType != websocket.BinaryMessage || len(data) == 0 {
			continue
		}
		msgs, decodeErr := decoder.Feed(data)
		batch := make([]inbound, 0, 4)
		for _, raw := range msgs {
			var frame *DecodedAIDPFrame
			if c.acct.IsGateway() {
				frame = DecodeGatewayEvent(raw)
			} else {
				frame = DecodeAIDPEvent(raw)
			}
			if frame == nil {
				continue
			}
			if frame.IsError {
				batch = append(batch, inbound{kind: "error", err: exceptionError(frame)})
				continue
			}
			envelope, ok := c.decodeFrame(&chunks, frame)
			if !ok {
				continue
			}
			switch envelope.Type {
			case "approval_requested":
				c.denyApproval(envelope.Payload)
				continue
			case "error", "exception":
				failure, ignore := classifyErrorFrame(frame.RawJSON, envelope.Payload)
				if ignore {
					if c.mgr.debug.Load() {
						log.Printf("[quick-ws] ignoring background error %s: %s", c.logTag(), truncate(string(frame.RawJSON), 240))
					}
					continue
				}
				log.Printf("[quick-ws] upstream error %s code=%s retryable=%v failed_frame=%s: %s",
					c.logTag(), failure.Code, failure.Retryable, failure.FailedFrame, truncate(failure.Msg, 240))
				batch = append(batch, inbound{kind: "error", err: failure})
				continue
			}
			event := inbound{kind: envelope.Type, payload: envelope.Payload, messageID: envelope.MessageID}
			if envelope.Type == "permission_request" {
				var rawEnvelope struct {
					Payload map[string]json.RawMessage `json:"payload"`
				}
				if json.Unmarshal(frame.RawJSON, &rawEnvelope) == nil {
					event.raw = rawEnvelope.Payload
				}
			}
			batch = append(batch, event)
		}
		// An idle pooled conversation has no reader, and Quick keeps sending
		// status frames on it (a keepalive every ~10 s, run and task lists,
		// titles). Once the queue is half full, such a batch is dropped:
		// blocking on it instead stops the socket from being read, so no pong
		// arrives, and the heartbeat closes the session as pong_timeout long
		// before its idle TTL, costing the next turn a history import. A batch
		// holding any other frame is never dropped, as losing one would
		// truncate a reply.
		if len(batch) > 0 && len(c.batches) >= cap(c.batches)/2 && allIdleNoise(batch) {
			c.noiseDropped.Add(1)
			batch = nil
		}
		if len(batch) > 0 {
			// Block instead of dropping: losing a batch silently truncates the
			// reply. A stalled turn is bounded by its own deadlines, and an idle
			// pooled conversation by the session TTL; both end in close().
			select {
			case c.batches <- batch:
			case <-c.stop:
				return
			}
		}
		if decodeErr != nil {
			// The stream cannot resync past a corrupt frame; end it as a lost
			// socket so the turn fails over instead of waiting on a dead stream.
			log.Printf("[quick-ws] conversation stream corrupt %s: %v", c.logTag(), decodeErr)
			_ = c.ws.Close()
			return
		}
	}
}

// frameEnvelope is the outer shape of a downstream Quick frame.
type frameEnvelope struct {
	Type    string         `json:"type"`
	Payload map[string]any `json:"payload"`
	// MessageID is the frame's top-level message_id.
	MessageID string `json:"message_id"`
}

// decodeFrame reads a downstream frame's envelope. A frame Quick split into
// _chunked_frame parts is reassembled first (chunks.go) and frame then holds
// the whole frame's JSON, so it is handled exactly like a frame sent whole.
// ok is false for a part of a frame still incomplete, and for a frame that
// is not JSON.
func (c *conversation) decodeFrame(chunks *chunkAssembler, frame *DecodedAIDPFrame) (envelope frameEnvelope, ok bool) {
	if json.Unmarshal(frame.RawJSON, &envelope) != nil {
		return envelope, false
	}
	if envelope.Type != chunkedFrameType {
		return envelope, true
	}
	whole, dropped := chunks.add(frame.RawJSON)
	for _, reason := range dropped {
		log.Printf("[quick-ws] dropped a chunked frame %s %s", c.logTag(), reason)
	}
	if whole == nil {
		return envelope, false
	}
	frame.RawJSON = whole
	return c.decodeFrame(chunks, frame)
}

// denyApproval denies an approval Quick asks for one of its own workspace
// tools, which are never ours, so a headless turn cannot stall on an
// approval nobody sees. Another conversation's approval is left to it.
func (c *conversation) denyApproval(payload map[string]any) {
	id, _ := payload["approval_id"].(string)
	if id == "" {
		return
	}
	if c.foreignRequest(payload) {
		if c.mgr.debug.Load() {
			log.Printf("[quick-ws] ignoring another conversation's approval_requested %s: %s", c.logTag(), requestOrigin(payload))
		}
		return
	}
	body := map[string]any{"approval_id": id, "decision": "deny"}
	if thread, _ := payload["thread_id"].(string); thread != "" {
		body["session_id"] = thread
	}
	_ = c.write(map[string]any{"type": "approval_decision", "payload": body})
}

// Quick sends permission_request and approval_requested frames to every
// socket of the account, the sockets of its other conversations included.
// These fields name the session and the device that asked.
var (
	requestSessionFields = []string{
		"conversation_id", "conversationId", "kernel_thread_id", "kernelThreadId",
		"root_session_id", "rootSessionId", "session_id", "sessionId", "thread_id", "threadId",
	}
	requestDeviceFields = []string{"invoking_outpost_id", "invokingOutpostId"}
)

// foreignRequest reports a permission or approval request that is another
// conversation's: one naming a session of its own, or, when it names no
// session at all, a device of its own. A request naming neither is taken as
// this conversation's.
//
// A session field decides ownership by itself: a request that names another
// conversation is that conversation's whatever device it names, and answering
// it here would approve a tool run for a customer who is not watching.
func (c *conversation) foreignRequest(payload map[string]any) bool {
	sessionNamed := false
	for _, field := range requestSessionFields {
		if id, _ := payload[field].(string); id != "" {
			if c.ownsThread(id) {
				return false
			}
			sessionNamed = true
		}
	}
	if sessionNamed {
		return true
	}
	deviceNamed := false
	for _, field := range requestDeviceFields {
		if id, _ := payload[field].(string); id != "" {
			if id == c.outpost {
				return false
			}
			deviceNamed = true
		}
	}
	return deviceNamed
}

// requestOrigin names the session and device a request came from, for log
// lines.
func requestOrigin(payload map[string]any) string {
	return "session=" + stringField(payload, requestSessionFields...) +
		" device=" + stringField(payload, requestDeviceFields...)
}

// maxPermissionDenials is how many permission requests one turn denies
// before it fails: a model that keeps asking for tools it was not given
// would never finish. kuk-888/aws-quick2api caps a turn's interactive
// approvals at the same number.
const maxPermissionDenials = 8

// permission handles a permission_request in whichever loop reads the
// conversation's frames and returns the diagnostic describing it. Another
// conversation's request is left unanswered for that conversation; one for
// a tool this conversation registered is approved; anything else is denied
// and the turn goes on, until its denials pass maxPermissionDenials and the
// returned error ends it.
func (c *conversation) permission(event inbound) (*Diagnostic, error) {
	if c.foreignRequest(event.payload) {
		if c.mgr.debug.Load() {
			log.Printf("[quick-ws] ignoring another conversation's permission_request %s: %s action=%s",
				c.logTag(), requestOrigin(event.payload), stringField(event.payload, "action_id", "actionId"))
		}
		return c.permissionDiag(event.payload, "ignored", nil), nil
	}
	approved, err := c.answerPermission(event)
	if approved {
		return c.permissionDiag(event.payload, "tool_approval", err), nil
	}
	c.denied++
	diag := c.permissionDiag(event.payload, "permission_denied", err)
	if c.denied > maxPermissionDenials {
		return diag, fmt.Errorf("Quick cloud requested more than %d permissions outside this API session's tools in one turn", maxPermissionDenials)
	}
	return diag, nil
}

// answerPermission approves a request for one of the tools this
// conversation registered and denies any other.
//
// The reply mirrors the desktop app's (renderer ApprovalStore, 1.2.4660):
// Quick sends the request in snake_case and expects its request body, hash,
// conversation and tool-use id back in camelCase. Without them it cannot
// match the decision to the pending call and fails the run with
// PermissionWriteFailure.
func (c *conversation) answerPermission(event inbound) (approved bool, err error) {
	payload := event.payload
	connector := stringField(payload, "connector_id", "connectorId")
	action := stringField(payload, "action_id", "actionId")
	ours := connector == connectorName && c.registry != nil && c.registry.hasAlias(action)
	scope := ""
	if ours {
		scope = "ALLOW_ONCE"
	}
	response := map[string]any{
		"type":        "permission_denied",
		"connectorId": connector,
		"actionId":    action,
		"sessionId":   c.thread,
	}
	if ours {
		response["type"] = "tool_approval"
		response["scope"] = scope
	}
	if params := permissionParams(event.raw, scope); params != "" {
		response["params"] = params
	}
	for _, field := range []struct {
		reply string
		names []string
	}{
		{"paramsHash", []string{"params_hash", "paramsHash"}},
		{"agentId", []string{"agent_id", "agentId"}},
		{"conversationId", []string{"conversation_id", "conversationId"}},
		{"toolUseId", []string{"call_tool_use_id", "callToolUseId"}},
	} {
		if value := stringField(payload, field.names...); value != "" {
			response[field.reply] = value
		}
	}
	c.notePermission(action)
	return ours, c.write(response)
}

// maxInlinePermissionParams is the size up to which the desktop app returns
// a one-time approval's request body exactly as Quick sent it; anything
// larger, and every denial, goes back re-serialized.
const maxInlinePermissionParams = 60000

// permissionParams is the request body a permission reply echoes, as JSON
// text: request_body_json verbatim when Quick sent the body as text, else
// request_body serialized compactly in Quick's own key order.
func permissionParams(raw map[string]json.RawMessage, scope string) string {
	text := ""
	for _, key := range []string{"request_body_json", "requestBodyJson"} {
		var body string
		if json.Unmarshal(raw[key], &body) == nil && isJSONObject(body) {
			text = body
			break
		}
	}
	if text == "" {
		for _, key := range []string{"request_body", "requestBody"} {
			value := raw[key]
			if len(value) == 0 || string(value) == "null" {
				continue
			}
			var compact bytes.Buffer
			if json.Compact(&compact, value) == nil {
				text = compact.String()
				break
			}
		}
	}
	if text == "" || (scope == "ALLOW_ONCE" && len(text) <= maxInlinePermissionParams) {
		return text
	}
	if !isJSONObject(text) {
		return text
	}
	var compact bytes.Buffer
	if json.Compact(&compact, []byte(text)) != nil {
		return text
	}
	return compact.String()
}

func isJSONObject(text string) bool {
	var object map[string]json.RawMessage
	return json.Unmarshal([]byte(text), &object) == nil && object != nil
}

func (c *conversation) write(frame map[string]any) error {
	var payload []byte
	var err error
	if c.acct.IsGateway() {
		payload, err = EncodeGatewayFrame(frame)
	} else {
		payload, err = EncodeAIDPFrame(frame)
	}
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(20 * time.Second))
	if err := c.ws.WriteMessage(websocket.BinaryMessage, payload); err != nil {
		return connectionLost("Quick cloud connection lost: " + err.Error())
	}
	return nil
}

// pingLoop sends WebSocket and application pings until the conversation ends.
// A write that fails ends a dead socket; a socket that still takes writes but
// has delivered nothing (no pong, no keepalive) for two intervals is half
// open, as when a NAT or proxy dropped it silently, and ends the same way.
func (c *conversation) pingLoop(interval time.Duration) {
	if interval <= 0 {
		return
	}
	silentLimit := 2*interval + time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-c.done:
			return
		case <-ticker.C:
			reason := ""
			if time.Since(time.Unix(0, c.lastRead.Load())) > silentLimit {
				reason = "pong_timeout"
			} else if err := c.ping(); err != nil {
				reason = "ping_failed"
			}
			if reason != "" {
				if c.mgr == nil || !c.mgr.socketLost(c, reason) {
					c.close(reason)
				}
				return
			}
		}
	}
}

func (c *conversation) ping() error {
	c.writeMu.Lock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
	err := c.ws.WriteMessage(websocket.PingMessage, nil)
	c.writeMu.Unlock()
	if err != nil {
		return err
	}
	return c.write(map[string]any{
		"type":    "ping",
		"payload": map[string]any{"timestamp": time.Now().UnixMilli()},
	})
}

// stopGeneration asks Quick to stop the reply in flight so an abandoned turn
// does not keep generating against the account's quota.
func (c *conversation) stopGeneration() {
	payload := map[string]any{"thread_id": c.thread}
	if c.current != "" {
		payload["message_id"] = c.current
	}
	_ = c.write(map[string]any{"type": "stop_generation", "payload": payload})
}

// close ends the conversation once and deletes its cloud session. See
// shutdown.
func (c *conversation) close(reason string) { c.shutdown(reason, true) }

// closeKeep ends the conversation once but leaves its cloud session in place
// for a later reattach.
func (c *conversation) closeKeep(reason string) { c.shutdown(reason, false) }

// closeGrace is how long a closing socket waits for Quick to answer the close
// frame before the TCP connection drops.
const closeGrace = time.Second

// shutdown deletes the cloud session (when asked and configured), sends a
// WebSocket close frame and removes the temporary device. Quick frees the
// account's connection slot promptly only after a close handshake. The TCP
// close and device removal run in the background so callers holding pool
// locks never wait on them. A delete that cannot go out on this socket is
// queued for another one.
func (c *conversation) shutdown(reason string, deleteSession bool) {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		close(c.stop)
		c.slot.markClosing()
		if c.mgr != nil {
			c.mgr.untrackLive(c)
		}
		if deleteSession && c.mgr != nil {
			// Deleting the root deletes every branch of it too.
			root := c.rootThread()
			if isClosed(c.done) || c.writeDelete(root) != nil {
				c.mgr.queueDelete(c.acct.ID, root)
			}
		}
		c.writeMu.Lock()
		_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		c.writeMu.Unlock()
		drop := func() {
			select {
			case <-c.done:
			case <-time.After(closeGrace):
			}
			_ = c.ws.Close()
		}
		if c.mgr == nil {
			go drop()
			return
		}
		c.mgr.cleanup.Go(drop)
		if c.registered.Load() || c.deviceCreated.Load() {
			c.mgr.cleanup.Go(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				c.unregister(ctx)
			})
		}
		c.mgr.markStick(c.currentStickKey(), c, reason)
		c.mgr.dropForks(c)
		if c.mgr.debug.Load() {
			log.Printf("[quick-ws] closed conversation %s reason=%s", c.logTag(), reason)
		}
	})
}

// writeDelete sends a session_delete for thread over this socket.
func (c *conversation) writeDelete(thread string) error {
	frame := map[string]any{
		"type":    "session_delete",
		"payload": map[string]any{"session_id": thread},
	}
	var payload []byte
	var err error
	if c.acct.IsGateway() {
		payload, err = EncodeGatewayFrame(frame)
	} else {
		payload, err = EncodeAIDPFrame(frame)
	}
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(time.Second))
	return c.ws.WriteMessage(websocket.BinaryMessage, payload)
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (c *conversation) currentStickKey() string {
	key, _ := c.stickKey.Load().(string)
	return key
}

// api calls one Quick operation over the REST event gateway.
func (c *conversation) api(ctx context.Context, kind string, body any) (json.RawMessage, error) {
	return c.mgr.qbsEvent(ctx, c.acct, kind, body)
}

// decodeResponse reads a Quick HTTP response body into v. A body that stops
// arriving (a timeout, a dropped connection) is a network failure like a
// request that never got through, unless the request's own context ended,
// which keeps its cause for the caller to classify. Only a body that arrived
// whole but is not JSON is reported as invalid.
func decodeResponse(ctx context.Context, body io.Reader, proxyURL, what string, v any) error {
	raw, err := io.ReadAll(body)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("%s response cut off: %w", what, ctxErr)
		}
		return networkFailure(netproxy.SanitizeError(fmt.Errorf("%s response cut off: %w", what, err), proxyURL))
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%s returned invalid JSON: %w", what, err)
	}
	return nil
}

// register publishes this conversation's tools as a virtual device so Quick
// routes every tool call back to this client.
func (c *conversation) register(ctx context.Context) error {
	// Re-register whenever the caller's toolset changed, including to an empty
	// set, so Quick never routes calls to tools the client no longer offers.
	fingerprint := c.registry.fingerprint()
	if fingerprint == c.registeredTools {
		return nil
	}
	capabilities := []any{}
	if !c.registry.empty() {
		capabilities = append(capabilities, c.registry.capability())
	}
	// Mark before sending: a lost response may still have created the device.
	c.registered.Store(true)
	result, err := c.api(ctx, "putOutpost", map[string]any{
		"outpostId":    c.outpost,
		"name":         c.deviceName,
		"outpostType":  "DESKTOP",
		"capabilities": capabilities,
		"status":       "ONLINE",
	})
	var refused *refusedError
	if errors.As(err, &refused) {
		return toolsRejected(refused.status, refused.body)
	}
	if err != nil {
		return err
	}
	if status := operationStatus(result); status != 0 && (status < 200 || status >= 300) {
		if refusedStatus(status) {
			return toolsRejected(status, string(result))
		}
		return fmt.Errorf("Quick cloud rejected the tool registration (%d)", status)
	}
	c.registeredTools = fingerprint
	return nil
}

// operationStatus reads the HTTP-style status Quick nests in operation results.
func operationStatus(raw json.RawMessage) int {
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return 0
	}
	if status, ok := parsed["status"].(float64); ok {
		return int(status)
	}
	return 0
}

// unregisterRetryDelay spaces the one retry of a failed device removal, so a
// brief gateway hiccup does not fail both attempts.
const unregisterRetryDelay = 250 * time.Millisecond

// unregister removes the conversation's device record, including the one
// Quick creates by itself for a toolless conversation. Removal is idempotent
// (an already removed record answers 404) and touches only this
// conversation's own outpost ID, so one retry is safe; ctx bounds both
// attempts and the wait between them.
func (c *conversation) unregister(ctx context.Context) {
	if !c.registered.Load() && !c.deviceCreated.Load() {
		return
	}
	remove := func() error {
		_, err := c.api(ctx, "unregisterOutpost", map[string]any{"outpostId": c.outpost})
		if err != nil {
			var refused *refusedError
			if errors.As(err, &refused) && refused.status == http.StatusNotFound {
				return nil
			}
		}
		return err
	}
	err := remove()
	if err == nil {
		return
	}
	retry := time.NewTimer(unregisterRetryDelay)
	defer retry.Stop()
	select {
	case <-ctx.Done():
	case <-retry.C:
		if err = remove(); err == nil {
			return
		}
	}
	log.Printf("[quick-ws] could not remove temporary device %s: %v", c.logTag(), err)
}

// identityRedactor is the redactor of the account req runs on; nil when
// req keeps the identity.
func (c *conversation) identityRedactor(req TurnRequest) *redactor {
	if !req.RedactIdentity {
		return nil
	}
	return newRedactor(c.acct, c.actor)
}

// logTag identifies the conversation in runtime log lines.
func (c *conversation) logTag() string {
	c.threadMu.Lock()
	tag := "account=" + c.acct.ID + " thread=" + c.thread
	c.threadMu.Unlock()
	if req, _ := c.req.Load().(string); req != "" {
		tag += " req=" + req
	}
	return tag
}

// rootThread is the session the conversation started on: the one to delete.
func (c *conversation) rootThread() string {
	c.threadMu.Lock()
	defer c.threadMu.Unlock()
	if c.root != "" {
		return c.root
	}
	return c.thread
}

// setThread moves the conversation to another session of its tree, keeping
// the session it started on as the root.
func (c *conversation) setThread(thread string) {
	c.threadMu.Lock()
	defer c.threadMu.Unlock()
	if c.root == "" {
		c.root = c.thread
	}
	c.thread = thread
	c.branches = append(c.branches, thread)
}

// ownsThread reports a session of the conversation's tree it has been on:
// the one it started on, or a branch it moved to.
func (c *conversation) ownsThread(id string) bool {
	c.threadMu.Lock()
	defer c.threadMu.Unlock()
	return id == c.thread || id == c.root || containsString(c.branches, id)
}

// branched reports a conversation that moved to a branch of its session.
func (c *conversation) branched() bool {
	c.threadMu.Lock()
	defer c.threadMu.Unlock()
	return c.root != ""
}

func (c *conversation) importHistory(ctx context.Context, messages []chat.Message) error {
	if len(messages) == 0 {
		return nil
	}
	events, err := historyEvents(messages, c.thread, c.deviceName)
	if err != nil {
		return invalidRequest(err.Error())
	}
	if _, err := c.store(ctx, "POST", "store/sessions", map[string]any{
		"session_id":   c.thread,
		"title":        "New conversation",
		"session_type": "main",
		"incognito":    true,
	}); err != nil {
		return err
	}
	now := float64(time.Now().UnixNano()) / 1e9
	for index := range events {
		events[index]["timestamp"] = now + float64(index)*0.000001
	}
	for start := 0; start < len(events); start += 100 {
		end := start + 100
		if end > len(events) {
			end = len(events)
		}
		if _, err := c.store(ctx, "POST", "store/sessions/"+url.PathEscape(c.thread)+"/events/batch", map[string]any{
			"events":          events[start:end],
			"update_metadata": true,
		}); err != nil {
			return err
		}
	}
	for _, event := range events {
		if event["type"] == "message_user" {
			c.userMsgs++
		}
	}
	return nil
}

func (c *conversation) store(ctx context.Context, method, path string, body any) (json.RawMessage, error) {
	result, err := c.api(ctx, "invokeAgent", map[string]any{
		"path":             path,
		"queryParams":      map[string]string{"_method": method, "surfaceType": surfaceType, "appVersion": clientversion.Version},
		"body":             body,
		"outpostId":        c.outpost,
		"workingSessionId": c.working,
	})
	if err != nil {
		return nil, err
	}
	if status := operationStatus(result); status != 0 && (status < 200 || status >= 300) {
		return nil, fmt.Errorf("Quick cloud history import failed (%d)", status)
	}
	return result, nil
}

// attachSession binds the freshly created thread to the socket so later turns
// and imported history land in the same incognito session. From then on the
// session state file lists the session.
func (c *conversation) attachSession() error {
	if c.mgr != nil {
		c.mgr.trackLive(c)
	}
	payload := map[string]any{
		"session_id":  c.thread,
		"focus_only":  true,
		"incognito":   true,
		"surfaceType": surfaceType,
		"outpostId":   c.outpost,
		"appVersion":  clientversion.Version,
	}
	addDesktopCapabilities(payload)
	return c.write(map[string]any{
		"type":    "session_connect",
		"payload": payload,
	})
}

// userMessage sends the next user turn. With edit it is an edit_message that
// replaces that earlier user message, which makes Quick branch the session
// there (branch.go).
func (c *conversation) userMessage(text, customPrompt, locale, timezone, agentMode, effort string, edit *forkPoint, attachments []Attachment) error {
	c.lastUserID = NewUUID()
	thread := c.thread
	if edit != nil {
		thread = edit.thread
	}
	payload := map[string]any{
		"surfaceType":        surfaceType,
		"outpostId":          c.outpost,
		"appVersion":         clientversion.Version,
		"activityType":       "chat",
		"surface":            desktopSurfaceName,
		"clientVersion":      clientversion.Version,
		"cohort":             "general_availability",
		"thread_id":          thread,
		"message_id":         c.lastUserID,
		"text":               text,
		"custom_prompt":      customPrompt,
		"agent_mode":         agentMode,
		"thinking_effort":    effort,
		"auto_routing":       false,
		"web_search_enabled": false,
		"user_timezone":      timezone,
		"user_locale":        locale,
	}
	addDesktopCapabilities(payload)
	if len(attachments) > 0 {
		payload["attachments"] = attachments
	}
	if c.registry != nil && !c.registry.empty() {
		payload["preload_skills"] = preloadedSkills
	}
	kind := "user_message"
	if edit != nil {
		kind = "edit_message"
		payload["coding_agent_setup_card"] = 0
		payload["original_message_id"] = edit.message
		payload["root_session_id"] = c.rootThread()
	} else {
		traceID := NewUUID()
		payload["traceId"] = traceID
		payload["traceparent"] = newTraceparent(traceID)
		payload["send_origin"] = "composer"
		payload["had_physical_input"] = true
		payload["voice_mode"] = false
		payload["voice_id"] = "matthew"
		payload["tts_speed"] = 1.1
		payload["incognito"] = true
	}
	if err := c.write(map[string]any{"type": kind, "payload": payload}); err != nil {
		return err
	}
	c.userMsgs++
	return nil
}

// toolResults delivers the results of the pending tool calls. The last one
// also carries what the user sent while the tools ran, the update: its text
// and the notes of its images and files, each uploaded to the session like a
// tool result's.
func (c *conversation) toolResults(ctx context.Context, results []chat.Block, updateText string, updateImages []chat.Image) error {
	answered := make([]string, 0, len(results))
	for _, result := range results {
		answered = append(answered, result.ToolUseID)
	}
	ids, err := pendingCalls(c.pending, answered)
	if err != nil {
		return invalidRequest(err.Error())
	}
	// Upload every image before the first frame so an auth failure leaves no
	// half-delivered results behind.
	notes := make(map[*chat.Image]string)
	for _, result := range results {
		for _, block := range result.Content {
			if block.Type != "image" || block.Image == nil {
				continue
			}
			note, err := c.fileNote(ctx, *block.Image, false)
			if err != nil {
				return err
			}
			notes[block.Image] = note
		}
	}
	var update []string
	if strings.TrimSpace(updateText) != "" {
		update = append(update, updateText)
	}
	for _, image := range updateImages {
		note, err := c.fileNote(ctx, image, true)
		if err != nil {
			return err
		}
		update = append(update, note)
	}
	for index, result := range results {
		content := make([]any, 0, len(result.Content)+1)
		for _, block := range result.Content {
			text := block.Text
			if block.Type == "image" {
				text = notes[block.Image]
				if text == "" {
					text = prompts.ImageOmitted
				}
			}
			content = append(content, map[string]any{"type": "text", "text": text})
		}
		if index+1 == len(results) && len(update) > 0 {
			content = append(content, map[string]any{"type": "text", "text": prompts.ClientUserUpdate(strings.Join(update, "\n"))})
		}
		body := map[string]any{
			"tool_call_id": ids[index],
			"result": map[string]any{
				"content": content,
				"isError": result.IsError,
			},
			"error": nil,
		}
		frame := map[string]any{"type": "tool_result", "payload": body}
		if err := fitToolResult(frame, content); err != nil {
			return err
		}
		if err := c.write(frame); err != nil {
			return err
		}
	}
	c.pending = nil
	return nil
}

// maxToolResultFrame is the largest tool_result frame sent, as decoded JSON.
// Quick silently drops a frame over 1 MiB (1,047,788 bytes went through,
// 1,051,848 did not): the model never sees the result and calls the tool
// again.
const maxToolResultFrame = 1_000_000

// fitToolResult shrinks an oversized tool result's text to fit frame under
// maxToolResultFrame, keeping the head and the tail and saying what was cut,
// so the model can narrow its next call. content is the frame's text parts.
func fitToolResult(frame map[string]any, content []any) error {
	encoded, err := MarshalAIDPInner(frame)
	if err != nil || len(encoded) <= maxToolResultFrame {
		return err
	}
	var parts []string
	for _, part := range content {
		parts = append(parts, part.(map[string]any)["text"].(string))
	}
	text := strings.Join(parts, "\n")
	// JSON escaping makes a text byte cost one or more frame bytes, so
	// cutting the measured excess in text bytes always fits; re-measure to
	// be sure.
	excess := len(encoded) - maxToolResultFrame
	for keep := len(text) - excess - 1024; keep > 0; keep -= excess + 1024 {
		head := alignUTF8Floor(text, keep*2/3)
		tail := alignUTF8Ceil(text, len(text)-(keep-head))
		note := prompts.ToolResultTruncated(len(text), tail-head)
		frame["payload"].(map[string]any)["result"].(map[string]any)["content"] = []any{map[string]any{"type": "text", "text": text[:head] + note + text[tail:]}}
		if encoded, err = MarshalAIDPInner(frame); err != nil || len(encoded) <= maxToolResultFrame {
			return err
		}
		excess = len(encoded) - maxToolResultFrame
	}
	return invalidRequest("tool result cannot be shrunk under Quick's message size limit")
}

// fileNote uploads one image or file to the session and returns the text that
// stands for it: in a tool result, or, for one the user attached while a tool
// ran, in the user update. Images travel as session files rather than inline
// data, which would take a frame's whole budget. Only an auth failure is
// returned; other failures are reported to the model in the note.
func (c *conversation) fileNote(ctx context.Context, image chat.Image, userAttached bool) (string, error) {
	data, mimeType, err := c.imageBytes(ctx, image)
	source, saved, undelivered := "tool", prompts.ToolFileSaved, prompts.ToolFileUndelivered
	if userAttached {
		source, saved, undelivered = "user", prompts.UserFileSaved, prompts.UserFileUndelivered
	}
	kind := "image"
	if image.File {
		kind = "file"
	}
	if err == nil {
		sum := sha256.Sum256(data)
		name := source + "-image-" + hex.EncodeToString(sum[:6]) + imageExtension(mimeType)
		if image.File {
			name = source + "-file-" + hex.EncodeToString(sum[:6]) + "-" + image.Name
		}
		var attachment Attachment
		attachment, err = c.mgr.UploadAndDeliverAttachment(ctx, c.acct, c.thread, name, mimeType, data)
		if err == nil {
			return saved(image.File, mimeType, len(data), attachment.Path), nil
		}
		var authErr *AuthError
		if errors.As(err, &authErr) {
			return "", err
		}
	}
	log.Printf("[quick-ws] %s %s warning %s: %v", source, kind, c.logTag(), err)
	return undelivered(image.File, err.Error()), nil
}

// imageExtension names a file for an image uploadableImage produced: PNG or JPEG.
func imageExtension(mimeType string) string {
	if mediaType(mimeType) == "image/jpeg" {
		return ".jpg"
	}
	return ".png"
}

// pendingCalls pairs the tool_use_id of each result with the pending call it
// answers and returns the calls' ids in the results' order. Ids are compared
// as chat.ToolID knows them, so a result for "toolu_<id>" answers the call
// Quick named <id>, and Quick is sent its own id.
func pendingCalls(pending, answered []string) ([]string, error) {
	mismatch := errors.New("tool results do not match the pending Quick cloud tool calls")
	if len(pending) != len(answered) {
		return nil, mismatch
	}
	open := make(map[string][]string, len(pending))
	for _, id := range pending {
		key := chat.ToolID(id)
		open[key] = append(open[key], id)
	}
	ids := make([]string, 0, len(answered))
	for _, id := range answered {
		key := chat.ToolID(id)
		calls := open[key]
		if len(calls) == 0 {
			return nil, mismatch
		}
		ids = append(ids, calls[0])
		open[key] = calls[1:]
	}
	return ids, nil
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func stringField(payload map[string]any, names ...string) string {
	for _, name := range names {
		if value, ok := payload[name].(string); ok && value != "" {
			return value
		}
	}
	return ""
}

func errorMessage(payload map[string]any) string {
	if message := stringField(payload, "message", "error", "errorMessage"); message != "" {
		return message
	}
	return "Quick cloud request failed"
}

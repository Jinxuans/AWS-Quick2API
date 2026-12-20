package quick

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
)

func TestGatewayFrameCodecRoundTrip(t *testing.T) {
	frame := map[string]any{
		"type": "user_message",
		"payload": map[string]any{
			"text": "<tag>&\"quoted\"",
			"n":    float64(3),
			"ok":   true,
		},
	}
	wire, err := EncodeGatewayFrame(frame)
	if err != nil {
		t.Fatal(err)
	}
	var decoder EventStreamDecoder
	msgs, err := decoder.Feed(wire)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("feed gateway frame: msgs=%d err=%v", len(msgs), err)
	}
	got := DecodeGatewayEvent(msgs[0])
	if got == nil || got.IsError {
		t.Fatalf("decoded gateway frame %+v", got)
	}
	want, err := MarshalAIDPInner(frame)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.RawJSON, want) {
		t.Fatalf("decoded JSON = %s, want %s", got.RawJSON, want)
	}

	// CBOR primitives used by the wire codec round-trip.
	value := map[string]any{"payload": []byte("hello"), "text": "世界", "n": -7, "f": 1.5, "b": true, "nil": nil, "arr": []any{"x", int64(2)}}
	encoded, err := cborEncode(value)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := cborDecode(encoded)
	if err != nil {
		t.Fatal(err)
	}
	m, ok := decoded.(map[string]any)
	if !ok || string(m["payload"].([]byte)) != "hello" || m["text"] != "世界" || m["n"] != int64(-7) || m["f"] != 1.5 || m["b"] != true || m["nil"] != nil {
		t.Fatalf("cbor round-trip %#v", decoded)
	}

	// Quick's gateway encodes its CBOR maps with indefinite length (0xbf … 0xff).
	indefPayload := []byte(`{"type":"session_established","workingSessionId":"w","trace_id":"t"}`)
	indef := []byte{0xbf, 0x67}
	indef = append(indef, []byte("payload")...)
	indef = append(indef, 0x58, byte(len(indefPayload)))
	indef = append(indef, indefPayload...)
	indef = append(indef, 0xff)
	indefDecoded := DecodeGatewayEvent(RawEventStreamMessage{Headers: map[string]any{":message-type": "event"}, Payload: indef})
	if indefDecoded == nil || !bytes.Equal(indefDecoded.RawJSON, indefPayload) {
		t.Fatalf("indefinite-length gateway frame %+v", indefDecoded)
	}

	errDecoded := DecodeGatewayEvent(RawEventStreamMessage{Headers: map[string]any{
		":message-type":   "exception",
		":exception-type": "BadRequest",
		":error-message":  "nope",
	}, Payload: []byte("payload")})
	if errDecoded == nil || !errDecoded.IsError || errDecoded.ErrorCode != "BadRequest" || errDecoded.ErrorMsg != "nope" {
		t.Fatalf("decoded gateway error frame %+v", errDecoded)
	}
}

type fakeGateway struct {
	t   *testing.T
	srv *httptest.Server

	mu           sync.Mutex
	currentUser  int
	rpcCalls     []string
	puts         []map[string]any
	deletes      []string
	wsHeaders    http.Header
	wsQuery      url.Values
	discoveryHit int
	frames       chan map[string]any
}

func newFakeGateway(t *testing.T) *fakeGateway {
	t.Helper()
	g := &fakeGateway{t: t, frames: make(chan map[string]any, 32)}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/discovery", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.discoveryHit++
		g.mu.Unlock()
		http.NotFound(w, r)
	})
	mux.HandleFunc("/identityservice/users/currentUser", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer QSOA-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		g.mu.Lock()
		g.currentUser++
		g.mu.Unlock()
		writeTestJSON(w, map[string]any{
			"AccountName":  "martin",
			"AwsAccountId": "239353980151",
			"Edition":      "ENTERPRISE",
			"User": map[string]any{
				"Arn":       "arn:aws:quicksight:us-east-1:239353980151:user/default/quick122002",
				"Email":     "quick122002@example.com",
				"UserName":  "quick122002",
				"firstName": "Quick",
				"lastName":  "User",
			},
		})
	})
	mux.HandleFunc("/v1/accounts/239353980151/agents/outposts", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		writeTestJSON(w, map[string]any{
			"items": []map[string]any{
				{"id": "old-device", "name": "device", "status": "OFFLINE", "lastSeenAt": 1},
			},
			"requestId": "req-list",
		})
	})
	mux.HandleFunc("/v1/accounts/239353980151/agents/outposts/", func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/v1/accounts/239353980151/agents/outposts/")
		switch r.Method {
		case http.MethodPut:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			g.mu.Lock()
			g.puts = append(g.puts, body)
			g.mu.Unlock()
			writeTestJSON(w, map[string]any{"outpost": map[string]any{"id": id, "name": body["name"], "status": "ONLINE"}})
		case http.MethodDelete:
			g.mu.Lock()
			g.deletes = append(g.deletes, id)
			g.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/accounts/239353980151/invocations/rpc", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer QSOA-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		innerPath := r.URL.Query().Get("innerPath")
		method := r.URL.Query().Get("_method")
		g.mu.Lock()
		g.rpcCalls = append(g.rpcCalls, method+" "+innerPath)
		g.mu.Unlock()
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeGatewayEnvelope := func(status int, payload any) {
			encoded, _ := json.Marshal(payload)
			inner, _ := json.Marshal(map[string]any{
				"type":          "api_response",
				"id":            "",
				"status":        status,
				"headers":       map[string]string{"Content-Type": "application/json; charset=utf-8"},
				"body":          string(encoded),
				"body_encoding": "json",
			})
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(string(inner))
		}
		switch {
		case innerPath == "profile/usage" && method == "GET":
			writeGatewayEnvelope(200, map[string]any{
				"session": map[string]any{"used": 5, "limit": 100, "percent": 5},
				"monthly": map[string]any{"used": 12, "limit": 600, "percent": 2},
			})
		case innerPath == "store/sessions" && method == "POST":
			writeGatewayEnvelope(201, map[string]any{"id": body["session_id"], "title": body["title"]})
		case strings.HasSuffix(innerPath, "/events/batch") && method == "POST":
			writeGatewayEnvelope(200, map[string]any{"ok": true})
		case strings.HasPrefix(innerPath, "store/sessions/") && method == "GET":
			writeGatewayEnvelope(200, map[string]any{"message_count": 1})
		default:
			writeGatewayEnvelope(404, map[string]any{"error": "not found"})
		}
	})
	mux.HandleFunc(gatewayWSPath, func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		g.mu.Lock()
		g.wsHeaders = r.Header.Clone()
		g.wsQuery = r.URL.Query()
		g.mu.Unlock()
		var decoder EventStreamDecoder
		for {
			mt, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if mt != websocket.BinaryMessage {
				continue
			}
			msgs, decodeErr := decoder.Feed(data)
			for _, raw := range msgs {
				frame := DecodeGatewayEvent(raw)
				if frame == nil {
					continue
				}
				var inner map[string]any
				if json.Unmarshal(frame.RawJSON, &inner) != nil {
					continue
				}
				select {
				case g.frames <- inner:
				default:
				}
				if inner["type"] == "session_connect" {
					if _, ok := inner["session_id"].(string); ok {
						wire, _ := EncodeGatewayFrame(map[string]any{
							"type":             "session_established",
							"workingSessionId": "ws-working",
							"trace_id":         "trace-1",
						})
						_ = writeFrame(ws, wire)
					}
				}
			}
			if decodeErr != nil {
				return
			}
		}
	})
	g.srv = httptest.NewServer(mux)
	t.Cleanup(g.srv.Close)
	return g
}

func gatewayTestAccountFile(gatewayURL string) string {
	return `{"accounts":[{"id":"ent1","provider":"gateway","tenant_url":"` + gatewayURL + `",` +
		`"auth_endpoint":"https://auth-31yh6h2v.us-east-1.enterprise.quick.aws.com/oauth2/authorize",` +
		`"token_endpoint":"https://auth-31yh6h2v.us-east-1.enterprise.quick.aws.com/oauth2/token",` +
		`"region":"us-east-1","namespace":"default","account_name":"martin",` +
		`"client_id":"7ndvf22","access_token":"QSOA-token","access_token_expiry":2000000000,` +
		`"refresh_token":"QSOA-refresh","aws_account_id":"239353980151"}]}`
}

func waitGatewayFrame(t *testing.T, frames <-chan map[string]any, wantType string) map[string]any {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case frame := <-frames:
			if frame["type"] == wantType {
				return frame
			}
		case <-deadline:
			t.Fatalf("timed out waiting for gateway frame %q", wantType)
		}
	}
}

func TestGatewayConversationHandshakeAndTransport(t *testing.T) {
	g := newFakeGateway(t)
	dir := writeAccountFiles(t, gatewayTestAccountFile(g.srv.URL))
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(store, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	acct, ok := store.GetAccount("ent1")
	if !ok || !acct.IsGateway() {
		t.Fatalf("loaded gateway account %+v ok=%v", acct, ok)
	}
	ctx := context.Background()

	// Identity and usage go through currentUser and the RPC tunnel.
	if err := mgr.FetchIdentity(ctx, acct); err != nil {
		t.Fatalf("FetchIdentity: %v", err)
	}
	st := store.Statuses()
	if len(st) != 1 || st[0].Email != "quick122002@example.com" || st[0].DisplayName != "Quick User" ||
		st[0].Provider != auth.ProviderGateway || st[0].Edition != "ENTERPRISE" {
		t.Fatalf("gateway identity status %+v", st)
	}
	rawUsage, err := mgr.FetchUsage(ctx, acct)
	if err != nil {
		t.Fatalf("FetchUsage: %v", err)
	}
	q := ParseQuota(rawUsage)
	if q == nil || q.MonthlyUsed != 12 || q.MonthlyLimit != 600 || q.SessionUsed != 5 || q.SessionLimit != 100 ||
		q.SubscriptionType != "ENTERPRISE" {
		t.Fatalf("gateway quota %+v raw=%v", q, rawUsage)
	}
	g.mu.Lock()
	rpcCalls := append([]string(nil), g.rpcCalls...)
	g.mu.Unlock()
	if len(rpcCalls) == 0 || rpcCalls[0] != "GET profile/usage" {
		t.Fatalf("gateway rpc calls %v", rpcCalls)
	}

	// Outpost list and removal use the gateway REST endpoints.
	records, err := mgr.listOutposts(ctx, "ent1")
	if err != nil || len(records) != 1 || records[0].ID != "old-device" || records[0].Status != "OFFLINE" {
		t.Fatalf("listOutposts = %+v err=%v", records, err)
	}
	if err := mgr.unregisterOutpost(ctx, "ent1", "old-device"); err != nil {
		t.Fatalf("unregisterOutpost: %v", err)
	}
	g.mu.Lock()
	deletes := append([]string(nil), g.deletes...)
	g.mu.Unlock()
	if len(deletes) != 1 || deletes[0] != "old-device" {
		t.Fatalf("gateway deletes %v", deletes)
	}

	// Dial: discovery fails and falls back to the tenant host; the handshake
	// uses gateway CBOR frames and session_established.
	req := TurnRequest{
		RequestID: "req-gw",
		Tools: []chat.Tool{{
			Name:        "get_time",
			Description: "current time",
			Schema:      json.RawMessage(`{"type":"object","properties":{}}`),
		}},
	}
	conv, err := mgr.dialConversation(ctx, acct, req, dialOptions{})
	if err != nil {
		t.Fatalf("dialConversation: %v", err)
	}
	if conv.actor != "arn:aws:quicksight:us-east-1:239353980151:user/default/quick122002" {
		t.Fatalf("gateway actor %q", conv.actor)
	}
	connect := waitGatewayFrame(t, g.frames, "session_connect")
	g.mu.Lock()
	wsHeaders := g.wsHeaders.Clone()
	wsQuery := g.wsQuery
	puts := append([]map[string]any(nil), g.puts...)
	g.mu.Unlock()
	if connect["session_id"] != wsHeaders.Get("X-Outpost-Id") || connect["session_id"] == "" {
		t.Fatalf("gateway session_connect %v, X-Outpost-Id %q", connect, wsHeaders.Get("X-Outpost-Id"))
	}
	federate := waitGatewayFrame(t, g.frames, "federate_status")
	if _, ok := federate["payload"].(map[string]any); !ok {
		t.Fatalf("federate_status frame %v", federate)
	}
	if wsHeaders.Get("Authorization") != "Bearer QSOA-token" || wsHeaders.Get("Origin") != "file://" ||
		wsHeaders.Get("X-Surface-Type") != surfaceType || wsHeaders.Get("X-Agent-Service-Type") != desktopAgentServiceType ||
		wsHeaders.Get("X-Working-Session-Id") == "" {
		t.Fatalf("gateway websocket headers %v", wsHeaders)
	}
	if wsQuery.Get("replayContext") == "" || wsQuery.Has("token") {
		t.Fatalf("gateway websocket query %v", wsQuery)
	}
	if len(puts) != 1 || puts[0]["outpostId"] != connect["session_id"] || puts[0]["outpostType"] != "DESKTOP" || puts[0]["status"] != nil {
		t.Fatalf("gateway outpost PUT %v", puts)
	}

	if err := conv.attachSession(); err != nil {
		t.Fatalf("attachSession: %v", err)
	}
	attached := waitGatewayFrame(t, g.frames, "session_connect")
	payload, _ := attached["payload"].(map[string]any)
	if payload == nil || payload["session_id"] != conv.thread {
		t.Fatalf("gateway attach frame %v (thread %s)", attached, conv.thread)
	}
	conv.close("test_done")
	deleted := waitGatewayFrame(t, g.frames, "session_delete")
	delPayload, _ := deleted["payload"].(map[string]any)
	if delPayload == nil || delPayload["session_id"] != conv.thread {
		t.Fatalf("gateway delete frame %v", deleted)
	}
}

func TestGatewayStartupBackfillsEditionAndQuota(t *testing.T) {
	g := newFakeGateway(t)
	dir := writeAccountFiles(t, gatewayTestAccountFile(g.srv.URL))
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(store, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	// Like an existing desktop import: no edition and no overage quota yet.
	if st := store.Statuses(); len(st) != 1 || st[0].Edition != "" || st[0].Quota != nil {
		t.Fatalf("initial status %+v", st)
	}
	mgr.refreshGatewayEditions(context.Background())
	st := store.Statuses()
	if len(st) != 1 || st[0].Edition != "ENTERPRISE" || st[0].Quota == nil ||
		st[0].Quota.SubscriptionType != "ENTERPRISE" || st[0].Quota.MonthlyLimit != 600 {
		t.Fatalf("backfilled gateway status %+v", st)
	}
}

func TestGatewayInvokeAgentEnvelopeCompatibility(t *testing.T) {
	g := newFakeGateway(t)
	dir := writeAccountFiles(t, gatewayTestAccountFile(g.srv.URL))
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(store, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)
	acct, _ := store.GetAccount("ent1")

	// conversation.store and sessionState read the api_response envelope.
	raw, err := mgr.qbsEvent(context.Background(), acct, "invokeAgent", map[string]any{
		"path":             "store/sessions/thread-1",
		"queryParams":      map[string]string{"_method": "GET"},
		"body":             map[string]any{},
		"outpostId":        stableOutpostID(acct),
		"workingSessionId": "working-1",
	})
	if err != nil {
		t.Fatalf("gateway invokeAgent GET: %v", err)
	}
	if status := operationStatus(raw); status != 200 {
		t.Fatalf("envelope status %d raw=%s", status, raw)
	}
	var envelope struct {
		Body json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("envelope %s: %v", raw, err)
	}
	var text string
	if err := json.Unmarshal(envelope.Body, &text); err != nil || !strings.Contains(text, "message_count") {
		t.Fatalf("envelope body %s", envelope.Body)
	}
	// store/sessions POST is used by history import.
	raw, err = mgr.qbsEvent(context.Background(), acct, "invokeAgent", map[string]any{
		"path":             "store/sessions",
		"queryParams":      map[string]string{"_method": "POST"},
		"body":             map[string]any{"session_id": "thread-2", "title": "New conversation"},
		"outpostId":        stableOutpostID(acct),
		"workingSessionId": "working-2",
	})
	if err != nil || operationStatus(raw) != 201 {
		t.Fatalf("gateway invokeAgent POST: raw=%s err=%v", raw, err)
	}
	// Unsupported RPC ops fail cleanly instead of silently succeeding.
	if _, err := mgr.gatewayQbsEvent(context.Background(), acct, "unknownKind", nil); err == nil {
		t.Fatal("unsupported gateway event kind accepted")
	}
}

package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/quick"
)

// testServedModel is a model as Quick reports it; testClientModel is the name
// responses give it.
const (
	testServedModel = "us.anthropic.claude-opus-5-5"
	testClientModel = "claude-opus-5-5"
)

func TestClientModelName(t *testing.T) {
	for id, want := range map[string]string{
		"us.anthropic.claude-opus-5-5":                     "claude-opus-5-5",
		"global.anthropic.claude-haiku-4-5-20251001-v1:0":  "claude-haiku-4-5-20251001",
		"us-gov.anthropic.claude-sonnet-4-5-20250929-v1:0": "claude-sonnet-4-5-20250929",
		"anthropic.claude-sonnet-5":                        "claude-sonnet-5",
		"amazon.nova-pro-v1:0":                             "amazon.nova-pro-v1:0",
		"us.amazon.nova-pro-v1:0":                          "us.amazon.nova-pro-v1:0",
		"":                                                 "",
	} {
		if got := clientModelName(id); got != want {
			t.Errorf("clientModelName(%q) = %q, want %q", id, got, want)
		}
	}
}

// Quick may serve the same mode with different models on different accounts
// (smart on Opus on one, Sonnet on another), so the model a stream names
// before its usage arrives comes from the same account's last report only.
func TestServedModelsAreKeptPerAccount(t *testing.T) {
	var m servedModels
	m.record("a1", "smart", &quick.TurnUsage{ServedModelID: "us.anthropic.claude-sonnet-5"})
	m.record("a2", "smart", &quick.TurnUsage{ServedModelID: "us.anthropic.claude-opus-5-5"})

	for _, tc := range []struct{ account, mode, want string }{
		{"a1", "smart", "claude-sonnet-5"},
		{"a2", "smart", "claude-opus-5-5"},
		{"a3", "smart", "claude-opus-5-5-requested"}, // no report yet: the client's name
		{"a1", "fast", "claude-opus-5-5-requested"},  // another mode does not inherit it
	} {
		if got := m.lookup(tc.account, tc.mode, "claude-opus-5-5-requested"); got != tc.want {
			t.Errorf("lookup(%q, %q) = %q, want %q", tc.account, tc.mode, got, tc.want)
		}
	}

	// A later report replaces the account's own entry and leaves others alone.
	m.record("a1", "smart", &quick.TurnUsage{ServedModelID: "us.anthropic.claude-opus-5-5"})
	m.record("a2", "smart", nil)
	if got := m.lookup("a1", "smart", "x"); got != "claude-opus-5-5" {
		t.Errorf("a1 after a new report = %q, want claude-opus-5-5", got)
	}
	if got := m.lookup("a2", "smart", "x"); got != "claude-opus-5-5" {
		t.Errorf("a2 after an empty report = %q, want its earlier claude-opus-5-5", got)
	}
}

// replyServedBy answers every turn with text and a turn_usage naming the model
// Quick served it with.
func replyServedBy(ws *websocket.Conn, served string) {
	_ = emitGatewayFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "ok"}})
	_ = emitGatewayFrame(ws, map[string]any{"type": "turn_usage", "payload": map[string]any{
		"input_tokens": 3, "output_tokens": 1, "model": "smart",
		"resolved_model_id": served, "served_model_id": served,
	}})
	complete(ws, "ok")
}

// A non-streaming response names the model Quick served the turn with, not
// the model name the client asked for, in every protocol.
func TestJSONResponsesNameServedModel(t *testing.T) {
	for _, tc := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"quick-opus-5.5","messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/messages", `{"model":"quick-opus-5.5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/responses", `{"model":"quick-opus-5.5","input":"hi"}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			stub := newGatewayStub(t)
			srv := newGatewayServer(t, stub.srv.URL)
			stub.onUser = func(ws *websocket.Conn, payload map[string]any) { replyServedBy(ws, testServedModel) }
			response := postJSONTo(t, srv, tc.path, tc.body)
			var body struct {
				Model string `json:"model"`
			}
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil {
				t.Fatalf("request failed: %d %s", response.Code, response.Body.String())
			}
			if body.Model != testClientModel {
				t.Fatalf("model = %q, want the served model %q", body.Model, testClientModel)
			}
		})
	}
}

// A stream names its model before the turn's usage arrives, so it uses the
// model Quick last served the same mode with; until one is known, the
// client's name. Another mode does not inherit it.
func TestStreamNamesLastServedModelForMode(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { replyServedBy(ws, testServedModel) }
	streamModels := func(model, text string) map[string]bool {
		t.Helper()
		response := postAPI(srv, "/v1/chat/completions", `{"model":"`+model+`","stream":true,"messages":[{"role":"user","content":"`+text+`"}]}`)
		if response.Code != http.StatusOK {
			t.Fatalf("stream failed: %d %s", response.Code, response.Body.String())
		}
		seen := map[string]bool{}
		for _, frame := range sseFrames(response.Body.String()) {
			if strings.HasPrefix(frame, ":") {
				continue
			}
			var chunk struct {
				Model string `json:"model"`
			}
			if json.Unmarshal([]byte(frame), &chunk) == nil && chunk.Model != "" {
				seen[chunk.Model] = true
			}
		}
		return seen
	}

	if seen := streamModels("quick-opus-5.5", "one"); len(seen) != 1 || !seen["quick-opus-5.5"] {
		t.Fatalf("a cold stream must name the requested model in every chunk, got %v", seen)
	}
	if seen := streamModels("quick-opus-5.5", "two"); len(seen) != 1 || !seen[testClientModel] {
		t.Fatalf("a stream after a served turn must name the served model in every chunk, got %v", seen)
	}
	if seen := streamModels("quick-haiku-5.5", "three"); len(seen) != 1 || !seen["quick-haiku-5.5"] {
		t.Fatalf("another mode must not inherit the served model, got %v", seen)
	}
}

// A Responses stream starts before the turn's usage, but its terminal response
// names the model this turn was served with, even on a cold start.
func TestResponsesStreamCompletesWithServedModel(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newGatewayServer(t, stub.srv.URL)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { replyServedBy(ws, testServedModel) }
	response := postAPI(srv, "/v1/responses", `{"model":"quick-opus-5.5","stream":true,"input":"hi"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("stream failed: %d %s", response.Code, response.Body.String())
	}
	models := map[string]string{}
	for _, frame := range namedFrames(response.Body.String()) {
		if resp, _ := frame.data["response"].(map[string]any); resp != nil {
			if model, _ := resp["model"].(string); model != "" {
				models[frame.event] = model
			}
		}
	}
	if models["response.created"] != "quick-opus-5.5" || models["response.completed"] != testClientModel {
		t.Fatalf("created must echo the request on a cold start and completed must name the served model, got %v", models)
	}
}

// The monitor counts what each mode is really served over 24 hours, keeps the
// last model per account, and raises served_model_changed once when a mode or
// an account drifts from the majority.
func TestServedModelMonitorCountsAndAlerts(t *testing.T) {
	var m servedModels
	clock := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return clock }
	type alert struct {
		key     string
		details map[string]any
	}
	var alerts []alert
	m.onMismatch = func(key, message string, details map[string]any) {
		alerts = append(alerts, alert{key: key, details: details})
	}
	sonnet := &quick.TurnUsage{ServedModelID: "us.anthropic.claude-sonnet-5"}
	opus := &quick.TurnUsage{ServedModelID: "us.anthropic.claude-opus-5-5"}
	for range 30 {
		m.record("a1", "smart", sonnet)
	}
	for range 20 {
		m.record("a2", "smart", opus)
	}
	// a2 serves a model that is not the mode's majority: one account alert.
	// Its last 20 turns are opus while the 24-hour majority is still sonnet:
	// one mode alert.
	if len(alerts) != 2 {
		t.Fatalf("alerts = %+v, want one account and one mode event", alerts)
	}
	if alerts[0].details["account_id"] != "a2" || alerts[0].details["model"] != "claude-opus-5-5" {
		t.Fatalf("account alert = %+v", alerts[0])
	}
	if alerts[1].details["mode"] != "smart" || alerts[1].details["recent"] != "claude-opus-5-5" || alerts[1].details["majority"] != "claude-sonnet-5" {
		t.Fatalf("mode alert = %+v", alerts[1])
	}
	drift := m.driftAlerts()
	if len(drift) != 1 || drift[0].ID != "served_model_drift:smart" || drift[0].Level != "warning" ||
		drift[0].Mode != "smart" || drift[0].RecentModel != "claude-opus-5-5" || drift[0].MajorityModel != "claude-sonnet-5" {
		t.Fatalf("default drift alerts = %+v", drift)
	}

	snap := m.snapshot()
	if len(snap.Modes) != 1 || snap.Modes[0].Mode != "smart" || snap.Modes[0].Total != 50 ||
		snap.Modes[0].Models["claude-sonnet-5"] != 30 || snap.Modes[0].Models["claude-opus-5-5"] != 20 ||
		snap.Modes[0].Majority != "claude-sonnet-5" {
		t.Fatalf("snapshot modes = %+v", snap.Modes)
	}
	if len(snap.Accounts) != 2 || snap.Accounts[0] != (ServedAccount{AccountID: "a1", Mode: "smart", Model: "claude-sonnet-5"}) {
		t.Fatalf("snapshot accounts = %+v", snap.Accounts)
	}

	// A day later the old counts are gone: the mode's majority is what it
	// serves now.
	clock = clock.Add(25 * time.Hour)
	m.record("a1", "smart", opus)
	if got := m.snapshot().Modes[0]; got.Total != 1 || got.Majority != "claude-opus-5-5" {
		t.Fatalf("after pruning = %+v", got)
	}
	if got := m.driftAlerts(); len(got) != 0 {
		t.Fatalf("drift alerts after pruning = %+v, want none", got)
	}
}

// The console shows a mode's served-model drift in the default pool alerts,
// without alert_webhook_url configured.
func TestAccountSummaryShowsServedModelDriftByDefault(t *testing.T) {
	srv := poolFixture(t)
	sonnet := &quick.TurnUsage{ServedModelID: "us.anthropic.claude-sonnet-5"}
	opus := &quick.TurnUsage{ServedModelID: "us.anthropic.claude-opus-5-5"}
	for range 25 {
		srv.served.record("a", "smart", sonnet)
	}
	for range 20 {
		srv.served.record("b", "smart", opus)
	}
	w := poolCall(srv, http.MethodGet, "/admin/accounts/summary", "")
	if w.Code != http.StatusOK {
		t.Fatalf("summary = %d %s", w.Code, w.Body.String())
	}
	var body struct {
		Alerts []poolAlert `json:"alerts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	var found *poolAlert
	for i := range body.Alerts {
		if body.Alerts[i].ID == "served_model_drift:smart" {
			found = &body.Alerts[i]
		}
	}
	if found == nil || found.Level != "warning" || found.Mode != "smart" ||
		found.RecentModel != "claude-opus-5-5" || found.MajorityModel != "claude-sonnet-5" {
		t.Fatalf("alerts = %+v, want served_model_drift:smart", body.Alerts)
	}
}

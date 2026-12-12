package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"quick2api/internal/alerts"
	"quick2api/internal/auth"
)

func waitAlert(t *testing.T, received <-chan map[string]any, event string) map[string]any {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case body := <-received:
			if body["event"] == event {
				return body
			}
		case <-deadline:
			t.Fatalf("no %s alert arrived", event)
		}
	}
}

// The monitor raises pool_low, a request that finds every account cooling
// raises pool_exhausted, and the pool becoming healthy raises recovered once.
func TestOwnerAlertsForPoolState(t *testing.T) {
	received := make(chan map[string]any, 16)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode alert: %v", err)
		}
		received <- body
	}))
	defer receiver.Close()

	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1", "a2", "a3")
	// Two usable accounts are fewer than the minimum of three.
	srv.store.MarkCooldownWithKind("a3", auth.CooldownRateLimited, time.Minute, "throttled")
	srv.alerts = alerts.New(alerts.Config{URL: receiver.URL, MinInterval: time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.StartAlerts(ctx)

	low := waitAlert(t, received, "pool_low")
	if low["severity"] != "warning" {
		t.Fatalf("pool_low severity = %v", low["severity"])
	}

	// Every account cooling: a request is refused and the owner hears why.
	srv.store.MarkCooldownWithKind("a1", auth.CooldownRateLimited, time.Minute, "throttled")
	srv.store.MarkCooldownWithKind("a2", auth.CooldownRateLimited, time.Minute, "throttled")
	if w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`); w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d %s", w.Code, w.Body.String())
	}
	waitAlert(t, received, "pool_exhausted")

	// Three usable accounts meet the minimum.
	srv.store.ResetCooldown("a1")
	srv.store.ResetCooldown("a2")
	srv.store.ResetCooldown("a3")
	srv.evaluateAlerts()
	waitAlert(t, received, "recovered")

	// Nothing degraded, so no second recovered.
	srv.evaluateAlerts()
	select {
	case body := <-received:
		if body["event"] == "recovered" {
			t.Fatalf("recovered was sent twice: %v", body)
		}
	case <-time.After(300 * time.Millisecond):
	}
}

// Without alert_webhook_url the server carries no notifier and hooking an
// event is a no-op.
func TestAlertsOffWithoutWebhook(t *testing.T) {
	stub := newGatewayStub(t)
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	if srv.alerts != nil {
		t.Fatal("no webhook URL must leave the notifier nil")
	}
	srv.notePoolExhausted(1)
	srv.evaluateAlerts()
}

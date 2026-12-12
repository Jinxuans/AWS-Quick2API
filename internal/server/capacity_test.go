package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"quick2api/internal/alerts"
	"quick2api/internal/auth"
	"quick2api/internal/config"
)

// /admin/status carries the capacity estimate, including the account that has
// no quota reading yet.
func TestAdminStatusCarriesCapacity(t *testing.T) {
	srv := newTestServer(t)
	w := serve(t, srv, http.MethodGet, "/admin/status", "sk-test-admin", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	var body struct {
		Capacity struct {
			MonthlyUnitsLeft       int64    `json:"monthly_units_left"`
			BurnPerHour            float64  `json:"burn_per_hour"`
			BurnWindowHours        float64  `json:"burn_window_hours"`
			RunwayHours            *float64 `json:"runway_hours"`
			NextResetAt            int64    `json:"next_reset_at"`
			NextResetUnits         int64    `json:"next_reset_units"`
			AccountsWithoutReading int      `json:"accounts_without_reading"`
		} `json:"capacity"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Capacity.AccountsWithoutReading != 1 {
		t.Fatalf("accounts_without_reading = %d, want 1", body.Capacity.AccountsWithoutReading)
	}
	if body.Capacity.BurnWindowHours != 0 || body.Capacity.RunwayHours != nil {
		t.Fatalf("fresh gateway capacity = %+v", body.Capacity)
	}
}

// The runway alert names the hours and the next restore, needs an hour of
// history, and stays quiet when alert_runway_hours is off.
func TestAlertRunway(t *testing.T) {
	newServer := func(t *testing.T) (*Server, <-chan string) {
		t.Helper()
		received := make(chan string, 2)
		hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			message, _ := body["message"].(string)
			received <- message
		}))
		t.Cleanup(hook.Close)
		srv := newTestServer(t)
		srv.alerts = alerts.New(alerts.Config{URL: hook.URL, MinInterval: time.Hour})
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go srv.alerts.Run(ctx)
		return srv, received
	}
	runway := 10.0
	capacity := auth.Capacity{
		MonthlyUnitsLeft: 2000, BurnPerHour: 250, BurnWindowHours: 2, RunwayHours: &runway,
		NextResetAt: time.Now().Add(5 * time.Hour).Unix(), NextResetUnits: 500,
	}
	cfg := config.Default()
	cfg.AlertRunwayHours = 24

	srv, received := newServer(t)
	srv.alertRunway(capacity, &cfg)
	select {
	case message := <-received:
		if !strings.Contains(message, "10.0 hours") || !strings.Contains(message, "+500 units") {
			t.Fatalf("message does not name the runway and restore: %s", message)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the runway alert never arrived")
	}

	// Less than an hour of burn says nothing about the runway.
	short := capacity
	short.BurnWindowHours = 0.5
	srv2, received2 := newServer(t)
	srv2.alertRunway(short, &cfg)
	select {
	case message := <-received2:
		t.Fatalf("an alert fired without an hour of history: %s", message)
	case <-time.After(300 * time.Millisecond):
	}

	cfg.AlertRunwayHours = 0
	srv3, received3 := newServer(t)
	srv3.alertRunway(capacity, &cfg)
	select {
	case message := <-received3:
		t.Fatalf("an alert fired while alert_runway_hours is 0: %s", message)
	case <-time.After(300 * time.Millisecond):
	}
}

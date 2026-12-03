package quick

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"
)

// fastOutposts removes the waits between device removals for one test.
func fastOutposts(t *testing.T) {
	t.Helper()
	gap, first, ceiling := outpostGap, outpostBackoffFirst, outpostBackoffMax
	outpostGap, outpostBackoffFirst, outpostBackoffMax = 0, time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() { outpostGap, outpostBackoffFirst, outpostBackoffMax = gap, first, ceiling })
}

// device is one listOutposts record last seen seenAgo ago.
func device(id, name, status string, seenAgo time.Duration, capabilities ...string) map[string]any {
	if capabilities == nil {
		capabilities = []string{}
	}
	return map[string]any{
		"id": id, "name": name, "status": status,
		"lastSeenAt":   time.Now().Add(-seenAgo).UnixMilli(),
		"capabilities": capabilities,
	}
}

func (g *mockGateway) removed() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := append([]string(nil), g.removedDevices...)
	slices.Sort(out)
	return out
}

func TestRemovableOutpost(t *testing.T) {
	now := time.Now()
	record := func(name, status string, seenAgo time.Duration, caps string) outpostRecord {
		return outpostRecord{
			ID: "id-1", Name: name, Status: status,
			LastSeenAt:   float64(now.Add(-seenAgo).UnixMilli()),
			Capabilities: []byte(caps),
		}
	}
	for _, tc := range []struct {
		label string
		rec   outpostRecord
		want  string
	}{
		{"gateway device, offline for hours", record("Quick2API 0123456789abcdef", "OFFLINE", 3*time.Hour, `["tool"]`), "gateway"},
		{"empty record named after its id", record("id-1", "OFFLINE", 3*time.Hour, `[]`), "empty"},
		{"empty record without a capabilities field", record("id-1", "OFFLINE", 3*time.Hour, ``), "empty"},
		{"empty record, null capabilities", record("id-1", "OFFLINE", 3*time.Hour, `null`), "empty"},
		{"named after its id but with capabilities", record("id-1", "OFFLINE", 3*time.Hour, `["tool"]`), ""},
		{"Quick's own client", record("device", "OFFLINE", 100*time.Hour, `["tool"]`), ""},
		{"someone else's device", record("My laptop", "OFFLINE", 100*time.Hour, `[]`), ""},
		{"online gateway device", record("Quick2API 0123456789abcdef", "ONLINE", 3*time.Hour, `["tool"]`), ""},
		{"offline for half an hour only", record("Quick2API 0123456789abcdef", "OFFLINE", 30*time.Minute, `["tool"]`), ""},
		{"offline for exactly the idle time", record("Quick2API 0123456789abcdef", "OFFLINE", outpostIdleAfter, `["tool"]`), ""},
		{"never seen", record("Quick2API 0123456789abcdef", "OFFLINE", 0, `["tool"]`), ""},
	} {
		rec := tc.rec
		if tc.label == "never seen" {
			rec.LastSeenAt = 0
		}
		if got := removableOutpost(rec, now); got != tc.want {
			t.Errorf("%s: removable = %q, want %q", tc.label, got, tc.want)
		}
	}
}

// A sweep removes exactly the dead records: Quick's own clients, online and
// recent devices, devices with capabilities and every device this gateway
// still holds (live, pooled, dormant or spare) stay.
func TestCleanOutpostsRemovesOnlyDeadRecords(t *testing.T) {
	fastOutposts(t)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.devices = []map[string]any{
		device("old-gw", "Quick2API aaaaaaaaaaaaaaaa", "OFFLINE", 3*time.Hour, "tool"),
		device("old-empty", "old-empty", "OFFLINE", 5*time.Hour),
		device("recent-gw", "Quick2API bbbbbbbbbbbbbbbb", "OFFLINE", 10*time.Minute, "tool"),
		device("online-gw", "Quick2API cccccccccccccccc", "ONLINE", 3*time.Hour, "tool"),
		device("official", "device", "OFFLINE", 100*time.Hour, "tool"),
		device("named-with-tools", "named-with-tools", "OFFLINE", 5*time.Hour, "tool"),
		device("other", "My laptop", "OFFLINE", 100*time.Hour),
		device("dormant-gw", "Quick2API dddddddddddddddd", "OFFLINE", 3*time.Hour, "tool"),
		device("live-gw", "Quick2API eeeeeeeeeeeeeeee", "OFFLINE", 3*time.Hour, "tool"),
		device("pooled-gw", "Quick2API ffffffffffffffff", "OFFLINE", 3*time.Hour, "tool"),
		device("spare-gw", "Quick2API 0000000000000000", "OFFLINE", 3*time.Hour, "tool"),
	}
	manager.dormantMu.Lock()
	manager.dormant["k"] = &dormantSession{outpost: "dormant-gw"}
	manager.dormantMu.Unlock()
	manager.liveMu.Lock()
	manager.live[&conversation{outpost: "live-gw"}] = struct{}{}
	manager.liveMu.Unlock()
	manager.sessionsMu.Lock()
	manager.sessions["k"] = &sessionEntry{conv: &conversation{outpost: "pooled-gw"}}
	manager.sessionsMu.Unlock()
	manager.warm.mu.Lock()
	manager.warm.spares = map[string]*warmSpare{"a1": {conv: &conversation{outpost: "spare-gw"}}}
	manager.warm.mu.Unlock()
	// The manager's own cleanup closes whatever it still holds; these
	// stand-ins have no sockets to close.
	t.Cleanup(func() {
		manager.dormantMu.Lock()
		clear(manager.dormant)
		manager.dormantMu.Unlock()
		manager.liveMu.Lock()
		clear(manager.live)
		manager.liveMu.Unlock()
		manager.sessionsMu.Lock()
		clear(manager.sessions)
		manager.sessionsMu.Unlock()
		manager.warm.mu.Lock()
		clear(manager.warm.spares)
		manager.warm.mu.Unlock()
	})

	report, err := manager.cleanOutposts(context.Background(), "a1")
	if err != nil {
		t.Fatal(err)
	}
	want := outpostReport{Listed: 11, Removable: 2, Gateway: 1, Empty: 1, Removed: 2}
	if report != want {
		t.Fatalf("report = %+v, want %+v", report, want)
	}
	if got := gateway.removed(); !slices.Equal(got, []string{"old-empty", "old-gw"}) {
		t.Fatalf("removed %v, want only old-empty and old-gw", got)
	}
}

// Records on later pages are found too, and nothing else goes.
func TestCleanOutpostsReadsEveryPage(t *testing.T) {
	fastOutposts(t)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	for i := range 250 {
		switch i {
		case 5, 105, 249:
			gateway.devices = append(gateway.devices, device(fmt.Sprintf("gw-%d", i), "Quick2API 1111111111111111", "OFFLINE", 3*time.Hour, "tool"))
		default:
			gateway.devices = append(gateway.devices, device(fmt.Sprintf("keep-%d", i), "device", "OFFLINE", 3*time.Hour, "tool"))
		}
	}
	report, err := manager.cleanOutposts(context.Background(), "a1")
	if err != nil {
		t.Fatal(err)
	}
	if report.Listed != 250 || report.Removed != 3 || report.Stopped != "" {
		t.Fatalf("report = %+v, want 250 listed and 3 removed", report)
	}
	if got := gateway.removed(); !slices.Equal(got, []string{"gw-105", "gw-249", "gw-5"}) {
		t.Fatalf("removed %v", got)
	}
}

// A throttled removal is retried after a pause, never skipped.
func TestCleanOutpostsRetriesThrottledRemovals(t *testing.T) {
	fastOutposts(t)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	for i := range 3 {
		gateway.devices = append(gateway.devices, device(fmt.Sprintf("gw-%d", i), "Quick2API 2222222222222222", "OFFLINE", 3*time.Hour, "tool"))
	}
	gateway.throttleRemovals = 2
	report, err := manager.cleanOutposts(context.Background(), "a1")
	if err != nil {
		t.Fatal(err)
	}
	if report.Removed != 3 || report.Failed != 0 || report.Stopped != "" {
		t.Fatalf("report = %+v, want all 3 removed after the retries", report)
	}
}

// A sweep that keeps being throttled ends instead of hammering the account.
func TestCleanOutpostsStopsWhenThrottled(t *testing.T) {
	fastOutposts(t)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	for i := range 2 {
		gateway.devices = append(gateway.devices, device(fmt.Sprintf("gw-%d", i), "Quick2API 3333333333333333", "OFFLINE", 3*time.Hour, "tool"))
	}
	gateway.throttleRemovals = 1000
	report, err := manager.cleanOutposts(context.Background(), "a1")
	if err != nil {
		t.Fatal(err)
	}
	if report.Stopped != "throttled" || report.Removed != 0 || report.Failed != 0 {
		t.Fatalf("report = %+v, want a throttled stop with nothing removed", report)
	}
	gateway.mu.Lock()
	attempts := 1000 - gateway.throttleRemovals
	gateway.mu.Unlock()
	if attempts != outpostMaxThrottled {
		t.Fatalf("%d removal attempts, want %d", attempts, outpostMaxThrottled)
	}
}

// Removals that keep failing end the sweep too.
func TestCleanOutpostsStopsWhenRemovalsFail(t *testing.T) {
	fastOutposts(t)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	for i := range 15 {
		gateway.devices = append(gateway.devices, device(fmt.Sprintf("gw-%d", i), "Quick2API 4444444444444444", "OFFLINE", 3*time.Hour, "tool"))
	}
	gateway.failUnregisters = 1000
	report, err := manager.cleanOutposts(context.Background(), "a1")
	if err != nil {
		t.Fatal(err)
	}
	if report.Stopped != "failing" || report.Failed != outpostMaxFailed || report.Removed != 0 {
		t.Fatalf("report = %+v, want %d failures then a stop", report, outpostMaxFailed)
	}
}

// Dry-run counts what a sweep would remove and removes nothing.
func TestCleanOutpostsDryRunRemovesNothing(t *testing.T) {
	fastOutposts(t)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.devices = []map[string]any{
		device("gw", "Quick2API 5555555555555555", "OFFLINE", 3*time.Hour, "tool"),
		device("empty", "empty", "OFFLINE", 3*time.Hour),
	}
	manager.SetOutpostCleanupDryRun(true)
	report, err := manager.cleanOutposts(context.Background(), "a1")
	if err != nil {
		t.Fatal(err)
	}
	if report.Removable != 2 || report.Removed != 0 {
		t.Fatalf("report = %+v, want 2 removable and none removed", report)
	}
	if got := gateway.removed(); len(got) != 0 {
		t.Fatalf("dry-run removed %v", got)
	}
}

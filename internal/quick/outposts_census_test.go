package quick

import (
	"context"
	"errors"
	"testing"
	"time"

	"quick2api/internal/auth"
)

// censusDevices is one account's records: two dead ones, and six that stay
// (a recent gateway device, an online one, Quick's own client, someone
// else's, one named after its id but with tools, and a dormant session's).
func censusDevices() []map[string]any {
	return []map[string]any{
		device("old-gw", "Quick2API aaaaaaaaaaaaaaaa", "OFFLINE", 3*time.Hour, "tool"),
		device("old-empty", "old-empty", "OFFLINE", 5*time.Hour),
		device("recent-gw", "Quick2API bbbbbbbbbbbbbbbb", "OFFLINE", 10*time.Minute, "tool"),
		device("online-gw", "Quick2API cccccccccccccccc", "ONLINE", 3*time.Hour, "tool"),
		device("official", "device", "OFFLINE", 100*time.Hour, "tool"),
		device("other", "My laptop", "OFFLINE", 100*time.Hour),
		device("named-with-tools", "named-with-tools", "OFFLINE", 5*time.Hour, "tool"),
		device("dormant-gw", "Quick2API dddddddddddddddd", "OFFLINE", 3*time.Hour, "tool"),
	}
}

func holdDormantDevice(t *testing.T, manager *Manager) {
	t.Helper()
	manager.dormantMu.Lock()
	manager.dormant["k"] = &dormantSession{outpost: "dormant-gw"}
	manager.dormantMu.Unlock()
	t.Cleanup(func() {
		manager.dormantMu.Lock()
		clear(manager.dormant)
		manager.dormantMu.Unlock()
	})
}

func outpostsOf(t *testing.T, manager *Manager) auth.OutpostInfo {
	t.Helper()
	info := manager.store.Statuses()[0].Outposts
	if info == nil {
		t.Fatal("the account status has no device reading")
	}
	got := *info
	if age := time.Since(time.Unix(got.CheckedAt, 0)); age < 0 || age > time.Minute {
		t.Fatalf("checked_at %d is %v old", got.CheckedAt, age)
	}
	got.CheckedAt = 0
	return got
}

// A sweep leaves the console what is left in the account afterwards, split
// by kind, and how many records it removed.
func TestCleanOutpostsRecordsWhatIsLeft(t *testing.T) {
	fastOutposts(t)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.devices = censusDevices()
	holdDormantDevice(t, manager)

	if _, err := manager.cleanOutposts(context.Background(), "a1"); err != nil {
		t.Fatal(err)
	}
	want := auth.OutpostInfo{Total: 6, Online: 1, Gateway: 3, Official: 1, Other: 2, Removed: 2}
	if got := outpostsOf(t, manager); got != want {
		t.Fatalf("reading = %+v, want %+v", got, want)
	}
}

// A dry run leaves every record and says so.
func TestCleanOutpostsDryRunRecordsWhatItWouldRemove(t *testing.T) {
	fastOutposts(t)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.devices = censusDevices()
	holdDormantDevice(t, manager)
	manager.SetOutpostCleanupDryRun(true)

	if _, err := manager.cleanOutposts(context.Background(), "a1"); err != nil {
		t.Fatal(err)
	}
	want := auth.OutpostInfo{Total: 8, Online: 1, Gateway: 4, Empty: 1, Official: 1, Other: 2, Removable: 2, DryRun: true}
	if got := outpostsOf(t, manager); got != want {
		t.Fatalf("reading = %+v, want %+v", got, want)
	}
	if removed := gateway.removed(); len(removed) != 0 {
		t.Fatalf("a dry run removed %v", removed)
	}
}

// A sweep that stops early leaves the records it did not get to counted as
// removable.
func TestCleanOutpostsReadingCountsWhatIsStillToRemove(t *testing.T) {
	fastOutposts(t)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.devices = censusDevices()
	holdDormantDevice(t, manager)
	gateway.throttleRemovals = 1000

	report, err := manager.cleanOutposts(context.Background(), "a1")
	if err != nil || report.Stopped != "throttled" {
		t.Fatalf("report = %+v, err %v; want a throttled stop", report, err)
	}
	want := auth.OutpostInfo{Total: 8, Online: 1, Gateway: 4, Empty: 1, Official: 1, Other: 2, Removable: 2}
	if got := outpostsOf(t, manager); got != want {
		t.Fatalf("reading = %+v, want %+v", got, want)
	}
}

// Reading the records for the console removes nothing, whatever the sweep
// setting.
func TestScanOutpostsOnlyReads(t *testing.T) {
	fastOutposts(t)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.devices = censusDevices()
	holdDormantDevice(t, manager)

	info, err := manager.ScanOutposts(context.Background(), "a1")
	if err != nil {
		t.Fatal(err)
	}
	want := auth.OutpostInfo{Total: 8, Online: 1, Gateway: 4, Empty: 1, Official: 1, Other: 2, Removable: 2}
	info.CheckedAt = 0
	if info != want {
		t.Fatalf("scan = %+v, want %+v", info, want)
	}
	if got := outpostsOf(t, manager); got != want {
		t.Fatalf("status = %+v, want %+v", got, want)
	}
	if removed := gateway.removed(); len(removed) != 0 {
		t.Fatalf("a scan removed %v", removed)
	}
}

// One account is read or cleaned by one caller at a time.
func TestOutpostsAreWorkedOnOnePerAccount(t *testing.T) {
	fastOutposts(t)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.devices = censusDevices()

	release, ok := manager.lockOutposts("a1")
	if !ok {
		t.Fatal("an idle account must lock")
	}
	if _, ok := manager.lockOutposts("a1"); ok {
		t.Fatal("a locked account locked again")
	}
	if _, err := manager.ScanOutposts(context.Background(), "a1"); !errors.Is(err, ErrOutpostsBusy) {
		t.Fatalf("scan while busy: %v", err)
	}
	if _, err := manager.cleanOutposts(context.Background(), "a1"); !errors.Is(err, ErrOutpostsBusy) {
		t.Fatalf("sweep while busy: %v", err)
	}
	if removed := gateway.removed(); len(removed) != 0 {
		t.Fatalf("a busy sweep removed %v", removed)
	}
	release()
	if _, err := manager.ScanOutposts(context.Background(), "a1"); err != nil {
		t.Fatalf("scan after release: %v", err)
	}
}

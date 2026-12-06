package quick

import (
	"slices"
	"testing"
	"time"

	"quick2api/internal/auth"
)

// waitOutpostsIdle waits until nothing holds the account's device records.
func waitOutpostsIdle(t *testing.T, manager *Manager) auth.AccountStatus {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if st := manager.store.Statuses()[0]; !st.OutpostsBusy {
			return st
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the account's device records stayed busy")
	return auth.AccountStatus{}
}

// An admin's cleanup returns at once, works in the background, removes the
// same records the periodic one would, and does so even while the periodic
// one is in dry-run mode: it was asked for by name.
func TestStartOutpostCleanupRemovesInBackgroundEvenInDryRun(t *testing.T) {
	fastOutposts(t)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.devices = censusDevices()
	holdDormantDevice(t, manager)
	manager.SetOutpostCleanupDryRun(true)

	if err := manager.StartOutpostCleanup("a1"); err != nil {
		t.Fatal(err)
	}
	st := waitOutpostsIdle(t, manager)

	if got := gateway.removed(); !slices.Equal(got, []string{"old-empty", "old-gw"}) {
		t.Fatalf("removed %v, want old-empty and old-gw", got)
	}
	want := auth.OutpostInfo{Total: 6, Online: 1, Gateway: 3, Official: 1, Other: 2, Removed: 2}
	if got := outpostsOf(t, manager); got != want {
		t.Fatalf("reading = %+v, want %+v", got, want)
	}
	if st.Outposts == nil || st.Outposts.DryRun {
		t.Fatalf("the reading of a manual cleanup says dry run: %+v", st.Outposts)
	}
}

// One account's records are worked on by one caller at a time, and the
// status says so while they are.
func TestStartOutpostCleanupRefusesWhileBusyAndStatusShowsIt(t *testing.T) {
	fastOutposts(t)
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.devices = censusDevices()
	holdDormantDevice(t, manager)

	if manager.store.Statuses()[0].OutpostsBusy {
		t.Fatal("an idle account reads as busy")
	}
	release, ok := manager.lockOutposts("a1")
	if !ok {
		t.Fatal("an idle account must lock")
	}
	if !manager.store.Statuses()[0].OutpostsBusy {
		t.Fatal("a held account does not read as busy")
	}
	if err := manager.StartOutpostCleanup("a1"); err == nil || err != ErrOutpostsBusy {
		t.Fatalf("start while busy: %v, want ErrOutpostsBusy", err)
	}
	if removed := gateway.removed(); len(removed) != 0 {
		t.Fatalf("a refused cleanup removed %v", removed)
	}
	release()
	if manager.store.Statuses()[0].OutpostsBusy {
		t.Fatal("a released account still reads as busy")
	}
	if err := manager.StartOutpostCleanup("a1"); err != nil {
		t.Fatalf("start after release: %v", err)
	}
	waitOutpostsIdle(t, manager)
}

// The reading follows a long cleanup, so the console shows it shrink while
// the account is still busy.
func TestStartOutpostCleanupReportsProgress(t *testing.T) {
	fastOutposts(t)
	gap, every := outpostGap, outpostNoteEvery
	outpostGap, outpostNoteEvery = 300*time.Millisecond, 0
	t.Cleanup(func() { outpostGap, outpostNoteEvery = gap, every })

	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.devices = append(censusDevices(),
		device("old-gw-2", "Quick2API 1111111111111111", "OFFLINE", 4*time.Hour, "tool"))
	holdDormantDevice(t, manager)

	if err := manager.StartOutpostCleanup("a1"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	sawProgress := false
	for time.Now().Before(deadline) {
		st := manager.store.Statuses()[0]
		if st.OutpostsBusy && st.Outposts != nil && st.Outposts.Removed >= 1 && st.Outposts.Removable >= 1 {
			sawProgress = true
			break
		}
		if !st.OutpostsBusy && st.Outposts != nil && st.Outposts.Removed == 3 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !sawProgress {
		t.Fatalf("never saw a reading with some removed and some left while busy: %+v", manager.store.Statuses()[0].Outposts)
	}
	st := waitOutpostsIdle(t, manager)
	if st.Outposts.Removed != 3 || st.Outposts.Removable != 0 {
		t.Fatalf("final reading = %+v, want 3 removed and none left", st.Outposts)
	}
}

// Closing the manager ends a cleanup that is waiting between removals
// instead of leaving it to run on.
func TestStartOutpostCleanupEndsWhenTheManagerCloses(t *testing.T) {
	fastOutposts(t)
	gap := outpostGap
	outpostGap = time.Hour
	t.Cleanup(func() { outpostGap = gap })

	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.devices = censusDevices()
	holdDormantDevice(t, manager)

	if err := manager.StartOutpostCleanup("a1"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(gateway.removed()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the cleanup never removed a record")
		}
		time.Sleep(5 * time.Millisecond)
	}
	manager.Close()
	waitOutpostsIdle(t, manager)
	if got := len(gateway.removed()); got != 1 {
		t.Fatalf("removed %d records, want the one before the close", got)
	}
}

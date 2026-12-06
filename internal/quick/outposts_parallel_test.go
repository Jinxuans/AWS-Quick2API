package quick

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"quick2api/internal/auth"
)

// poolManager is a manager over accounts p1..pn, each with a tenant of its
// own holding perAccount dead gateway devices, plus (with withOff) a
// disabled account "off" whose tenant also holds dead devices and must stay
// untouched. A removal takes 40 ms; the counter returned records the most
// removals that ever ran at the same moment, across all tenants.
func poolManager(t *testing.T, n, perAccount int, withOff bool) (m *Manager, tenants []*mockGateway, off *mockGateway, peak *atomic.Int32) {
	t.Helper()
	fastOutposts(t)
	var inflight atomic.Int32
	peak = new(atomic.Int32)
	slow := func() {
		now := inflight.Add(1)
		for {
			old := peak.Load()
			if now <= old || peak.CompareAndSwap(old, now) {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
		inflight.Add(-1)
	}
	tenant := func(label string) *mockGateway {
		gw := newMockGateway(t)
		for j := range perAccount {
			gw.devices = append(gw.devices, device(fmt.Sprintf("%s-d%d", label, j), fmt.Sprintf("Quick2API %016d", j), "OFFLINE", 3*time.Hour, "tool"))
		}
		gw.onUnregister = slow
		return gw
	}
	files := make([]string, 0, n+1)
	for i := range n {
		gw := tenant(fmt.Sprintf("p%d", i+1))
		tenants = append(tenants, gw)
		files = append(files, fmt.Sprintf(`{"id":"p%d","tenant_url":%q,"access_token":"at","access_token_expiry":2000000000}`, i+1, gw.srv.URL))
	}
	if withOff {
		off = tenant("off")
		files = append(files, fmt.Sprintf(`{"id":"off","tenant_url":%q,"access_token":"at","access_token_expiry":2000000000,"disabled":true}`, off.srv.URL))
	}
	dir := writeAccountFiles(t, `{"accounts":[`+strings.Join(files, ",")+`]}`)
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	m, err = NewManager(store, "QUICK_WORK_DESKTOP_WINDOWS", true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m, tenants, off, peak
}

// waitPoolIdle waits until no account's device records are held.
func waitPoolIdle(t *testing.T, m *Manager) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		busy := false
		for _, st := range m.store.Statuses() {
			busy = busy || st.OutpostsBusy
		}
		if !busy {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("device records stayed busy")
}

// The periodic sweep cleans several accounts at the same time, never more
// than the setting, skips disabled accounts, and still removes everything.
func TestSweepOutpostsRunsAccountsInParallel(t *testing.T) {
	m, tenants, off, peak := poolManager(t, 6, 3, true)
	m.SetOutpostCleanupWorkers(3)

	m.sweepOutposts(context.Background())

	for i, gw := range tenants {
		if got := len(gw.removed()); got != 3 {
			t.Errorf("account p%d: removed %d records, want 3", i+1, got)
		}
	}
	if got := len(off.removed()); got != 0 {
		t.Errorf("the disabled account lost %d records", got)
	}
	if p := peak.Load(); p < 2 || p > 3 {
		t.Fatalf("most removals at once = %d, want 2 or 3 with three workers", p)
	}
}

// One worker is the old behavior: one account after the other.
func TestSweepOutpostsWithOneWorkerIsSequential(t *testing.T) {
	m, tenants, _, peak := poolManager(t, 3, 2, false)
	m.SetOutpostCleanupWorkers(1)

	m.sweepOutposts(context.Background())

	for i, gw := range tenants {
		if got := len(gw.removed()); got != 2 {
			t.Errorf("account p%d: removed %d records, want 2", i+1, got)
		}
	}
	if p := peak.Load(); p != 1 {
		t.Fatalf("most removals at once = %d, want 1", p)
	}
}

// A cleanup of many accounts from the console claims every account at once
// (so none is cleaned twice), works a few at a time, counts the accounts it
// cannot clean, and gives every claim back.
func TestStartOutpostCleanupsQueuesAccountsAndWorksInParallel(t *testing.T) {
	m, tenants, off, peak := poolManager(t, 5, 2, true)
	m.SetOutpostCleanupWorkers(2)

	got := m.StartOutpostCleanups([]string{"p1", "p2", "p3", "p4", "p5", "off", "ghost"})
	if want := (OutpostCleanupStart{Started: 5, Unusable: 2}); got != want {
		t.Fatalf("start = %+v, want %+v", got, want)
	}
	// Every started account is held, the ones still waiting for a worker too.
	for _, st := range m.store.Statuses() {
		if st.ID != "off" && !st.OutpostsBusy {
			t.Errorf("%s is not marked busy right after the start", st.ID)
		}
	}
	if again := m.StartOutpostCleanups([]string{"p1", "p5"}); again != (OutpostCleanupStart{Busy: 2}) {
		t.Fatalf("second start = %+v, want both accounts busy", again)
	}

	waitPoolIdle(t, m)
	for i, gw := range tenants {
		if n := len(gw.removed()); n != 2 {
			t.Errorf("account p%d: removed %d records, want 2", i+1, n)
		}
	}
	if n := len(off.removed()); n != 0 {
		t.Errorf("the disabled account lost %d records", n)
	}
	if p := peak.Load(); p != 2 {
		t.Fatalf("most removals at once = %d, want exactly the 2 workers", p)
	}
	// The claims are free again.
	if again := m.StartOutpostCleanups([]string{"p1"}); again.Started != 1 {
		t.Fatalf("start after the cleanup = %+v, want it to start", again)
	}
	waitPoolIdle(t, m)
}

// Closing the manager stops the accounts still waiting for a worker and
// gives their claims back instead of leaving them busy for good.
func TestStartOutpostCleanupsEndWhenTheManagerCloses(t *testing.T) {
	m, tenants, _, _ := poolManager(t, 3, 2, false)
	m.SetOutpostCleanupWorkers(1)

	if got := m.StartOutpostCleanups([]string{"p1", "p2", "p3"}); got.Started != 3 {
		t.Fatalf("start = %+v", got)
	}
	m.Close()
	waitPoolIdle(t, m)

	removed := 0
	for _, gw := range tenants {
		removed += len(gw.removed())
	}
	if removed >= 6 {
		t.Fatalf("removed %d of 6 records, want the close to cut the work short", removed)
	}
}

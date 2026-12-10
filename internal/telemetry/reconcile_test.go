package telemetry

import (
	"path/filepath"
	"testing"
)

const testResetsAt = 1_800_000_000

func monthly(at int64, used int) QuotaReading {
	return QuotaReading{At: at, MonthlyUsed: used, MonthlyLimit: 600, MonthlyResetsAt: testResetsAt}
}

func monthlyOf(m *Metrics, account string) ReconcileKind {
	for _, a := range m.Reconcile().Accounts {
		if a.AccountID == account {
			return a.Monthly
		}
	}
	return ReconcileKind{}
}

// A window opens at one reading and closes at the first reading that shows
// more used; the traffic in between, and the units, are what is compared.
func TestReconcileClosesAWindowWhenTheQuotaMoves(t *testing.T) {
	m := NewMetrics()
	m.ObserveQuota("a1", monthly(1000, 100)) // opens the first window
	m.Record(sampleRec("a1", "m1", 1000, 400))
	m.Record(sampleRec("a1", "m1", 2000, 500))
	m.ObserveQuota("a1", monthly(2000, 100)) // nothing moved: still open
	if monthlyOf(m, "a1").Windows != 0 {
		t.Fatal("a reading that shows nothing new closed a window")
	}
	m.Record(sampleRec("a1", "m1", 1000, 400))
	m.ObserveQuota("a1", monthly(3000, 110))

	k := monthlyOf(m, "a1")
	if k.Windows != 1 || k.Units != 10 || k.Requests != 3 || k.Timed != 3 || k.Tokens != 45 {
		t.Fatalf("window = %+v", k)
	}
	// 2700 ms of output and 4000 ms in all, over 10 units.
	if k.OutputSecPerUnit != 0.27 || k.LatencySecPerUnit != 0.4 || k.TokensPerUnit != 4.5 || k.Enough {
		t.Fatalf("ratios = output %.2f latency %.2f tokens %.2f enough %v", k.OutputSecPerUnit, k.LatencySecPerUnit, k.TokensPerUnit, k.Enough)
	}
	if len(k.Models) != 1 || k.Models[0].Model != "m1" || k.Models[0].Units != 10 || k.Models[0].OutputSecPerUnit != 0.27 {
		t.Fatalf("a window one model served alone is that model's: %+v", k.Models)
	}
	if len(k.Recent) != 1 || k.Recent[0].Units != 10 || k.Recent[0].Model != "m1" {
		t.Fatalf("recent = %+v", k.Recent)
	}
}

// Units in a window two models shared cannot be put on either; units with no
// request through the gateway are outside use and stay out of the ratios.
func TestReconcileKeepsMixedAndOutsideWindowsApart(t *testing.T) {
	m := NewMetrics()
	m.ObserveQuota("a1", monthly(1000, 0))
	m.Record(sampleRec("a1", "m1", 1000, 400))
	m.ObserveQuota("a1", monthly(2000, 10)) // m1 alone
	m.Record(sampleRec("a1", "m1", 1000, 400))
	m.Record(sampleRec("a1", "m2", 1000, 400))
	m.ObserveQuota("a1", monthly(3000, 30)) // both models
	m.ObserveQuota("a1", monthly(4000, 45)) // no request at all

	k := monthlyOf(m, "a1")
	if k.Windows != 2 || k.Units != 30 || k.OutsideWindows != 1 || k.OutsideUnits != 15 {
		t.Fatalf("windows = %+v, want 2 with 30 units and 1 outside with 15", k)
	}
	if len(k.Models) != 1 || k.Models[0].Model != "m1" || k.Models[0].Units != 10 {
		t.Fatalf("only the window m1 served alone is its: %+v", k.Models)
	}
	report := m.Reconcile()
	if len(report.Models) != 1 || report.Models[0].Model != "m1" || report.Models[0].Monthly.Accounts != 1 {
		t.Fatalf("model rows = %+v", report.Models)
	}
	if report.Monthly.Windows != 2 || report.Monthly.OutsideUnits != 15 {
		t.Fatalf("summary = %+v", report.Monthly)
	}
}

// A new month, a counter that went down and a reset of the statistics all
// start the comparison over instead of making a window out of them.
func TestReconcileStartsOverWhenTheAllowanceOrTheStatisticsReset(t *testing.T) {
	m := NewMetrics()
	m.ObserveQuota("a1", monthly(1000, 50))
	m.Record(sampleRec("a1", "m1", 1000, 400))

	newMonth := monthly(2000, 5)
	newMonth.MonthlyResetsAt = testResetsAt + 30*86400
	m.ObserveQuota("a1", newMonth) // used went down, and the reset time moved
	if monthlyOf(m, "a1").Windows != 0 {
		t.Fatal("a new month made a window")
	}
	m.Record(sampleRec("a1", "m1", 1000, 400))
	newMonth.At, newMonth.MonthlyUsed = 3000, 15
	m.ObserveQuota("a1", newMonth)
	if k := monthlyOf(m, "a1"); k.Windows != 1 || k.Units != 10 || k.Requests != 1 {
		t.Fatalf("the window after the restart = %+v, want only the traffic since it", k)
	}

	m.Reset()
	if len(m.Reconcile().Accounts) != 0 {
		t.Fatal("a reset left comparison state")
	}
	// The first reading after a reset only opens a window, whatever it shows.
	m.Record(sampleRec("a1", "m1", 1000, 400))
	newMonth.At, newMonth.MonthlyUsed = 4000, 25
	m.ObserveQuota("a1", newMonth)
	if k := monthlyOf(m, "a1"); k.Windows != 0 || k.OutsideWindows != 0 {
		t.Fatalf("the first reading after a reset made a window: %+v", k)
	}
	m.Record(sampleRec("a1", "m1", 1000, 400))
	newMonth.At, newMonth.MonthlyUsed = 5000, 35
	m.ObserveQuota("a1", newMonth)
	if k := monthlyOf(m, "a1"); k.Windows != 1 || k.Units != 10 || k.Requests != 1 {
		t.Fatalf("the window after a reset = %+v, want only the traffic since it", k)
	}
}

// The session counter is followed on its own, and only when it has a limit.
func TestReconcileFollowsTheSessionCounterSeparately(t *testing.T) {
	m := NewMetrics()
	session := func(at int64, used int) QuotaReading {
		return QuotaReading{At: at, SessionUsed: used, SessionLimit: 100, SessionResetsAt: testResetsAt}
	}
	m.ObserveQuota("a1", session(1000, 4))
	m.Record(sampleRec("a1", "m1", 3000, 1000))
	m.ObserveQuota("a1", session(2000, 6))
	for _, a := range m.Reconcile().Accounts {
		if a.Session.Windows != 1 || a.Session.Units != 2 || a.Session.OutputSecPerUnit != 1 || a.Monthly.Windows != 0 {
			t.Fatalf("session = %+v, monthly = %+v", a.Session, a.Monthly)
		}
	}
}

// With enough windows an account's ratio is set against the median of the
// accounts that have enough, and the spreads say which measure is tighter.
func TestReconcileComparesAccountsWithEnoughWindows(t *testing.T) {
	m := NewMetrics()
	for i, ratio := range []int64{2, 4, 6} {
		id := string(rune('a'+i)) + "1"
		used := 0
		m.ObserveQuota(id, monthly(1000, used))
		for w := range int64(ReconcileMinWindows) {
			// 10 units against ratio*10 seconds of output (and the 100 ms before it).
			m.Record(sampleRec(id, "m1", ratio*10_000+100, 100))
			used += 10
			m.ObserveQuota(id, monthly(2000+w, used))
		}
	}
	m.ObserveQuota("lonely", monthly(1000, 0))
	m.Record(sampleRec("lonely", "m1", 90_100, 100))
	m.ObserveQuota("lonely", monthly(2000, 10))

	report := m.Reconcile()
	s := report.Monthly
	if s.Accounts != 4 || s.Enough != 3 || s.Output.Median != 4 || s.Output.P25 != 2 || s.Output.P75 != 6 {
		t.Fatalf("summary = %+v", s)
	}
	want := map[string]float64{"a1": 0.5, "b1": 1, "c1": 1.5}
	for _, a := range report.Accounts {
		switch a.AccountID {
		case "lonely":
			if a.Monthly.Enough || a.Monthly.RatioToMedian != 0 {
				t.Errorf("one window must not be compared: %+v", a.Monthly)
			}
		default:
			if a.Monthly.RatioToMedian != want[a.AccountID] {
				t.Errorf("%s ratio to median = %v, want %v", a.AccountID, a.Monthly.RatioToMedian, want[a.AccountID])
			}
		}
	}
}

// A window that is still open when the process stops goes on after the restart.
func TestReconcileSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	m := NewMetrics()
	m.Record(sampleRec("a1", "m1", 1000, 400)) // before the window opens
	m.ObserveQuota("a1", monthly(1000, 100))
	m.Record(sampleRec("a1", "m1", 2000, 500))
	m.ObserveQuota("a1", monthly(2000, 110))
	m.Record(sampleRec("a1", "m1", 3000, 600)) // in the open window
	if err := m.Save(path); err != nil {
		t.Fatal(err)
	}

	m2 := NewMetrics()
	if _, err := m2.Load(path); err != nil {
		t.Fatal(err)
	}
	if k := monthlyOf(m2, "a1"); k.Windows != 1 || k.Units != 10 || k.Requests != 1 {
		t.Fatalf("closed window lost: %+v", k)
	}
	m2.Record(sampleRec("a1", "m1", 1000, 400))
	m2.ObserveQuota("a1", monthly(5000, 120))
	k := monthlyOf(m2, "a1")
	if k.Windows != 2 || k.Units != 20 || k.Requests != 3 {
		t.Fatalf("after the restart: %+v, want the open window's two requests counted with the new one", k)
	}
}

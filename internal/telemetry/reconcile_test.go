package telemetry

import (
	"math"
	"path/filepath"
	"testing"
)

const testResetsAt = 1_800_000_000

func monthly(at int64, used int) QuotaReading {
	return QuotaReading{At: at, MonthlyUsed: used, MonthlyLimit: 600, MonthlyResetsAt: testResetsAt}
}

// streamLoad is an attempt whose whole monthly prediction is sec seconds of
// reply after the first text (0.5 s per second).
func streamLoad(account, model string, at int64, sec float64) QuotaLoad {
	return QuotaLoad{Account: account, Model: model, At: at, StreamMs: int64(sec * 2000)}
}

func monthlyOf(m *Metrics, account string) ReconcileMonthly {
	for _, a := range m.Reconcile().Accounts {
		if a.AccountID == account {
			return a.Monthly
		}
	}
	return ReconcileMonthly{}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// The two formulas, as the probe fitted them.
func TestQuotaLoadFormulas(t *testing.T) {
	l := QuotaLoad{FirstMs: 1000, StreamMs: 2000, OutputTokens: 1000, CacheReadTokens: 160000, CacheWriteTokens: 12500}
	// 0.75 + 1 + 1 + 1 seconds of agent time.
	if got := l.monthlySec(); !near(got, 3.75) {
		t.Fatalf("monthly = %v s, want 3.75", got)
	}
	// 4.75 + 3.088 + 1.625 weighted seconds; time does not count.
	if got := l.sessionSec(); !near(got, 4.75+160000*1.93e-5+12500*1.30e-4) {
		t.Fatalf("session = %v s", got)
	}
}

// A window opens at one reading and closes at the first reading that shows
// more used; the units are set against what the formula gives the attempts
// in between.
func TestReconcileComparesAWindowWithThePrediction(t *testing.T) {
	m := NewMetrics()
	m.ObserveQuota("a1", monthly(1000, 100)) // opens the first window
	m.RecordQuotaLoad(streamLoad("a1", "m1", 1100, 60))
	m.RecordQuotaLoad(streamLoad("a1", "m1", 1200, 60))
	m.ObserveQuota("a1", monthly(1300, 100)) // nothing moved yet: still open
	if monthlyOf(m, "a1").Windows != 0 {
		t.Fatal("a reading that shows nothing new closed a window")
	}
	m.RecordQuotaLoad(streamLoad("a1", "m1", 1400, 60))
	m.ObserveQuota("a1", monthly(1500, 106))

	k := monthlyOf(m, "a1")
	if k.Windows != 1 || k.Units != 6 || k.Attempts != 3 || k.PredictedUnits != 3 || k.Ratio != 2 || k.Enough {
		t.Fatalf("window = %+v, want 6 units against 3 predicted", k)
	}
	if len(k.Models) != 1 || k.Models[0].Model != "m1" || k.Models[0].Ratio != 2 {
		t.Fatalf("a window one model ran alone is that model's: %+v", k.Models)
	}
	if len(k.Recent) != 1 || k.Recent[0].PredictedUnits != 3 || k.Recent[0].Late {
		t.Fatalf("recent = %+v", k.Recent)
	}
}

// Quick posts monthly use late: a rise soon after the last attempt belongs
// to that traffic. Only a rise with no recent traffic is outside use.
func TestReconcileTellsLateUnitsFromOutsideUse(t *testing.T) {
	m := NewMetrics()
	m.ObserveQuota("a1", monthly(1000, 0))
	m.RecordQuotaLoad(streamLoad("a1", "m1", 1100, 120))
	m.ObserveQuota("a1", monthly(1200, 1)) // the burst's first unit
	m.ObserveQuota("a1", monthly(1500, 2)) // posted late, no attempt since

	k := monthlyOf(m, "a1")
	if k.Windows != 1 || k.Units != 2 || k.LateUnits != 1 || k.OutsideUnits != 0 || k.Ratio != 1 {
		t.Fatalf("late = %+v, want the late unit counted with the burst", k)
	}
	if k.Models[0].Units != 2 || len(k.Recent) != 2 || !k.Recent[1].Late || k.Recent[1].Model != "m1" {
		t.Fatalf("the late unit is the burst model's: models %+v recent %+v", k.Models, k.Recent)
	}

	// Long after the burst an unchanged reading says it is all posted; a
	// rise after that has nothing here to explain it.
	m.ObserveQuota("a1", monthly(3000, 2))
	m.ObserveQuota("a1", monthly(4000, 5))
	k = monthlyOf(m, "a1")
	if k.OutsideWindows != 1 || k.OutsideUnits != 3 || k.LateUnits != 1 || k.Units != 2 {
		t.Fatalf("outside = %+v, want 3 outside units kept out of the ratio", k)
	}
	if s := m.Reconcile().Monthly; s.OutsideUnits != 3 || s.LateUnits != 1 {
		t.Fatalf("summary = %+v", s)
	}
}

// Units in a window two models shared cannot be put on either.
func TestReconcileKeepsMixedWindowsOffTheModels(t *testing.T) {
	m := NewMetrics()
	m.ObserveQuota("a1", monthly(1000, 0))
	m.RecordQuotaLoad(streamLoad("a1", "m1", 1100, 60))
	m.ObserveQuota("a1", monthly(1200, 1)) // m1 alone
	m.RecordQuotaLoad(streamLoad("a1", "m1", 1300, 60))
	m.RecordQuotaLoad(streamLoad("a1", "m2", 1300, 60))
	m.ObserveQuota("a1", monthly(1400, 3)) // both models

	k := monthlyOf(m, "a1")
	if k.Windows != 2 || k.Units != 3 || len(k.Models) != 1 || k.Models[0].Model != "m1" || k.Models[0].Units != 1 {
		t.Fatalf("monthly = %+v", k)
	}
	if rows := m.Reconcile().Models; len(rows) != 1 || rows[0].Model != "m1" || rows[0].Accounts != 1 || rows[0].Ratio != 1 {
		t.Fatalf("model rows = %+v", rows)
	}
}

// A new month starts the comparison over; a reset of the statistics clears it.
func TestReconcileStartsOverOnANewMonthOrAReset(t *testing.T) {
	m := NewMetrics()
	m.ObserveQuota("a1", monthly(1000, 50))
	m.RecordQuotaLoad(streamLoad("a1", "m1", 1100, 60))
	newMonth := monthly(2000, 5)
	newMonth.MonthlyResetsAt = testResetsAt + 30*86400
	m.ObserveQuota("a1", newMonth) // used went down, and the reset time moved
	if k := monthlyOf(m, "a1"); k.Windows != 0 {
		t.Fatalf("a new month made a window: %+v", k)
	}
	m.RecordQuotaLoad(streamLoad("a1", "m1", 2100, 60))
	newMonth.At, newMonth.MonthlyUsed = 2200, 6
	m.ObserveQuota("a1", newMonth)
	if k := monthlyOf(m, "a1"); k.Windows != 1 || k.Attempts != 1 || k.PredictedUnits != 1 {
		t.Fatalf("the window after the new month = %+v, want only the attempt since it", k)
	}

	m.Reset()
	if len(m.Reconcile().Accounts) != 0 {
		t.Fatal("a reset left comparison state")
	}
}

// The session allowance is a five-hour rolling window: each reading is set
// against the formula's sum over the five hours before it, once the gateway
// has counted that long.
func TestReconcileComparesTheSessionWithARollingPrediction(t *testing.T) {
	m := NewMetrics()
	session := func(at int64, used int) QuotaReading {
		return QuotaReading{At: at, SessionUsed: used, SessionLimit: 100}
	}
	heavy := func(at int64) QuotaLoad { // 190 weighted seconds: 1 % on its own
		return QuotaLoad{Account: "a1", Model: "m1", At: at, OutputTokens: 40000}
	}
	m.ObserveQuota("a1", session(1000, 3)) // counting begins
	m.RecordQuotaLoad(heavy(2000))
	m.RecordQuotaLoad(heavy(3000))
	m.ObserveQuota("a1", session(4000, 5))
	a := m.Reconcile().Accounts[0].Session
	if a.Covered || a.Samples != 0 || a.Last == nil || a.Last.PredictedPercent != 2 {
		t.Fatalf("before five hours = %+v: use from before the gateway counted may be in the window", a)
	}

	m.ObserveQuota("a1", session(1000+sessionWindowSec, 2))    // both attempts in the window
	m.ObserveQuota("a1", session(2000+sessionWindowSec+60, 1)) // the first rolled off
	a = m.Reconcile().Accounts[0].Session
	if !a.Covered || a.Samples != 2 || a.UsedPercent != 1.5 || a.PredictedPercent != 1.5 || a.Ratio != 1 {
		t.Fatalf("session = %+v, want 2 samples matching the rolling prediction, 1.5 %% on average", a)
	}
	if len(a.Recent) != 2 || a.Recent[1].PredictedPercent != 1 {
		t.Fatalf("recent = %+v", a.Recent)
	}
	if s := m.Reconcile().Session; s.Accounts != 1 || s.Covered != 1 || s.Samples != 2 || s.UsedPercent != 1.5 || s.Ratio != 1 {
		t.Fatalf("summary = %+v", s)
	}
}

// With enough windows an account's ratio joins the spread; the pool ratio
// covers those accounts only.
func TestReconcileSpreadsTheAccountsWithEnoughWindows(t *testing.T) {
	m := NewMetrics()
	for i, sec := range []float64{120, 60, 40} { // ratios 0.5, 1 and 1.5
		id := string(rune('a'+i)) + "1"
		m.ObserveQuota(id, monthly(1000, 0))
		for w := range int64(ReconcileMinWindows) {
			m.RecordQuotaLoad(streamLoad(id, "m1", 1100+w*100, sec))
			m.ObserveQuota(id, monthly(1150+w*100, int(w)+1))
		}
	}
	m.ObserveQuota("lonely", monthly(1000, 0))
	m.RecordQuotaLoad(streamLoad("lonely", "m1", 1100, 600))
	m.ObserveQuota("lonely", monthly(1200, 1))

	s := m.Reconcile().Monthly
	if s.Accounts != 4 || s.Enough != 3 || s.Spread != (Spread{Median: 1, P25: 0.5, P75: 1.5}) {
		t.Fatalf("summary = %+v", s)
	}
	// The ratio is 9 units against 6 + 3 + 2 predicted: the lonely account's
	// one window stays out of it, but not out of the totals.
	if s.Units != 10 || s.PredictedUnits != 21 || s.Ratio != 0.82 {
		t.Fatalf("pool = %d units, %v predicted, ratio %v", s.Units, s.PredictedUnits, s.Ratio)
	}
	if k := monthlyOf(m, "lonely"); k.Enough || k.Ratio != 0.1 {
		t.Fatalf("lonely = %+v", k)
	}
}

// An open window and the session's history survive a restart.
func TestReconcileSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	m := NewMetrics()
	m.ObserveQuota("a1", monthly(1000, 100))
	m.RecordQuotaLoad(streamLoad("a1", "m1", 1100, 60))
	m.ObserveQuota("a1", monthly(1200, 101))
	m.RecordQuotaLoad(streamLoad("a1", "m1", 1300, 60)) // in the open window
	if err := m.Save(path); err != nil {
		t.Fatal(err)
	}

	m2 := NewMetrics()
	if _, err := m2.Load(path); err != nil {
		t.Fatal(err)
	}
	if k := monthlyOf(m2, "a1"); k.Windows != 1 || k.Units != 1 {
		t.Fatalf("closed window lost: %+v", k)
	}
	m2.RecordQuotaLoad(streamLoad("a1", "m1", 1400, 60))
	m2.ObserveQuota("a1", monthly(1500, 103))
	if k := monthlyOf(m2, "a1"); k.Windows != 2 || k.Units != 3 || k.Attempts != 3 || k.Ratio != 1 {
		t.Fatalf("after the restart: %+v, want the open window's attempt counted with the new one", k)
	}
}

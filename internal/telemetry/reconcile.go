package telemetry

import (
	"math"
	"sort"
)

// Does Quick's quota follow the time the model works?
//
// An account's quota readings (profile/usage) say how much of its monthly and
// session allowance is used. Each time a reading shows more used than the one
// before, the gateway closes a window: the quota units that appeared, and the
// traffic the account served since the window opened. Over many windows the
// ratio "output seconds per quota unit" shows whether the quota tracks the
// output time (about the same ratio on every account and model) or something
// else (token counts, requests), which the same windows also record.
//
// What can mislead:
//   - the allowance moves in steps and a reading lags the traffic, so one
//     window proves nothing; only the totals over several windows mean much;
//   - use of the account outside this gateway (Quick's web app, another
//     gateway) adds units with no traffic here. Windows with units and no
//     requests are counted apart, as outside use, and kept out of the ratios;
//   - a reset of the statistics, or of the allowance (a new month, a new
//     session window), starts the comparison over for that counter.

const (
	// ReconcileMinWindows is how many windows an account needs before its
	// ratio is compared with the other accounts'.
	ReconcileMinWindows = 3
	reconRecentWindows  = 8
	reconMaxModels      = 64
)

// QuotaReading is the part of an account's usage reading the comparison uses.
type QuotaReading struct {
	At              int64
	MonthlyUsed     int
	MonthlyLimit    int
	MonthlyResetsAt int64
	SessionUsed     int
	SessionLimit    int
	SessionResetsAt int64
}

type modelCounters struct {
	Requests  int64 `json:"requests"`
	LatencyMs int64 `json:"latency_ms"`
	OutputMs  int64 `json:"output_ms"`
}

// reconCounters is an account's traffic counted since the statistics began.
type reconCounters struct {
	Requests  int64                    `json:"requests"`
	Timed     int64                    `json:"timed"`
	LatencyMs int64                    `json:"latency_ms"`
	TTFTMs    int64                    `json:"ttft_ms"`
	OutputMs  int64                    `json:"output_ms"`
	Tokens    int64                    `json:"tokens"`
	Models    map[string]modelCounters `json:"models,omitempty"`
}

func (m *Metrics) countersLocked(account string) reconCounters {
	var c reconCounters
	for name, a := range m.byAccountModel[account] {
		c.Requests += a.Requests
		c.Timed += a.Timed
		c.LatencyMs += a.TotalLatencyMs
		c.TTFTMs += a.TTFTMs
		c.OutputMs += a.OutputMs
		c.Tokens += a.InputTokens + a.OutputTokens + a.CacheReadTokens + a.CacheWriteTokens
		if c.Models == nil {
			c.Models = make(map[string]modelCounters, len(m.byAccountModel[account]))
		}
		c.Models[name] = modelCounters{Requests: a.Requests, LatencyMs: a.TotalLatencyMs, OutputMs: a.OutputMs}
	}
	return c
}

// behind reports whether c counts less than base anywhere: the statistics
// were reset or trimmed since base was taken, so the two cannot be compared.
func (c reconCounters) behind(base reconCounters) bool {
	if c.Requests < base.Requests || c.Timed < base.Timed || c.LatencyMs < base.LatencyMs ||
		c.TTFTMs < base.TTFTMs || c.OutputMs < base.OutputMs || c.Tokens < base.Tokens {
		return true
	}
	for name, b := range base.Models {
		cur := c.Models[name]
		if cur.Requests < b.Requests || cur.LatencyMs < b.LatencyMs || cur.OutputMs < b.OutputMs {
			return true
		}
	}
	return false
}

// reconBase is where a window opened: the reading and the traffic counted then.
type reconBase struct {
	At       int64         `json:"at"`
	Epoch    int64         `json:"epoch"`
	Used     int           `json:"used"`
	ResetsAt int64         `json:"resets_at,omitempty"`
	Counters reconCounters `json:"counters"`
}

// reconWindow is one closed window.
type reconWindow struct {
	From      int64 `json:"from"`
	To        int64 `json:"to"`
	Units     int   `json:"units"`
	Requests  int64 `json:"requests"`
	Timed     int64 `json:"timed"`
	LatencyMs int64 `json:"latency_ms"`
	TTFTMs    int64 `json:"ttft_ms"`
	OutputMs  int64 `json:"output_ms"`
	Tokens    int64 `json:"tokens"`
	// Model is set when only one model served requests in the window, which
	// is the only case where the units can be put on a model.
	Model string `json:"model,omitempty"`
}

type reconModelSum struct {
	Windows   int64 `json:"windows"`
	Units     int64 `json:"units"`
	LatencyMs int64 `json:"latency_ms"`
	OutputMs  int64 `json:"output_ms"`
}

// reconSum adds up the closed windows of one account and counter.
type reconSum struct {
	Windows        int64 `json:"windows"`
	Units          int64 `json:"units"`
	Requests       int64 `json:"requests"`
	Timed          int64 `json:"timed"`
	LatencyMs      int64 `json:"latency_ms"`
	TTFTMs         int64 `json:"ttft_ms"`
	OutputMs       int64 `json:"output_ms"`
	Tokens         int64 `json:"tokens"`
	OutsideWindows int64 `json:"outside_windows,omitempty"`
	OutsideUnits   int64 `json:"outside_units,omitempty"`
	// Models holds the windows one model served alone.
	Models map[string]*reconModelSum `json:"models,omitempty"`
	Recent []reconWindow             `json:"recent,omitempty"`
}

func (s *reconSum) add(w reconWindow) {
	if w.Requests == 0 {
		s.OutsideWindows++
		s.OutsideUnits += int64(w.Units)
	} else {
		s.Windows++
		s.Units += int64(w.Units)
		s.Requests += w.Requests
		s.Timed += w.Timed
		s.LatencyMs += w.LatencyMs
		s.TTFTMs += w.TTFTMs
		s.OutputMs += w.OutputMs
		s.Tokens += w.Tokens
		if w.Model != "" {
			ms := s.Models[w.Model]
			if ms == nil && len(s.Models) < reconMaxModels {
				if s.Models == nil {
					s.Models = make(map[string]*reconModelSum)
				}
				ms = &reconModelSum{}
				s.Models[w.Model] = ms
			}
			if ms != nil {
				ms.Windows++
				ms.Units += int64(w.Units)
				ms.LatencyMs += w.LatencyMs
				ms.OutputMs += w.OutputMs
			}
		}
	}
	s.Recent = append(s.Recent, w)
	if len(s.Recent) > reconRecentWindows {
		s.Recent = append([]reconWindow(nil), s.Recent[len(s.Recent)-reconRecentWindows:]...)
	}
}

// reconKind follows one quota counter (monthly or session) of one account.
type reconKind struct {
	Base *reconBase `json:"base,omitempty"`
	Sum  reconSum   `json:"sum"`
}

type accountRecon struct {
	Monthly reconKind `json:"monthly"`
	Session reconKind `json:"session"`
}

func (k *reconKind) observe(at, epoch int64, used int, resetsAt int64, cur reconCounters) {
	b := k.Base
	if b == nil || b.Epoch != epoch || used < b.Used ||
		(resetsAt != 0 && b.ResetsAt != 0 && resetsAt != b.ResetsAt) || cur.behind(b.Counters) {
		// First reading, or the allowance or the statistics started over:
		// there is nothing to compare with yet.
		k.Base = &reconBase{At: at, Epoch: epoch, Used: used, ResetsAt: resetsAt, Counters: cur}
		return
	}
	if used == b.Used {
		// The window stays open; the traffic keeps adding up.
		return
	}
	w := reconWindow{
		From: b.At, To: at, Units: used - b.Used,
		Requests:  cur.Requests - b.Counters.Requests,
		Timed:     cur.Timed - b.Counters.Timed,
		LatencyMs: cur.LatencyMs - b.Counters.LatencyMs,
		TTFTMs:    cur.TTFTMs - b.Counters.TTFTMs,
		OutputMs:  cur.OutputMs - b.Counters.OutputMs,
		Tokens:    cur.Tokens - b.Counters.Tokens,
	}
	served, only := 0, ""
	for name, c := range cur.Models {
		if c.Requests > b.Counters.Models[name].Requests {
			served++
			only = name
		}
	}
	if served == 1 {
		w.Model = only
	}
	k.Sum.add(w)
	k.Base = &reconBase{At: at, Epoch: epoch, Used: used, ResetsAt: resetsAt, Counters: cur}
}

// ObserveQuota feeds the comparison with a quota reading of an account.
func (m *Metrics) ObserveQuota(accountID string, r QuotaReading) {
	if accountID == "" || r.At <= 0 || (r.MonthlyLimit <= 0 && r.SessionLimit <= 0) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.recon[accountID]
	if rec == nil {
		rec = &accountRecon{}
		m.recon[accountID] = rec
	}
	cur := m.countersLocked(accountID)
	epoch := m.since.Unix()
	if r.MonthlyLimit > 0 {
		rec.Monthly.observe(r.At, epoch, r.MonthlyUsed, r.MonthlyResetsAt, cur)
	}
	if r.SessionLimit > 0 {
		rec.Session.observe(r.At, epoch, r.SessionUsed, r.SessionResetsAt, cur)
	}
	m.dirty = true
}

// ---------------------------------------------------------------------------
// The report
// ---------------------------------------------------------------------------

// ReconcileModel is what the windows one model served alone say about it.
type ReconcileModel struct {
	Model            string  `json:"model"`
	Windows          int64   `json:"windows"`
	Units            int64   `json:"units"`
	OutputSec        float64 `json:"output_sec"`
	OutputSecPerUnit float64 `json:"output_sec_per_unit"`
}

// ReconcileWindow is one recent window.
type ReconcileWindow struct {
	From       int64   `json:"from"`
	To         int64   `json:"to"`
	Units      int     `json:"units"`
	Requests   int64   `json:"requests"`
	OutputSec  float64 `json:"output_sec"`
	LatencySec float64 `json:"latency_sec"`
	Model      string  `json:"model,omitempty"`
}

// ReconcileKind compares one quota counter of one account with its traffic.
type ReconcileKind struct {
	// Windows and Units count the windows with traffic in them; Outside* the
	// ones the quota moved in with no request through this gateway.
	Windows        int64 `json:"windows"`
	Units          int64 `json:"units"`
	OutsideWindows int64 `json:"outside_windows"`
	OutsideUnits   int64 `json:"outside_units"`
	Requests       int64 `json:"requests"`
	// Timed is how many of the requests had a first output, and so an output time.
	Timed             int64   `json:"timed"`
	OutputSec         float64 `json:"output_sec"`
	LatencySec        float64 `json:"latency_sec"`
	Tokens            int64   `json:"tokens"`
	OutputSecPerUnit  float64 `json:"output_sec_per_unit"`
	LatencySecPerUnit float64 `json:"latency_sec_per_unit"`
	TokensPerUnit     float64 `json:"tokens_per_unit"`
	// Enough is set when there are ReconcileMinWindows windows; only then is
	// the ratio compared with the other accounts' (RatioToMedian).
	Enough        bool              `json:"enough"`
	RatioToMedian float64           `json:"ratio_to_median,omitempty"`
	Models        []ReconcileModel  `json:"models,omitempty"`
	Recent        []ReconcileWindow `json:"recent,omitempty"`
}

// ReconcileAccount is one account's comparison.
type ReconcileAccount struct {
	AccountID string        `json:"account_id"`
	Monthly   ReconcileKind `json:"monthly"`
	Session   ReconcileKind `json:"session"`
}

// Spread is the middle half of a ratio over accounts, and its median: the
// tighter it is, the better that measure explains the quota.
type Spread struct {
	Median float64 `json:"median"`
	P25    float64 `json:"p25"`
	P75    float64 `json:"p75"`
}

// ReconcileSummary describes one quota counter over all accounts.
type ReconcileSummary struct {
	Accounts       int     `json:"accounts"`
	Enough         int     `json:"enough"`
	Windows        int64   `json:"windows"`
	Units          int64   `json:"units"`
	OutsideWindows int64   `json:"outside_windows"`
	OutsideUnits   int64   `json:"outside_units"`
	Output         Spread  `json:"output"`
	Latency        Spread  `json:"latency"`
	Tokens         Spread  `json:"tokens"`
	OutputSec      float64 `json:"output_sec"`
	OutputPerUnit  float64 `json:"output_sec_per_unit"`
}

// ReconcileModelKind is what the windows served by one model alone say about
// a counter, over all accounts.
type ReconcileModelKind struct {
	Accounts          int     `json:"accounts"`
	Windows           int64   `json:"windows"`
	Units             int64   `json:"units"`
	OutputSecPerUnit  float64 `json:"output_sec_per_unit"`
	LatencySecPerUnit float64 `json:"latency_sec_per_unit"`
}

// ReconcileModelRow is one model's two counters.
type ReconcileModelRow struct {
	Model   string             `json:"model"`
	Monthly ReconcileModelKind `json:"monthly"`
	Session ReconcileModelKind `json:"session"`
}

// ReconcileReport is GET /admin/usage/reconcile, before the server names the accounts.
type ReconcileReport struct {
	CountingSince int64               `json:"counting_since"`
	MinWindows    int                 `json:"min_windows"`
	Monthly       ReconcileSummary    `json:"monthly"`
	Session       ReconcileSummary    `json:"session"`
	Accounts      []ReconcileAccount  `json:"accounts"`
	Models        []ReconcileModelRow `json:"models"`
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func secOf(ms int64) float64 { return round2(float64(ms) / 1000) }

func perUnit(v float64, units int64) float64 {
	if units <= 0 {
		return 0
	}
	return round2(v / float64(units))
}

func (k *reconKind) report() ReconcileKind {
	s := &k.Sum
	r := ReconcileKind{
		Windows: s.Windows, Units: s.Units, OutsideWindows: s.OutsideWindows, OutsideUnits: s.OutsideUnits,
		Requests: s.Requests, Timed: s.Timed,
		OutputSec: secOf(s.OutputMs), LatencySec: secOf(s.LatencyMs), Tokens: s.Tokens,
		OutputSecPerUnit:  perUnit(float64(s.OutputMs)/1000, s.Units),
		LatencySecPerUnit: perUnit(float64(s.LatencyMs)/1000, s.Units),
		TokensPerUnit:     perUnit(float64(s.Tokens), s.Units),
		Enough:            s.Windows >= ReconcileMinWindows,
	}
	for name, ms := range s.Models {
		r.Models = append(r.Models, ReconcileModel{
			Model: name, Windows: ms.Windows, Units: ms.Units,
			OutputSec: secOf(ms.OutputMs), OutputSecPerUnit: perUnit(float64(ms.OutputMs)/1000, ms.Units),
		})
	}
	sort.Slice(r.Models, func(i, j int) bool {
		if r.Models[i].Units != r.Models[j].Units {
			return r.Models[i].Units > r.Models[j].Units
		}
		return r.Models[i].Model < r.Models[j].Model
	})
	for _, w := range s.Recent {
		r.Recent = append(r.Recent, ReconcileWindow{
			From: w.From, To: w.To, Units: w.Units, Requests: w.Requests,
			OutputSec: secOf(w.OutputMs), LatencySec: secOf(w.LatencyMs), Model: w.Model,
		})
	}
	return r
}

func spreadOf(vals []float64) Spread {
	if len(vals) == 0 {
		return Spread{}
	}
	sort.Float64s(vals)
	rank := func(p float64) float64 {
		i := int(math.Ceil(p*float64(len(vals)))) - 1
		return vals[min(max(i, 0), len(vals)-1)]
	}
	median := vals[len(vals)/2]
	if len(vals)%2 == 0 {
		median = (vals[len(vals)/2-1] + vals[len(vals)/2]) / 2
	}
	return Spread{Median: round2(median), P25: round2(rank(0.25)), P75: round2(rank(0.75))}
}

// summarize describes one counter over the accounts, and sets each account's
// ratio to the median of the accounts that have enough windows.
func summarize(accounts []ReconcileAccount, pick func(*ReconcileAccount) *ReconcileKind) ReconcileSummary {
	var sum ReconcileSummary
	var out, lat, tok []float64
	var outputMs float64
	for i := range accounts {
		k := pick(&accounts[i])
		if k.Windows == 0 && k.OutsideWindows == 0 {
			continue
		}
		sum.Accounts++
		sum.Windows += k.Windows
		sum.Units += k.Units
		sum.OutsideWindows += k.OutsideWindows
		sum.OutsideUnits += k.OutsideUnits
		outputMs += k.OutputSec
		if k.Enough && k.Units > 0 {
			sum.Enough++
			if k.OutputSecPerUnit > 0 {
				out = append(out, k.OutputSecPerUnit)
			}
			if k.LatencySecPerUnit > 0 {
				lat = append(lat, k.LatencySecPerUnit)
			}
			if k.TokensPerUnit > 0 {
				tok = append(tok, k.TokensPerUnit)
			}
		}
	}
	sum.Output, sum.Latency, sum.Tokens = spreadOf(out), spreadOf(lat), spreadOf(tok)
	sum.OutputSec = round2(outputMs)
	sum.OutputPerUnit = perUnit(outputMs, sum.Units)
	if sum.Output.Median > 0 {
		for i := range accounts {
			if k := pick(&accounts[i]); k.Enough && k.OutputSecPerUnit > 0 {
				k.RatioToMedian = round2(k.OutputSecPerUnit / sum.Output.Median)
			}
		}
	}
	return sum
}

// Reconcile compares every account's quota counters with its traffic.
func (m *Metrics) Reconcile() ReconcileReport {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rep := ReconcileReport{CountingSince: m.since.Unix(), MinWindows: ReconcileMinWindows}
	type pool struct {
		accounts            int
		windows, units      int64
		outputMs, latencyMs int64
	}
	pools := map[string]*[2]pool{}
	for id, rec := range m.recon {
		acct := ReconcileAccount{AccountID: id, Monthly: rec.Monthly.report(), Session: rec.Session.report()}
		if acct.Monthly.Windows+acct.Monthly.OutsideWindows+acct.Session.Windows+acct.Session.OutsideWindows == 0 {
			continue
		}
		rep.Accounts = append(rep.Accounts, acct)
		for c, k := range [2]*reconKind{&rec.Monthly, &rec.Session} {
			for name, ms := range k.Sum.Models {
				p := pools[name]
				if p == nil {
					p = new([2]pool)
					pools[name] = p
				}
				p[c].accounts++
				p[c].windows += ms.Windows
				p[c].units += ms.Units
				p[c].outputMs += ms.OutputMs
				p[c].latencyMs += ms.LatencyMs
			}
		}
	}
	sort.Slice(rep.Accounts, func(i, j int) bool { return rep.Accounts[i].AccountID < rep.Accounts[j].AccountID })
	rep.Monthly = summarize(rep.Accounts, func(a *ReconcileAccount) *ReconcileKind { return &a.Monthly })
	rep.Session = summarize(rep.Accounts, func(a *ReconcileAccount) *ReconcileKind { return &a.Session })
	for name, p := range pools {
		kind := func(c pool) ReconcileModelKind {
			return ReconcileModelKind{
				Accounts: c.accounts, Windows: c.windows, Units: c.units,
				OutputSecPerUnit:  perUnit(float64(c.outputMs)/1000, c.units),
				LatencySecPerUnit: perUnit(float64(c.latencyMs)/1000, c.units),
			}
		}
		rep.Models = append(rep.Models, ReconcileModelRow{Model: name, Monthly: kind(p[0]), Session: kind(p[1])})
	}
	sort.Slice(rep.Models, func(i, j int) bool {
		a, b := rep.Models[i], rep.Models[j]
		if a.Monthly.Units+a.Session.Units != b.Monthly.Units+b.Session.Units {
			return a.Monthly.Units+a.Session.Units > b.Monthly.Units+b.Session.Units
		}
		return a.Model < b.Model
	})
	return rep
}

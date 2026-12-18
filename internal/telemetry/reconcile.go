package telemetry

import (
	"math"
	"sort"
	"time"
)

// Does Quick's quota follow what the gateway sent it?
//
// A probe of trial accounts fitted two formulas to their quota readings
// (profile/usage). Both are counted per attempt, on the account that ran it:
//
//   - monthly agent minutes, a running total for the month: 0.75 s per second
//     until the first reply text (thinking included), 0.5 s per second of the
//     rest of the reply, plus one second per 160,000 cache-read tokens and
//     per 12,500 cache-write tokens; one unit is 60 s;
//   - the session allowance, in percent of a five-hour rolling window: 0.00475 s
//     per output token, 1.93e-5 s per cache-read token and 1.30e-4 s per
//     cache-write token; 1 % is 180 s, and use rolls off five hours later.
//
// The monthly comparison works in windows: each time a reading shows more
// used than the one before, the units that appeared are set against what the
// formula predicts for the attempts since. The session one compares every
// reading with the formula's sum over the five hours before it.
//
// What can mislead:
//   - Quick posts monthly use minutes late and in batches. A rise with no
//     attempt in its window, after a reading taken soon after the account's
//     last attempt, is that traffic's late posting (late units), not use
//     outside the gateway;
//   - other use of the account (Quick's web app, another gateway) raises the
//     readings with nothing predicted here: a rise in a window with no
//     attempt and no recent traffic before it is outside use, kept out of the
//     ratios;
//   - a reply Quick kept running after the gateway gave up on it is billed
//     in full but predicted only as far as the gateway saw it;
//   - the coefficients come from one probe and the gateway times an attempt
//     from its own side, so a ratio near 1 is what to expect, not exactly 1.

const (
	// ReconcileMinWindows is how many windows (or session samples) an account
	// needs before its ratio counts toward the spread over accounts.
	ReconcileMinWindows = 3
	reconRecentWindows  = 8
	reconMaxModels      = 64
	// reconLateSec is how soon after the account's last attempt a reading
	// may still miss part of that attempt's use.
	reconLateSec = 15 * 60
	// sessionWindowSec is the session allowance's rolling window.
	sessionWindowSec = 5 * 3600
	// sessionBucketSec is the resolution of the predicted session use.
	sessionBucketSec = 60
)

// The fitted coefficients (see the top of the file).
const (
	monthlyFirstWeight        = 0.75
	monthlyStreamWeight       = 0.5
	monthlyCacheReadPerSec    = 160000.0
	monthlyCacheWritePerSec   = 12500.0
	monthlySecPerUnit         = 60.0
	sessionOutputSecPerToken  = 0.00475
	sessionCacheReadSecToken  = 1.93e-5
	sessionCacheWriteSecToken = 1.30e-4
	sessionSecPerPercent      = 180.0
)

// QuotaLoad is what one attempt asked of the account that ran it. FirstMs
// runs from the attempt's start to its first reply text, or to its end when
// it had none; StreamMs from there to the end.
type QuotaLoad struct {
	Account          string `json:"account"`
	Model            string `json:"model,omitempty"`
	At               int64  `json:"at"`
	FirstMs          int64  `json:"first_ms"`
	StreamMs         int64  `json:"stream_ms,omitempty"`
	OutputTokens     int64  `json:"output_tokens,omitempty"`
	CacheReadTokens  int64  `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64  `json:"cache_write_tokens,omitempty"`
}

func (l QuotaLoad) monthlySec() float64 {
	return monthlyFirstWeight*float64(l.FirstMs)/1000 + monthlyStreamWeight*float64(l.StreamMs)/1000 +
		float64(l.CacheReadTokens)/monthlyCacheReadPerSec + float64(l.CacheWriteTokens)/monthlyCacheWritePerSec
}

func (l QuotaLoad) sessionSec() float64 {
	return sessionOutputSecPerToken*float64(l.OutputTokens) + sessionCacheReadSecToken*float64(l.CacheReadTokens) +
		sessionCacheWriteSecToken*float64(l.CacheWriteTokens)
}

// QuotaReading is the part of an account's usage reading the comparison uses.
type QuotaReading struct {
	At              int64
	MonthlyUsed     int
	MonthlyLimit    int
	MonthlyResetsAt int64
	SessionUsed     int
	SessionLimit    int
}

// reconLoad is what an account's attempts asked of its monthly quota since
// the comparison began.
type reconLoad struct {
	Attempts   int64   `json:"attempts"`
	MonthlySec float64 `json:"monthly_sec"`
	// LastAt is when the latest attempt ended.
	LastAt int64 `json:"last_at,omitempty"`
	// Models counts the attempts by model.
	Models map[string]int64 `json:"models,omitempty"`
}

func (l reconLoad) clone() reconLoad {
	c := l
	c.Models = make(map[string]int64, len(l.Models))
	for name, n := range l.Models {
		c.Models[name] = n
	}
	return c
}

// reconBase is where a monthly window opened.
type reconBase struct {
	At       int64     `json:"at"`
	Used     int       `json:"used"`
	ResetsAt int64     `json:"resets_at,omitempty"`
	Load     reconLoad `json:"load"`
}

// reconWindow is one closed monthly window.
type reconWindow struct {
	From         int64   `json:"from"`
	To           int64   `json:"to"`
	Units        int     `json:"units"`
	Attempts     int64   `json:"attempts"`
	PredictedSec float64 `json:"predicted_sec"`
	// Model is set when one model ran every attempt in the window, the only
	// case where the units can be put on a model; a late window takes the
	// model of the window before it.
	Model string `json:"model,omitempty"`
	Late  bool   `json:"late,omitempty"`
}

type reconModelSum struct {
	Windows      int64   `json:"windows"`
	Units        int64   `json:"units"`
	PredictedSec float64 `json:"predicted_sec"`
}

// monthlySum adds up an account's closed monthly windows.
type monthlySum struct {
	Windows        int64                     `json:"windows"`
	Units          int64                     `json:"units"`
	LateUnits      int64                     `json:"late_units,omitempty"`
	OutsideWindows int64                     `json:"outside_windows,omitempty"`
	OutsideUnits   int64                     `json:"outside_units,omitempty"`
	Attempts       int64                     `json:"attempts"`
	PredictedSec   float64                   `json:"predicted_sec"`
	Models         map[string]*reconModelSum `json:"models,omitempty"`
	Recent         []reconWindow             `json:"recent,omitempty"`
}

func (s *monthlySum) model(name string) *reconModelSum {
	ms := s.Models[name]
	if ms == nil && len(s.Models) < reconMaxModels {
		if s.Models == nil {
			s.Models = make(map[string]*reconModelSum)
		}
		ms = &reconModelSum{}
		s.Models[name] = ms
	}
	return ms
}

func (s *monthlySum) add(w reconWindow) {
	switch {
	case w.Late:
		// The traffic is the previous window's; so are the units.
		s.Units += int64(w.Units)
		s.LateUnits += int64(w.Units)
		if w.Model != "" {
			if ms := s.model(w.Model); ms != nil {
				ms.Units += int64(w.Units)
			}
		}
	case w.Attempts == 0:
		s.OutsideWindows++
		s.OutsideUnits += int64(w.Units)
	default:
		s.Windows++
		s.Units += int64(w.Units)
		s.Attempts += w.Attempts
		s.PredictedSec += w.PredictedSec
		if w.Model != "" {
			if ms := s.model(w.Model); ms != nil {
				ms.Windows++
				ms.Units += int64(w.Units)
				ms.PredictedSec += w.PredictedSec
			}
		}
	}
	s.Recent = append(s.Recent, w)
	if len(s.Recent) > reconRecentWindows {
		s.Recent = append([]reconWindow(nil), s.Recent[len(s.Recent)-reconRecentWindows:]...)
	}
}

type monthlyRecon struct {
	Base *reconBase `json:"base,omitempty"`
	Sum  monthlySum `json:"sum"`
}

func (k *monthlyRecon) observe(r QuotaReading, load reconLoad) {
	b := k.Base
	if b == nil || r.MonthlyUsed < b.Used ||
		(r.MonthlyResetsAt != 0 && b.ResetsAt != 0 && r.MonthlyResetsAt != b.ResetsAt) {
		// First reading, or a new month: nothing to compare with yet.
		k.Base = &reconBase{At: r.At, Used: r.MonthlyUsed, ResetsAt: r.MonthlyResetsAt, Load: load.clone()}
		return
	}
	if r.MonthlyUsed == b.Used {
		if load.Attempts == b.Load.Attempts {
			// Nothing ran and nothing moved: whatever came before is posted,
			// so a later rise is judged from this reading.
			b.At = r.At
		}
		// The window stays open; the attempts keep adding up.
		return
	}
	w := reconWindow{
		From: b.At, To: r.At, Units: r.MonthlyUsed - b.Used,
		Attempts:     load.Attempts - b.Load.Attempts,
		PredictedSec: load.MonthlySec - b.Load.MonthlySec,
	}
	if w.Attempts == 0 {
		// The reading that opened the window came soon after the last
		// attempt, so it may have missed part of it.
		if load.LastAt > 0 && b.At-load.LastAt < reconLateSec {
			w.Late = true
			if n := len(k.Sum.Recent); n > 0 && k.Sum.Recent[n-1].To == b.At {
				w.Model = k.Sum.Recent[n-1].Model
			}
		}
	} else {
		ran, only := 0, ""
		for name, n := range load.Models {
			if n > b.Load.Models[name] {
				ran++
				only = name
			}
		}
		if ran == 1 {
			w.Model = only
		}
	}
	k.Sum.add(w)
	k.Base = &reconBase{At: r.At, Used: r.MonthlyUsed, ResetsAt: r.MonthlyResetsAt, Load: load.clone()}
}

type sessionBucket struct {
	Minute int64   `json:"m"`
	Sec    float64 `json:"s"`
}

type sessionSample struct {
	At        int64   `json:"at"`
	Used      float64 `json:"used"`
	Predicted float64 `json:"predicted"`
}

// sessionRecon follows the session allowance of one account. Since is when
// the gateway began counting the account's attempts: a reading compares with
// the prediction only once five hours of them exist.
type sessionRecon struct {
	Since     int64           `json:"since"`
	Buckets   []sessionBucket `json:"buckets,omitempty"`
	Samples   int64           `json:"samples"`
	Used      float64         `json:"used"`
	Predicted float64         `json:"predicted"`
	Last      *sessionSample  `json:"last,omitempty"`
	Recent    []sessionSample `json:"recent,omitempty"`
}

func (s *sessionRecon) prune(at int64) {
	cutoff := at - sessionWindowSec
	drop := 0
	for drop < len(s.Buckets) && s.Buckets[drop].Minute+sessionBucketSec <= cutoff {
		drop++
	}
	if drop > 0 {
		s.Buckets = append([]sessionBucket(nil), s.Buckets[drop:]...)
	}
}

func (s *sessionRecon) add(at int64, sec float64) {
	if sec <= 0 {
		return
	}
	minute := at - at%sessionBucketSec
	if n := len(s.Buckets); n > 0 && s.Buckets[n-1].Minute >= minute {
		// An attempt booked late (a predecessor's tail) joins the newest bucket.
		s.Buckets[n-1].Sec += sec
	} else {
		s.Buckets = append(s.Buckets, sessionBucket{Minute: minute, Sec: sec})
	}
	s.prune(at)
}

// predicted is the session use, in percent, the formula gives for the five
// hours before at. Quick reports whole percent, rounded down.
func (s *sessionRecon) predicted(at int64) float64 {
	sec := 0.0
	for _, b := range s.Buckets {
		if b.Minute+sessionBucketSec > at-sessionWindowSec && b.Minute <= at {
			sec += b.Sec
		}
	}
	return math.Floor(sec / sessionSecPerPercent)
}

func (s *sessionRecon) observe(at int64, used float64) {
	s.prune(at)
	sample := sessionSample{At: at, Used: used, Predicted: s.predicted(at)}
	s.Last = &sample
	if at-s.Since < sessionWindowSec {
		// Use from before the gateway counted may still be in the window.
		return
	}
	s.Samples++
	s.Used += sample.Used
	s.Predicted += sample.Predicted
	s.Recent = append(s.Recent, sample)
	if len(s.Recent) > reconRecentWindows {
		s.Recent = append([]sessionSample(nil), s.Recent[len(s.Recent)-reconRecentWindows:]...)
	}
}

type accountRecon struct {
	Load    reconLoad    `json:"load"`
	Monthly monthlyRecon `json:"monthly"`
	Session sessionRecon `json:"session"`
}

func (m *Metrics) reconLocked(account string, now int64) *accountRecon {
	rec := m.recon[account]
	if rec == nil {
		rec = &accountRecon{Session: sessionRecon{Since: now}}
		m.recon[account] = rec
	}
	return rec
}

// RecordQuotaLoad counts one attempt toward its account's predicted quota use.
func (m *Metrics) RecordQuotaLoad(l QuotaLoad) {
	if l.Account == "" {
		return
	}
	if l.At <= 0 {
		l.At = time.Now().Unix()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.reconLocked(l.Account, l.At)
	rec.Load.Attempts++
	rec.Load.MonthlySec += l.monthlySec()
	rec.Load.LastAt = max(rec.Load.LastAt, l.At)
	if rec.Load.Models == nil {
		rec.Load.Models = make(map[string]int64)
	}
	name := l.Model
	if _, ok := rec.Load.Models[name]; !ok && len(rec.Load.Models) >= reconMaxModels {
		name = otherModel
	}
	rec.Load.Models[name]++
	rec.Session.add(l.At, l.sessionSec())
	m.dirty = true
}

// ObserveQuota feeds the comparison with a quota reading of an account.
func (m *Metrics) ObserveQuota(accountID string, r QuotaReading) {
	if accountID == "" || r.At <= 0 || (r.MonthlyLimit <= 0 && r.SessionLimit <= 0) {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.reconLocked(accountID, r.At)
	if r.MonthlyLimit > 0 {
		rec.Monthly.observe(r, rec.Load)
	}
	if r.SessionLimit > 0 {
		rec.Session.observe(r.At, math.Floor(float64(r.SessionUsed)*100/float64(r.SessionLimit)))
	}
	m.dirty = true
}

// ---------------------------------------------------------------------------
// The report
// ---------------------------------------------------------------------------

// ReconcileModel is what the monthly windows one model ran alone say about it.
type ReconcileModel struct {
	Model          string  `json:"model"`
	Windows        int64   `json:"windows"`
	Units          int64   `json:"units"`
	PredictedUnits float64 `json:"predicted_units"`
	Ratio          float64 `json:"ratio"`
}

// ReconcileWindow is one recent monthly window.
type ReconcileWindow struct {
	From           int64   `json:"from"`
	To             int64   `json:"to"`
	Units          int     `json:"units"`
	Attempts       int64   `json:"attempts"`
	PredictedUnits float64 `json:"predicted_units"`
	Model          string  `json:"model,omitempty"`
	Late           bool    `json:"late,omitempty"`
}

// ReconcileMonthly compares one account's monthly readings with the formula.
type ReconcileMonthly struct {
	// Windows and Units count the windows with attempts in them, Units also
	// the late units; Outside* the rises with no traffic to explain them.
	Windows        int64   `json:"windows"`
	Units          int64   `json:"units"`
	LateUnits      int64   `json:"late_units"`
	OutsideWindows int64   `json:"outside_windows"`
	OutsideUnits   int64   `json:"outside_units"`
	Attempts       int64   `json:"attempts"`
	PredictedUnits float64 `json:"predicted_units"`
	// Ratio is Units over PredictedUnits: about 1 when the account meters
	// the way the formula says.
	Ratio  float64           `json:"ratio"`
	Enough bool              `json:"enough"`
	Models []ReconcileModel  `json:"models"`
	Recent []ReconcileWindow `json:"recent"`
}

// ReconcileSample is one session reading set against the prediction, in percent.
type ReconcileSample struct {
	At               int64   `json:"at"`
	UsedPercent      float64 `json:"used_percent"`
	PredictedPercent float64 `json:"predicted_percent"`
}

// ReconcileSession compares one account's session readings with the
// formula's rolling five hours. UsedPercent and PredictedPercent are the
// means over the compared readings.
type ReconcileSession struct {
	Covered          bool              `json:"covered"`
	CoveredFrom      int64             `json:"covered_from"`
	Samples          int64             `json:"samples"`
	UsedPercent      float64           `json:"used_percent"`
	PredictedPercent float64           `json:"predicted_percent"`
	Ratio            float64           `json:"ratio"`
	Last             *ReconcileSample  `json:"last,omitempty"`
	Recent           []ReconcileSample `json:"recent"`
}

// ReconcileAccount is one account's comparison.
type ReconcileAccount struct {
	AccountID string           `json:"account_id"`
	Monthly   ReconcileMonthly `json:"monthly"`
	Session   ReconcileSession `json:"session"`
}

// Spread is the middle half of the accounts' ratios, and their median.
type Spread struct {
	Median float64 `json:"median"`
	P25    float64 `json:"p25"`
	P75    float64 `json:"p75"`
}

// ReconcileMonthlySummary describes the monthly comparison over all accounts;
// Ratio covers only the accounts with enough windows.
type ReconcileMonthlySummary struct {
	Accounts       int     `json:"accounts"`
	Enough         int     `json:"enough"`
	Windows        int64   `json:"windows"`
	Units          int64   `json:"units"`
	LateUnits      int64   `json:"late_units"`
	OutsideWindows int64   `json:"outside_windows"`
	OutsideUnits   int64   `json:"outside_units"`
	PredictedUnits float64 `json:"predicted_units"`
	Ratio          float64 `json:"ratio"`
	Spread         Spread  `json:"spread"`
}

// ReconcileSessionSummary describes the session comparison over all accounts;
// the percentages are means over every compared reading.
type ReconcileSessionSummary struct {
	Accounts         int     `json:"accounts"`
	Covered          int     `json:"covered"`
	Samples          int64   `json:"samples"`
	UsedPercent      float64 `json:"used_percent"`
	PredictedPercent float64 `json:"predicted_percent"`
	Ratio            float64 `json:"ratio"`
	Spread           Spread  `json:"spread"`
}

// ReconcileModelRow is one model's monthly windows over all accounts.
type ReconcileModelRow struct {
	Model          string  `json:"model"`
	Accounts       int     `json:"accounts"`
	Windows        int64   `json:"windows"`
	Units          int64   `json:"units"`
	PredictedUnits float64 `json:"predicted_units"`
	Ratio          float64 `json:"ratio"`
}

// ReconcileCoefficients are the formulas' numbers, for the console to explain.
type ReconcileCoefficients struct {
	Monthly struct {
		FirstWeight            float64 `json:"first_weight"`
		StreamWeight           float64 `json:"stream_weight"`
		CacheReadTokensPerSec  float64 `json:"cache_read_tokens_per_sec"`
		CacheWriteTokensPerSec float64 `json:"cache_write_tokens_per_sec"`
		SecPerUnit             float64 `json:"sec_per_unit"`
	} `json:"monthly"`
	Session struct {
		OutputSecPerToken     float64 `json:"output_sec_per_token"`
		CacheReadSecPerToken  float64 `json:"cache_read_sec_per_token"`
		CacheWriteSecPerToken float64 `json:"cache_write_sec_per_token"`
		SecPerPercent         float64 `json:"sec_per_percent"`
		WindowHours           float64 `json:"window_hours"`
	} `json:"session"`
}

func coefficients() ReconcileCoefficients {
	var c ReconcileCoefficients
	c.Monthly.FirstWeight = monthlyFirstWeight
	c.Monthly.StreamWeight = monthlyStreamWeight
	c.Monthly.CacheReadTokensPerSec = monthlyCacheReadPerSec
	c.Monthly.CacheWriteTokensPerSec = monthlyCacheWritePerSec
	c.Monthly.SecPerUnit = monthlySecPerUnit
	c.Session.OutputSecPerToken = sessionOutputSecPerToken
	c.Session.CacheReadSecPerToken = sessionCacheReadSecToken
	c.Session.CacheWriteSecPerToken = sessionCacheWriteSecToken
	c.Session.SecPerPercent = sessionSecPerPercent
	c.Session.WindowHours = sessionWindowSec / 3600
	return c
}

// ReconcileReport is GET /admin/usage/reconcile, before the server names the accounts.
type ReconcileReport struct {
	CountingSince int64                   `json:"counting_since"`
	MinWindows    int                     `json:"min_windows"`
	Model         ReconcileCoefficients   `json:"model"`
	Monthly       ReconcileMonthlySummary `json:"monthly"`
	Session       ReconcileSessionSummary `json:"session"`
	Accounts      []ReconcileAccount      `json:"accounts"`
	Models        []ReconcileModelRow     `json:"models"`
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func unitsOf(sec float64) float64 { return round2(sec / monthlySecPerUnit) }

func meanOf(sum float64, n int64) float64 {
	if n <= 0 {
		return 0
	}
	return round2(sum / float64(n))
}

// ratioOf is actual over predicted; 0 when nothing was predicted.
func ratioOf(actual, predicted float64) float64 {
	if predicted <= 0 {
		return 0
	}
	return round2(actual / predicted)
}

func (k *monthlyRecon) report() ReconcileMonthly {
	s := &k.Sum
	r := ReconcileMonthly{
		Windows: s.Windows, Units: s.Units, LateUnits: s.LateUnits,
		OutsideWindows: s.OutsideWindows, OutsideUnits: s.OutsideUnits, Attempts: s.Attempts,
		PredictedUnits: unitsOf(s.PredictedSec),
		Ratio:          ratioOf(float64(s.Units), s.PredictedSec/monthlySecPerUnit),
		Enough:         s.Windows >= ReconcileMinWindows,
		Models:         []ReconcileModel{},
		Recent:         []ReconcileWindow{},
	}
	for name, ms := range s.Models {
		r.Models = append(r.Models, ReconcileModel{
			Model: name, Windows: ms.Windows, Units: ms.Units,
			PredictedUnits: unitsOf(ms.PredictedSec), Ratio: ratioOf(float64(ms.Units), ms.PredictedSec/monthlySecPerUnit),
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
			From: w.From, To: w.To, Units: w.Units, Attempts: w.Attempts,
			PredictedUnits: unitsOf(w.PredictedSec), Model: w.Model, Late: w.Late,
		})
	}
	return r
}

// report says the account is covered once its latest reading came five hours
// after counting began, the point from which readings are compared.
func (s *sessionRecon) report() ReconcileSession {
	r := ReconcileSession{
		Covered: s.Last != nil && s.Last.At-s.Since >= sessionWindowSec, CoveredFrom: s.Since + sessionWindowSec,
		Samples: s.Samples, UsedPercent: meanOf(s.Used, s.Samples), PredictedPercent: meanOf(s.Predicted, s.Samples),
		Ratio:  ratioOf(s.Used, s.Predicted),
		Recent: []ReconcileSample{},
	}
	if s.Last != nil {
		r.Last = &ReconcileSample{At: s.Last.At, UsedPercent: s.Last.Used, PredictedPercent: s.Last.Predicted}
	}
	for _, x := range s.Recent {
		r.Recent = append(r.Recent, ReconcileSample{At: x.At, UsedPercent: x.Used, PredictedPercent: x.Predicted})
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

// Reconcile compares every account's quota readings with the formulas.
func (m *Metrics) Reconcile() ReconcileReport {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rep := ReconcileReport{CountingSince: m.since.Unix(), MinWindows: ReconcileMinWindows, Model: coefficients()}
	type pool struct {
		accounts       int
		windows, units int64
		predictedSec   float64
	}
	pools := map[string]*pool{}
	var monthlyRatios, sessionRatios []float64
	var predictedSec, enoughPredictedSec, enoughUnits, sessionUsed, sessionPredicted float64
	for id, rec := range m.recon {
		acct := ReconcileAccount{AccountID: id, Monthly: rec.Monthly.report(), Session: rec.Session.report()}
		mo, se := acct.Monthly, acct.Session
		hasMonthly := mo.Windows+mo.OutsideWindows > 0 || mo.LateUnits > 0
		if !hasMonthly && se.Last == nil {
			continue
		}
		rep.Accounts = append(rep.Accounts, acct)
		if hasMonthly {
			s := &rep.Monthly
			s.Accounts++
			s.Windows += mo.Windows
			s.Units += mo.Units
			s.LateUnits += mo.LateUnits
			s.OutsideWindows += mo.OutsideWindows
			s.OutsideUnits += mo.OutsideUnits
			predictedSec += rec.Monthly.Sum.PredictedSec
			if mo.Enough && rec.Monthly.Sum.PredictedSec > 0 {
				s.Enough++
				enoughPredictedSec += rec.Monthly.Sum.PredictedSec
				enoughUnits += float64(mo.Units)
				monthlyRatios = append(monthlyRatios, mo.Ratio)
			}
		}
		if se.Last != nil {
			s := &rep.Session
			s.Accounts++
			if se.Covered {
				s.Covered++
			}
			s.Samples += se.Samples
			sessionUsed += rec.Session.Used
			sessionPredicted += rec.Session.Predicted
			if se.Samples >= ReconcileMinWindows && se.PredictedPercent > 0 {
				sessionRatios = append(sessionRatios, se.Ratio)
			}
		}
		for name, ms := range rec.Monthly.Sum.Models {
			p := pools[name]
			if p == nil {
				p = &pool{}
				pools[name] = p
			}
			p.accounts++
			p.windows += ms.Windows
			p.units += ms.Units
			p.predictedSec += ms.PredictedSec
		}
	}
	rep.Monthly.PredictedUnits = unitsOf(predictedSec)
	rep.Monthly.Ratio = ratioOf(enoughUnits, enoughPredictedSec/monthlySecPerUnit)
	rep.Monthly.Spread = spreadOf(monthlyRatios)
	rep.Session.UsedPercent = meanOf(sessionUsed, rep.Session.Samples)
	rep.Session.PredictedPercent = meanOf(sessionPredicted, rep.Session.Samples)
	rep.Session.Ratio = ratioOf(sessionUsed, sessionPredicted)
	rep.Session.Spread = spreadOf(sessionRatios)
	sort.Slice(rep.Accounts, func(i, j int) bool { return rep.Accounts[i].AccountID < rep.Accounts[j].AccountID })
	for name, p := range pools {
		rep.Models = append(rep.Models, ReconcileModelRow{
			Model: name, Accounts: p.accounts, Windows: p.windows, Units: p.units,
			PredictedUnits: unitsOf(p.predictedSec), Ratio: ratioOf(float64(p.units), p.predictedSec/monthlySecPerUnit),
		})
	}
	sort.Slice(rep.Models, func(i, j int) bool {
		if rep.Models[i].Units != rep.Models[j].Units {
			return rep.Models[i].Units > rep.Models[j].Units
		}
		return rep.Models[i].Model < rep.Models[j].Model
	})
	return rep
}

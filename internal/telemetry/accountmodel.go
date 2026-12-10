package telemetry

import (
	"sort"
	"time"
)

// What each account did with each model, and how long the model took.
//
// The time of a request is split where the reply starts: TTFT runs from the
// request to the first output, and the output time from there to the end of
// the reply. Quick's quota may be counted in time the model works, which the
// output time approximates; the console compares the two with the quota
// readings (reconcile.go). A request that produced no output (a refusal, an
// error before the reply) has no split and counts only toward the total.

const (
	// maxModelsPerAccount bounds the model names kept for one account, so a
	// client sending made-up names cannot grow the table without limit.
	maxModelsPerAccount = 64
	otherModel          = "(other)"
)

func (m *Metrics) accountModelLocked(account, model string) *aggState {
	models := m.byAccountModel[account]
	if models == nil {
		models = make(map[string]*aggState)
		m.byAccountModel[account] = models
	}
	a := models[model]
	if a == nil && len(models) >= maxModelsPerAccount {
		model = otherModel
		a = models[model]
	}
	if a == nil {
		a = &aggState{}
		models[model] = a
	}
	return a
}

// recordAccountModelLocked adds a request an account served to its model's row.
func (m *Metrics) recordAccountModelLocked(rec RequestRecord, isSuccess, isRL bool) {
	if m.amSince == 0 {
		m.amSince = time.Now().Unix()
	}
	a := m.accountModelLocked(rec.AccountID, rec.Model)
	a.Requests++
	if isSuccess {
		a.Success++
	} else {
		a.Errors++
	}
	if isRL {
		a.RateLimited++
	}
	a.InputTokens += int64(rec.InputTokens)
	a.OutputTokens += int64(rec.OutputTokens)
	a.CacheReadTokens += int64(rec.CacheReadTokens)
	a.CacheWriteTokens += int64(rec.CacheWriteTokens)
	a.TotalLatencyMs += rec.LatencyMs
	a.CostUSD += rec.CostUSD
	if rec.Stream {
		a.StreamRequests++
	}
	if rec.ToolCalls > 0 {
		a.ToolCallRequests++
	}
	if rec.TTFTMs > 0 && rec.TTFTMs <= rec.LatencyMs {
		a.Timed++
		a.TTFTMs += rec.TTFTMs
		a.OutputMs += rec.LatencyMs - rec.TTFTMs
	}
	if rec.Timestamp > a.LastUsedAt {
		a.LastUsedAt = rec.Timestamp
	}
}

// addAgg adds src's counts to dst.
func addAgg(dst, src *aggState) {
	dst.Requests += src.Requests
	dst.Success += src.Success
	dst.Errors += src.Errors
	dst.RateLimited += src.RateLimited
	dst.InputTokens += src.InputTokens
	dst.OutputTokens += src.OutputTokens
	dst.CacheReadTokens += src.CacheReadTokens
	dst.CacheWriteTokens += src.CacheWriteTokens
	dst.TotalLatencyMs += src.TotalLatencyMs
	dst.CostUSD += src.CostUSD
	dst.StreamRequests += src.StreamRequests
	dst.ToolCallRequests += src.ToolCallRequests
	dst.Timed += src.Timed
	dst.TTFTMs += src.TTFTMs
	dst.OutputMs += src.OutputMs
	dst.LastUsedAt = max(dst.LastUsedAt, src.LastUsedAt)
}

// UseStats is what an account, or an account's use of one model, did.
type UseStats struct {
	Requests         int64 `json:"requests"`
	Success          int64 `json:"success"`
	Errors           int64 `json:"errors"`
	RateLimited      int64 `json:"rate_limited"`
	StreamRequests   int64 `json:"stream_requests"`
	ToolCallRequests int64 `json:"tool_call_requests"`
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
	// CacheHitRatePercent is the share of the prompt read from the cache.
	CacheHitRatePercent float64 `json:"cache_hit_rate_percent"`
	// CostUSD is what the requests cost, when a price is known. The part
	// counted before the breakdown existed (LegacyModel) has none.
	CostUSD float64 `json:"cost_usd"`
	// LatencyMs is the time of all the requests, from the request to the end
	// of the reply.
	LatencyMs    int64 `json:"latency_ms"`
	AvgLatencyMs int64 `json:"avg_latency_ms"`
	// Timed counts the requests that produced output; TTFTMs and OutputMs
	// are the two parts of their time (see the top of this file).
	Timed       int64 `json:"timed"`
	TTFTMs      int64 `json:"ttft_ms"`
	AvgTTFTMs   int64 `json:"avg_ttft_ms"`
	OutputMs    int64 `json:"output_ms"`
	AvgOutputMs int64 `json:"avg_output_ms"`
	LastUsedAt  int64 `json:"last_used_at"`
}

func useStats(a aggState) UseStats {
	prompt := a.InputTokens + a.CacheReadTokens + a.CacheWriteTokens
	return UseStats{
		Requests: a.Requests, Success: a.Success, Errors: a.Errors, RateLimited: a.RateLimited,
		StreamRequests: a.StreamRequests, ToolCallRequests: a.ToolCallRequests,
		InputTokens: a.InputTokens, OutputTokens: a.OutputTokens,
		CacheReadTokens: a.CacheReadTokens, CacheWriteTokens: a.CacheWriteTokens,
		TotalTokens:         prompt + a.OutputTokens,
		CacheHitRatePercent: ratioPercent(a.CacheReadTokens, prompt),
		CostUSD:             roundCost(a.CostUSD),
		LatencyMs:           a.TotalLatencyMs,
		AvgLatencyMs:        safeAvg(a.TotalLatencyMs, a.Requests),
		Timed:               a.Timed, TTFTMs: a.TTFTMs, AvgTTFTMs: safeAvg(a.TTFTMs, a.Timed),
		OutputMs: a.OutputMs, AvgOutputMs: safeAvg(a.OutputMs, a.Timed),
		LastUsedAt: a.LastUsedAt,
	}
}

// LegacyModel stands for what an account did before the breakdown existed.
// Those requests are in the account's totals but their model was not kept, so
// they have no model, no cost and no time split.
const LegacyModel = "(pre-breakdown)"

// ModelUse is one account's use of one model.
type ModelUse struct {
	Model string `json:"model"`
	// Legacy marks the LegacyModel row.
	Legacy bool `json:"legacy,omitempty"`
	UseStats
}

// AccountUse is what one account did, in all and by model.
type AccountUse struct {
	AccountID string `json:"account_id"`
	UseStats
	Models []ModelUse `json:"models"`
}

// legacyShare is what the account's totals hold beyond its model rows: the
// requests counted before the breakdown existed. Each field is clamped at
// zero, so a reset of one side cannot make it negative.
func legacyShare(acct *accountAgg, models aggState) (aggState, bool) {
	rem := aggState{
		Requests:         max(0, acct.requests-models.Requests),
		Success:          max(0, acct.success-models.Success),
		Errors:           max(0, acct.errors-models.Errors),
		RateLimited:      max(0, acct.rateLimited-models.RateLimited),
		InputTokens:      max(0, acct.inputTokens-models.InputTokens),
		OutputTokens:     max(0, acct.outputTokens-models.OutputTokens),
		CacheReadTokens:  max(0, acct.cacheReadTokens-models.CacheReadTokens),
		CacheWriteTokens: max(0, acct.cacheWriteTokens-models.CacheWriteTokens),
		TotalLatencyMs:   max(0, acct.totalLatencyMs-models.TotalLatencyMs),
	}
	return rem, rem.Requests > 0
}

// UsageByAccount lists every account with its use by model, the busiest in
// model output time first. An account's requests from before the breakdown
// existed are one more row (LegacyModel), so its totals match the account's
// totals in Snapshot.
func (m *Metrics) UsageByAccount() []AccountUse {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make(map[string]struct{}, len(m.byAccount)+len(m.byAccountModel))
	for id := range m.byAccount {
		ids[id] = struct{}{}
	}
	for id := range m.byAccountModel {
		ids[id] = struct{}{}
	}
	out := make([]AccountUse, 0, len(ids))
	for id := range ids {
		var total aggState
		models := m.byAccountModel[id]
		uses := make([]ModelUse, 0, len(models)+1)
		for name, a := range models {
			addAgg(&total, a)
			uses = append(uses, ModelUse{Model: name, UseStats: useStats(*a)})
		}
		sort.Slice(uses, func(i, j int) bool {
			if uses[i].OutputMs != uses[j].OutputMs {
				return uses[i].OutputMs > uses[j].OutputMs
			}
			if uses[i].Requests != uses[j].Requests {
				return uses[i].Requests > uses[j].Requests
			}
			return uses[i].Model < uses[j].Model
		})
		if acct := m.byAccount[id]; acct != nil {
			if rem, ok := legacyShare(acct, total); ok {
				addAgg(&total, &rem)
				uses = append(uses, ModelUse{Model: LegacyModel, Legacy: true, UseStats: useStats(rem)})
			}
			total.LastUsedAt = max(total.LastUsedAt, acct.lastUsedAt)
		}
		if total.Requests == 0 {
			continue
		}
		out = append(out, AccountUse{AccountID: id, UseStats: useStats(total), Models: uses})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].OutputMs != out[j].OutputMs {
			return out[i].OutputMs > out[j].OutputMs
		}
		if out[i].Requests != out[j].Requests {
			return out[i].Requests > out[j].Requests
		}
		return out[i].AccountID < out[j].AccountID
	})
	return out
}

// BreakdownSince is when the account-by-model breakdown began: zero until the
// first request is recorded. Statistics saved by a version that did not keep
// it start the breakdown at the first request after the upgrade; what was
// counted before is listed as LegacyModel.
func (m *Metrics) BreakdownSince() int64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.amSince
}

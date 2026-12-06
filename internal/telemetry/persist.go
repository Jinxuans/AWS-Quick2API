package telemetry

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// The statistics live in memory; Save and Load keep them across a restart in
// one JSON file. What is kept is exactly what the console shows: the totals,
// the per-model and per-account aggregates, the hourly buckets of the last 48
// hours and the latest requests. The request log keeps the per-request
// detail; this file keeps what is cheap to read back.

// usageStateVersion is the layout of the usage state file. A file of another
// version is not read, and the next save replaces it.
const usageStateVersion = 1

// hourlyKeep is how long hourly buckets are kept.
const hourlyKeep = 48 * time.Hour

// aggState is modelAgg and accountAgg in a form that can be written: the
// union of their fields (a model has no rate-limited count, an account no
// cost).
type aggState struct {
	Requests         int64   `json:"requests"`
	Success          int64   `json:"success"`
	Errors           int64   `json:"errors"`
	RateLimited      int64   `json:"rate_limited,omitempty"`
	StreamRequests   int64   `json:"stream_requests,omitempty"`
	ToolCallRequests int64   `json:"tool_call_requests,omitempty"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	TotalLatencyMs   int64   `json:"total_latency_ms"`
	CostUSD          float64 `json:"cost_usd,omitempty"`
	ReplyCacheHits   int64   `json:"reply_cache_hits,omitempty"`
	WarmSpareHits    int64   `json:"warm_spare_hits,omitempty"`
	LastUsedAt       int64   `json:"last_used_at,omitempty"`
}

type hourState struct {
	HourUnix         int64 `json:"hour_unix"`
	Requests         int64 `json:"requests"`
	Errors           int64 `json:"errors"`
	InputTokens      int64 `json:"input_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
}

type usageState struct {
	Version          int                 `json:"version"`
	SavedAt          int64               `json:"saved_at"`
	CountingSince    int64               `json:"counting_since"`
	Total            aggState            `json:"total"`
	TotalRateLimited int64               `json:"total_rate_limited"`
	ByModel          map[string]aggState `json:"by_model"`
	ByAccount        map[string]aggState `json:"by_account"`
	Hourly           []hourState         `json:"hourly"`
	Recent           []RequestRecord     `json:"recent"`
}

func (a *modelAgg) state() aggState {
	return aggState{
		Requests: a.requests, Success: a.success, Errors: a.errors,
		StreamRequests: a.streamRequests, ToolCallRequests: a.toolCallRequests,
		InputTokens: a.inputTokens, OutputTokens: a.outputTokens,
		CacheReadTokens: a.cacheReadTokens, CacheWriteTokens: a.cacheWriteTokens,
		TotalLatencyMs: a.totalLatencyMs, CostUSD: a.costUSD,
		ReplyCacheHits: a.replyCacheHits, WarmSpareHits: a.warmSpareHits,
		LastUsedAt: a.lastUsedAt,
	}
}

func (s aggState) model() *modelAgg {
	return &modelAgg{
		requests: s.Requests, success: s.Success, errors: s.Errors,
		streamRequests: s.StreamRequests, toolCallRequests: s.ToolCallRequests,
		inputTokens: s.InputTokens, outputTokens: s.OutputTokens,
		cacheReadTokens: s.CacheReadTokens, cacheWriteTokens: s.CacheWriteTokens,
		totalLatencyMs: s.TotalLatencyMs, costUSD: s.CostUSD,
		replyCacheHits: s.ReplyCacheHits, warmSpareHits: s.WarmSpareHits,
		lastUsedAt: s.LastUsedAt,
	}
}

func (a *accountAgg) state() aggState {
	return aggState{
		Requests: a.requests, Success: a.success, Errors: a.errors, RateLimited: a.rateLimited,
		InputTokens: a.inputTokens, OutputTokens: a.outputTokens,
		CacheReadTokens: a.cacheReadTokens, CacheWriteTokens: a.cacheWriteTokens,
		TotalLatencyMs: a.totalLatencyMs, LastUsedAt: a.lastUsedAt,
	}
}

func (s aggState) account() *accountAgg {
	return &accountAgg{
		requests: s.Requests, success: s.Success, errors: s.Errors, rateLimited: s.RateLimited,
		inputTokens: s.InputTokens, outputTokens: s.OutputTokens,
		cacheReadTokens: s.CacheReadTokens, cacheWriteTokens: s.CacheWriteTokens,
		totalLatencyMs: s.TotalLatencyMs, lastUsedAt: s.LastUsedAt,
	}
}

// Save writes the statistics to path, replacing it atomically. It writes
// nothing when they have not changed since the last save or load. Saves are
// serialized, so a slow earlier one never lands after a later one.
func (m *Metrics) Save(path string) error {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()

	m.mu.Lock()
	if !m.dirty {
		m.mu.Unlock()
		return nil
	}
	st := usageState{
		Version:          usageStateVersion,
		SavedAt:          time.Now().Unix(),
		CountingSince:    m.since.Unix(),
		Total:            m.total.state(),
		TotalRateLimited: m.totalRL,
		ByModel:          make(map[string]aggState, len(m.byModel)),
		ByAccount:        make(map[string]aggState, len(m.byAccount)),
		Hourly:           make([]hourState, 0, len(m.hourly)),
		Recent:           append(make([]RequestRecord, 0, len(m.recent)), m.recent...),
	}
	for name, a := range m.byModel {
		st.ByModel[name] = a.state()
	}
	for id, a := range m.byAccount {
		st.ByAccount[id] = a.state()
	}
	for _, h := range m.hourly {
		st.Hourly = append(st.Hourly, hourState{
			HourUnix: h.hourUnix, Requests: h.requests, Errors: h.errors,
			InputTokens: h.inputTokens, CacheReadTokens: h.cacheReadTokens,
			CacheWriteTokens: h.cacheWriteTokens, OutputTokens: h.outputTokens,
		})
	}
	m.dirty = false
	m.mu.Unlock()

	data, err := json.Marshal(st)
	if err == nil {
		err = writeFileAtomic(path, data)
	}
	if err != nil {
		m.mu.Lock()
		m.dirty = true
		m.mu.Unlock()
		return fmt.Errorf("save usage state: %w", err)
	}
	return nil
}

// Load replaces the statistics with those saved at path. A missing file is
// not an error: loaded is false and nothing changes. A file that cannot be
// read leaves the statistics as they were. Call it before traffic starts.
func (m *Metrics) Load(path string) (loaded bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read usage state: %w", err)
	}
	var st usageState
	if err := json.Unmarshal(data, &st); err != nil {
		return false, fmt.Errorf("parse usage state %s: %w", path, err)
	}
	if st.Version != usageStateVersion {
		return false, fmt.Errorf("usage state %s has version %d, want %d", path, st.Version, usageStateVersion)
	}

	cutoff := time.Now().Truncate(time.Hour).Add(-hourlyKeep).Unix()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.total = *st.Total.model()
	m.totalRL = st.TotalRateLimited
	if st.CountingSince > 0 {
		m.since = time.Unix(st.CountingSince, 0)
	}
	m.byModel = make(map[string]*modelAgg, len(st.ByModel))
	for name, a := range st.ByModel {
		m.byModel[name] = a.model()
	}
	m.byAccount = make(map[string]*accountAgg, len(st.ByAccount))
	for id, a := range st.ByAccount {
		m.byAccount[id] = a.account()
	}
	m.hourly = make(map[int64]*hourAgg, len(st.Hourly))
	for _, h := range st.Hourly {
		if h.HourUnix < cutoff {
			continue
		}
		m.hourly[h.HourUnix] = &hourAgg{
			hourUnix: h.HourUnix, requests: h.Requests, errors: h.Errors,
			inputTokens: h.InputTokens, cacheReadTokens: h.CacheReadTokens,
			cacheWriteTokens: h.CacheWriteTokens, outputTokens: h.OutputTokens,
		}
	}
	recent := st.Recent
	if len(recent) > m.recentMaxCap {
		recent = recent[len(recent)-m.recentMaxCap:]
	}
	m.recent = append(make([]RequestRecord, 0, m.recentMaxCap), recent...)
	m.dirty = false
	return true, nil
}

// DropAccountsExcept forgets the per-account statistics of accounts not in
// keep, so an account that was deleted does not stay in the list for good.
func (m *Metrics) DropAccountsExcept(keep map[string]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id := range m.byAccount {
		if !keep[id] {
			delete(m.byAccount, id)
			m.dirty = true
		}
	}
}

// writeFileAtomic replaces path (0600) without leaving a torn file behind.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

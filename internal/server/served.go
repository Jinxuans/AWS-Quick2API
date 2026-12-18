package server

import (
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"quick2api/internal/quick"
)

// servedModels remembers the model Quick last reported serving for each
// account and agent mode. Every protocol's response names the model that
// served it, but a stream must name it before the turn's usage arrives; a
// mode maps to the same model turn after turn on one account, so the last
// report stands in. Quick may serve a mode with a different model on one
// account than on another (e.g. smart on Sonnet instead of Opus), so one
// account's report must not name another account's stream.
//
// It also keeps a 24-hour count per mode and served model and the last
// reports, so the owner can see what Quick is actually serving and hear when
// one account drifts away from the mode's usual model.
type servedModels struct {
	mu   sync.Mutex
	last map[string]string
	// hours[mode][hour][model] counts the turns of the last 24 hours.
	hours map[string]map[int64]map[string]int
	// recent[mode] holds the last servedTurnsPerMode model names, oldest first.
	recent map[string][]string
	// notified remembers what a mismatch alert was last sent for, so one
	// account (or mode) is reported once per distinct divergence.
	notified map[string]string
	// onMismatch raises served_model_changed; nil drops it.
	onMismatch func(key, message string, details map[string]any)
	// now is the clock; nil means time.Now.
	now func() time.Time
}

// servedTurnsPerMode is the window compared with the 24-hour majority.
const servedTurnsPerMode = 20

func servedKey(accountID, agentMode string) string { return accountID + "|" + agentMode }

// lookup is the model to name when a response starts: the last one Quick
// reported for the account and mode, else the client's model name.
func (m *servedModels) lookup(accountID, agentMode, fallback string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if served := m.last[servedKey(accountID, agentMode)]; served != "" {
		return served
	}
	return fallback
}

func (m *servedModels) record(accountID, agentMode string, usage *quick.TurnUsage) {
	served := servedModel(usage)
	if served == "" {
		return
	}
	now := time.Now()
	if m.now != nil {
		now = m.now()
	}
	m.mu.Lock()
	if m.last == nil {
		m.last = make(map[string]string)
	}
	if m.hours == nil {
		m.hours = make(map[string]map[int64]map[string]int)
	}
	if m.recent == nil {
		m.recent = make(map[string][]string)
	}
	if m.notified == nil {
		m.notified = make(map[string]string)
	}
	m.last[servedKey(accountID, agentMode)] = served

	byHour := m.hours[agentMode]
	if byHour == nil {
		byHour = make(map[int64]map[string]int)
		m.hours[agentMode] = byHour
	}
	hour := now.Truncate(time.Hour).Unix()
	counts := byHour[hour]
	if counts == nil {
		counts = make(map[string]int)
		byHour[hour] = counts
	}
	counts[served]++
	oldest := now.Add(-24 * time.Hour).Truncate(time.Hour).Unix()
	for at := range byHour {
		if at < oldest {
			delete(byHour, at)
		}
	}

	recent := append(m.recent[agentMode], served)
	if len(recent) > servedTurnsPerMode {
		recent = recent[len(recent)-servedTurnsPerMode:]
	}
	m.recent[agentMode] = recent

	majority := m.majorityLocked(agentMode)
	type mismatch struct {
		key, message string
		details      map[string]any
	}
	var events []mismatch
	if len(recent) >= servedTurnsPerMode {
		if recentMajority := majorityOf(recent); recentMajority != majority {
			ev := mismatch{
				key:     "mode:" + agentMode,
				message: "The model served for a mode has drifted from its 24-hour majority.",
				details: map[string]any{"mode": agentMode, "recent": recentMajority, "majority": majority, "turns": servedTurnsPerMode},
			}
			if m.notified[ev.key] != recentMajority+"|"+majority {
				m.notified[ev.key] = recentMajority + "|" + majority
				events = append(events, ev)
			}
		}
	}
	if majority != "" && served != majority {
		key := "account:" + accountID + "|" + agentMode
		if m.notified[key] != served {
			m.notified[key] = served
			events = append(events, mismatch{
				key:     key,
				message: "An account is serving a different model than the majority for this mode.",
				details: map[string]any{"account_id": accountID, "mode": agentMode, "model": served, "majority": majority},
			})
		}
	}
	onMismatch := m.onMismatch
	m.mu.Unlock()

	if onMismatch != nil {
		for _, ev := range events {
			onMismatch(ev.key, ev.message, ev.details)
		}
	}
	for _, ev := range events {
		if strings.HasPrefix(ev.key, "mode:") {
			log.Printf("[served] warning: %s mode=%v recent=%v majority=%v", ev.message, ev.details["mode"], ev.details["recent"], ev.details["majority"])
		}
	}
}

// driftAlerts returns a pool alert for every mode whose recent turns mostly
// name a model different from its 24-hour majority. The console shows these
// without any configuration; the optional webhook receives the same event
// through onMismatch.
func (m *servedModels) driftAlerts() []poolAlert {
	m.mu.Lock()
	defer m.mu.Unlock()
	modes := make([]string, 0, len(m.recent))
	for mode := range m.recent {
		modes = append(modes, mode)
	}
	sort.Strings(modes)
	var alerts []poolAlert
	for _, mode := range modes {
		recent := m.recent[mode]
		if len(recent) < servedTurnsPerMode {
			continue
		}
		majority := m.majorityLocked(mode)
		recentMajority := majorityOf(recent)
		if majority == "" || recentMajority == majority {
			continue
		}
		alerts = append(alerts, poolAlert{
			ID:            "served_model_drift:" + mode,
			Level:         "warning",
			Title:         "模型路由漂移：" + mode,
			Detail:        fmt.Sprintf("最近 %d 轮的多数模型是 %s，24 小时多数是 %s", len(recent), recentMajority, majority),
			Count:         len(recent),
			Mode:          mode,
			RecentModel:   recentMajority,
			MajorityModel: majority,
		})
	}
	return alerts
}

// majorityLocked is the most served model for a mode over 24 hours; ties go
// to the lexicographically first name so the answer is stable.
func (m *servedModels) majorityLocked(agentMode string) string {
	total := make(map[string]int)
	for _, counts := range m.hours[agentMode] {
		for model, n := range counts {
			total[model] += n
		}
	}
	return majorityOfCounts(total)
}

// majorityOf is the most frequent model among the last turns.
func majorityOf(models []string) string {
	counts := make(map[string]int, len(models))
	for _, model := range models {
		counts[model]++
	}
	return majorityOfCounts(counts)
}

func majorityOfCounts(counts map[string]int) string {
	best, bestCount := "", 0
	for model, n := range counts {
		if n > bestCount || n == bestCount && (best == "" || model < best) {
			best, bestCount = model, n
		}
	}
	return best
}

// ServedMode is one mode's served-model counts over the last 24 hours.
type ServedMode struct {
	Mode     string         `json:"mode"`
	Total    int            `json:"total"`
	Majority string         `json:"majority"`
	Models   map[string]int `json:"models"`
}

// ServedAccount is the last model an account reported for one mode.
type ServedAccount struct {
	AccountID string `json:"account_id"`
	Mode      string `json:"mode"`
	Model     string `json:"model"`
}

// ServedSnapshot is what /admin/status reports about served models.
type ServedSnapshot struct {
	Modes    []ServedMode    `json:"modes"`
	Accounts []ServedAccount `json:"accounts"`
}

// snapshot copies the served-model state for the console. Modes are sorted
// by name and accounts by id and mode.
func (m *servedModels) snapshot() ServedSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	// The console reads these as arrays; an empty pool must encode [] rather
	// than null, or a fresh upgrade blanks the overview.
	out := ServedSnapshot{Modes: []ServedMode{}, Accounts: []ServedAccount{}}
	for mode, byHour := range m.hours {
		counts := make(map[string]int)
		total := 0
		for _, models := range byHour {
			for model, n := range models {
				counts[model] += n
				total += n
			}
		}
		out.Modes = append(out.Modes, ServedMode{Mode: mode, Total: total, Majority: majorityOfCounts(counts), Models: counts})
	}
	sort.Slice(out.Modes, func(i, j int) bool { return out.Modes[i].Mode < out.Modes[j].Mode })
	for key, model := range m.last {
		accountID, mode, ok := strings.Cut(key, "|")
		if !ok {
			continue
		}
		out.Accounts = append(out.Accounts, ServedAccount{AccountID: accountID, Mode: mode, Model: model})
	}
	sort.Slice(out.Accounts, func(i, j int) bool {
		if out.Accounts[i].AccountID != out.Accounts[j].AccountID {
			return out.Accounts[i].AccountID < out.Accounts[j].AccountID
		}
		return out.Accounts[i].Mode < out.Accounts[j].Mode
	})
	return out
}

// servedModelID is the model Quick says served the turn, as Quick names it
// (a Bedrock model ID such as us.anthropic.claude-opus-5-5): served_model_id,
// else resolved_model_id, else "". Logs and statistics keep this form.
func servedModelID(usage *quick.TurnUsage) string {
	if usage == nil {
		return ""
	}
	if usage.ServedModelID != "" {
		return usage.ServedModelID
	}
	return usage.ResolvedModelID
}

// servedModel is the served model as a response names it (clientModelName).
func servedModel(usage *quick.TurnUsage) string {
	return clientModelName(servedModelID(usage))
}

// bedrockProfiles are the prefixes of Bedrock's cross-Region inference
// profiles, which pick where the model runs, not which model it is.
var bedrockProfiles = []string{"global.", "us-gov.", "us.", "eu.", "apac.", "jp.", "au.", "ca."}

// bedrockVersion is the version Bedrock appends to a dated model ID
// (anthropic.claude-haiku-4-5-20251001-v1:0).
var bedrockVersion = regexp.MustCompile(`-v\d+(:\d+)?$`)

// clientModelName turns a Bedrock Anthropic model ID into the name
// Anthropic's own API returns (us.anthropic.claude-opus-5-5 → claude-opus-5-5),
// which clients match for context windows and pricing. Any other ID is kept.
func clientModelName(id string) string {
	name := id
	for _, profile := range bedrockProfiles {
		if strings.HasPrefix(name, profile) {
			name = name[len(profile):]
			break
		}
	}
	if !strings.HasPrefix(name, "anthropic.") {
		return id
	}
	return bedrockVersion.ReplaceAllString(strings.TrimPrefix(name, "anthropic."), "")
}

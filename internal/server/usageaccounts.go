package server

import (
	"net/http"
	"sort"
	"strconv"
	"strings"

	"quick2api/internal/auth"
	"quick2api/internal/telemetry"
)

// The usage page's account-by-model view and the quota comparison. Both read
// what telemetry.Metrics keeps (accountmodel.go, reconcile.go) and put the
// account's name next to its ID.

const (
	usageListDefault = 50
	usageListMax     = 500
)

// observeQuota feeds every quota reading the store records into the
// comparison of quota against traffic.
func (s *Server) observeQuota(id string, q auth.QuotaInfo) {
	s.metrics.ObserveQuota(id, telemetry.QuotaReading{
		At:          q.UpdatedAt,
		MonthlyUsed: q.MonthlyUsed, MonthlyLimit: q.MonthlyLimit, MonthlyResetsAt: q.MonthlyResetsAt,
		SessionUsed: q.SessionUsed, SessionLimit: q.SessionLimit,
	})
}

type accountName struct{ email, display string }

func (s *Server) accountNames() map[string]accountName {
	statuses := s.store.Statuses()
	names := make(map[string]accountName, len(statuses))
	for _, st := range statuses {
		names[st.ID] = accountName{email: st.Email, display: st.DisplayName}
	}
	return names
}

// matchesAccount reports whether the request's filter admits the account:
// account_id names one exactly, q is a case-insensitive part of its ID, email
// or name.
func matchesAccount(r *http.Request, id string, n accountName) bool {
	query := r.URL.Query()
	if want := strings.TrimSpace(query.Get("account_id")); want != "" {
		return id == want
	}
	q := strings.ToLower(strings.TrimSpace(query.Get("q")))
	if q == "" {
		return true
	}
	for _, field := range []string{id, n.email, n.display} {
		if strings.Contains(strings.ToLower(field), q) {
			return true
		}
	}
	return false
}

func listLimit(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || n <= 0 {
		return usageListDefault
	}
	return min(n, usageListMax)
}

type accountUseRow struct {
	telemetry.AccountUse
	Email       string `json:"email,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

type accountUseResponse struct {
	CountingSince  int64 `json:"counting_since"`
	BreakdownSince int64 `json:"breakdown_since"`
	// Total is how many accounts match, before the limit.
	Total int `json:"total"`
	// Models lists the models any matching account used, the most used first.
	Models   []string        `json:"models"`
	Accounts []accountUseRow `json:"accounts"`
}

// handleAdminUsageAccounts lists what each account did with each model:
// GET /admin/usage/accounts?q=&account_id=&sort=&limit=. sort is output_ms
// (default), requests, tokens, cost, errors, avg_output_ms or avg_latency_ms.
func (s *Server) handleAdminUsageAccounts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	names := s.accountNames()
	var rows []accountUseRow
	byModel := map[string]int64{}
	for _, use := range s.metrics.UsageByAccount() {
		n := names[use.AccountID]
		if !matchesAccount(r, use.AccountID, n) {
			continue
		}
		for _, m := range use.Models {
			if m.Legacy {
				continue
			}
			byModel[m.Model] += m.OutputMs + m.Requests
		}
		rows = append(rows, accountUseRow{AccountUse: use, Email: n.email, DisplayName: n.display})
	}
	key := func(a accountUseRow) int64 { return a.OutputMs }
	switch r.URL.Query().Get("sort") {
	case "requests":
		key = func(a accountUseRow) int64 { return a.Requests }
	case "tokens":
		key = func(a accountUseRow) int64 { return a.TotalTokens }
	case "errors":
		key = func(a accountUseRow) int64 { return a.Errors }
	case "avg_output_ms":
		key = func(a accountUseRow) int64 { return a.AvgOutputMs }
	case "avg_latency_ms":
		key = func(a accountUseRow) int64 { return a.AvgLatencyMs }
	case "cost":
		// Whole micro-dollars: the sort key is an integer.
		key = func(a accountUseRow) int64 { return int64(a.CostUSD * 1e6) }
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if ki, kj := key(rows[i]), key(rows[j]); ki != kj {
			return ki > kj
		}
		return rows[i].AccountID < rows[j].AccountID
	})
	models := make([]string, 0, len(byModel))
	for name := range byModel {
		models = append(models, name)
	}
	sort.Slice(models, func(i, j int) bool {
		if byModel[models[i]] != byModel[models[j]] {
			return byModel[models[i]] > byModel[models[j]]
		}
		return models[i] < models[j]
	})
	total := len(rows)
	if limit := listLimit(r); len(rows) > limit {
		rows = rows[:limit]
	}
	if rows == nil {
		rows = []accountUseRow{}
	}
	writeJSON(w, http.StatusOK, accountUseResponse{
		CountingSince: s.metrics.Snapshot().CountingSince, BreakdownSince: s.metrics.BreakdownSince(),
		Total: total, Models: models, Accounts: rows,
	})
}

type reconcileRow struct {
	telemetry.ReconcileAccount
	Email       string `json:"email,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

type reconcileResponse struct {
	CountingSince int64                             `json:"counting_since"`
	MinWindows    int                               `json:"min_windows"`
	Model         telemetry.ReconcileCoefficients   `json:"model"`
	Monthly       telemetry.ReconcileMonthlySummary `json:"monthly"`
	Session       telemetry.ReconcileSessionSummary `json:"session"`
	Models        []telemetry.ReconcileModelRow     `json:"models"`
	// Total is how many accounts match, before the limit.
	Total    int            `json:"total"`
	Accounts []reconcileRow `json:"accounts"`
}

// handleAdminUsageReconcile compares each account's quota readings with its
// traffic: GET /admin/usage/reconcile?q=&account_id=&sort=&limit=. The
// summaries and the per-model rows cover every account; q, account_id and
// limit only narrow the account list. sort is units (default, the monthly
// quota units seen), ratio (monthly units over the formula's prediction,
// highest first), windows or outside (quota used with no attempt through this
// gateway to explain it).
func (s *Server) handleAdminUsageReconcile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	report := s.metrics.Reconcile()
	names := s.accountNames()
	var rows []reconcileRow
	for _, a := range report.Accounts {
		n := names[a.AccountID]
		if matchesAccount(r, a.AccountID, n) {
			rows = append(rows, reconcileRow{ReconcileAccount: a, Email: n.email, DisplayName: n.display})
		}
	}
	key := func(a reconcileRow) float64 { return float64(a.Monthly.Units) }
	switch r.URL.Query().Get("sort") {
	case "ratio":
		key = func(a reconcileRow) float64 { return a.Monthly.Ratio }
	case "windows":
		key = func(a reconcileRow) float64 { return float64(a.Monthly.Windows) }
	case "outside":
		key = func(a reconcileRow) float64 { return float64(a.Monthly.OutsideUnits) }
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if ki, kj := key(rows[i]), key(rows[j]); ki != kj {
			return ki > kj
		}
		return rows[i].AccountID < rows[j].AccountID
	})
	total := len(rows)
	if limit := listLimit(r); len(rows) > limit {
		rows = rows[:limit]
	}
	if rows == nil {
		rows = []reconcileRow{}
	}
	if report.Models == nil {
		report.Models = []telemetry.ReconcileModelRow{}
	}
	writeJSON(w, http.StatusOK, reconcileResponse{
		CountingSince: report.CountingSince, MinWindows: report.MinWindows, Model: report.Model,
		Monthly: report.Monthly, Session: report.Session, Models: report.Models,
		Total: total, Accounts: rows,
	})
}

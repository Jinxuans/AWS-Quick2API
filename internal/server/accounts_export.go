package server

import (
	"encoding/csv"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// exportColumns are the CSV columns, in order. Nothing here is a credential:
// AccountStatus carries none, and the export adds none.
var exportColumns = []string{
	"email", "display_name", "state", "region", "provider", "proxy",
	"monthly_used", "monthly_limit", "monthly_percent",
	"session_used", "session_limit", "session_percent",
	"subscription", "cooldown_kind", "cooldown_until", "last_error",
	"access_expires_in_sec", "refresh_expires_in_sec", "has_refresh_token",
	"preload_miss_percent", "trial_ends_utc", "tags", "note", "id",
}

// csvText stops a spreadsheet from running an account-controlled string as a
// formula: display names and error text come from outside.
func csvText(v string) string {
	if v != "" && strings.ContainsRune("=+-@\t\r", rune(v[0])) {
		return "'" + v
	}
	return v
}

func exportRecord(row accountRow) []string {
	var mu, ml, mp, su, sl, sp, sub, trialEnds string
	if q := row.Quota; q != nil {
		mu, ml, mp = strconv.Itoa(q.MonthlyUsed), strconv.Itoa(q.MonthlyLimit), strconv.Itoa(q.MonthlyPercent)
		su, sl, sp = strconv.Itoa(q.SessionUsed), strconv.Itoa(q.SessionLimit), strconv.Itoa(q.SessionPercent)
		sub = strings.Join(nonEmpty(q.SubscriptionType, q.TrialStatus), " ")
		if q.TrialExpiresAt > 0 {
			trialEnds = formatUTC(q.TrialExpiresAt)
		}
	}
	miss := ""
	if row.Preload != nil {
		miss = strconv.Itoa(row.Preload.MissPercent)
	}
	return []string{
		csvText(row.Email), csvText(row.DisplayName), row.State, row.Region, csvText(row.Provider), csvText(row.Proxy),
		mu, ml, mp, su, sl, sp,
		csvText(sub), row.CooldownKind, row.CooldownUntil, csvText(row.LastError),
		strconv.FormatInt(row.AccessExpiresInSec, 10), strconv.FormatInt(row.RefreshExpiresInSec, 10),
		strconv.FormatBool(row.HasRefreshToken), miss, trialEnds,
		csvText(strings.Join(row.Tags, ";")), csvText(row.Note), csvText(row.ID),
	}
}

func nonEmpty(vals ...string) []string {
	var out []string
	for _, v := range vals {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func (s *Server) handleAdminAccountsExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	q := r.URL.Query()
	format := strings.ToLower(q.Get("format"))
	if format == "" {
		format = "csv"
	}
	if format != "csv" && format != "json" {
		writeBadRequest(w, badRequest("format must be csv or json"))
		return
	}
	rows, err := s.selectRows(s.store.Statuses(), filterFromQuery(r), q.Get("sort"), q.Get("order") == "desc", true)
	if err != nil {
		writeBadRequest(w, err)
		return
	}
	name := "quick2api-accounts-" + time.Now().In(s.conf().Location()).Format("20060102-150405") + "." + format
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	if format == "json" {
		if rows == nil {
			rows = []accountRow{}
		}
		writeJSON(w, http.StatusOK, rows)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	// The BOM makes Excel read the file as UTF-8.
	_, _ = w.Write([]byte("\xEF\xBB\xBF"))
	cw := csv.NewWriter(w)
	_ = cw.Write(exportColumns)
	for _, row := range rows {
		_ = cw.Write(exportRecord(row))
	}
	cw.Flush()
}

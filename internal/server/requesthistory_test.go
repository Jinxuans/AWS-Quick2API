package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"quick2api/internal/quick"
	"quick2api/internal/reqhistory"
	"quick2api/internal/telemetry"
)

const historyAdminKey = "sk-test-admin"

// newHistoryServer is a test server with a request history in a temp dir.
func newHistoryServer(t *testing.T) (*Server, *reqhistory.Store, string) {
	t.Helper()
	srv := newTestServer(t)
	dir := filepath.Join(t.TempDir(), "requests")
	h, err := reqhistory.Open(dir, 14)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	srv.SetRequestHistory(h)
	return srv, h, dir
}

type historyBody struct {
	Entries       []telemetry.RequestRecord `json:"entries"`
	NextCursor    string                    `json:"next_cursor"`
	RetentionDays int                       `json:"retention_days"`
	ScanLimited   bool                      `json:"scan_limited"`
}

func getRequests(t *testing.T, srv *Server, query url.Values) (int, historyBody, string) {
	t.Helper()
	path := "/admin/requests"
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	w := serveWith(srv, http.MethodGet, path, bearer(historyAdminKey))
	var body historyBody
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("body %q: %v", w.Body.String(), err)
		}
	}
	return w.Code, body, w.Body.String()
}

// seedHistory adds n requests over the last days, 12 hours apart... newest has
// the highest number: "req-000" is the oldest.
func seedHistory(h *reqhistory.Store, n int, mutate func(i int, rec *telemetry.RequestRecord)) []telemetry.RequestRecord {
	base := time.Now().Add(-time.Duration(n) * 3 * time.Hour)
	var all []telemetry.RequestRecord
	for i := range n {
		rec := telemetry.RequestRecord{
			ID: fmt.Sprintf("req-%03d", i), Timestamp: base.Add(time.Duration(i) * 3 * time.Hour).Unix(),
			Model: "quick-smart", Status: "ok", HTTPStatus: 200, AccountID: "acct-1", InputTokens: 3, OutputTokens: 4,
		}
		if mutate != nil {
			mutate(i, &rec)
		}
		h.Add(rec)
		all = append(all, reqhistory.Normalize(rec, time.Now()))
	}
	h.Flush()
	return all
}

func reversed(in []telemetry.RequestRecord) []telemetry.RequestRecord {
	out := make([]telemetry.RequestRecord, len(in))
	for i, v := range in {
		out[len(in)-1-i] = v
	}
	return out
}

func TestAdminRequestsRequiresAdminAuthLikeMetrics(t *testing.T) {
	srv, _, _ := newHistoryServer(t)
	for _, setup := range []func(*http.Request){nil, bearer("sk-test-secret"), bearer("wrong")} {
		want := serveWith(srv, http.MethodGet, "/admin/metrics", setup)
		got := serveWith(srv, http.MethodGet, "/admin/requests", setup)
		if want.Code != http.StatusUnauthorized || got.Code != want.Code || got.Body.String() != want.Body.String() {
			t.Fatalf("/admin/requests: %d %s, /admin/metrics: %d %s", got.Code, got.Body.String(), want.Code, want.Body.String())
		}
	}
	if w := serveWith(srv, http.MethodGet, "/admin/requests", bearer(historyAdminKey)); w.Code != http.StatusOK {
		t.Fatalf("admin key: %d %s", w.Code, w.Body.String())
	}
}

func TestAdminRequestsOnlyGet(t *testing.T) {
	srv, _, _ := newHistoryServer(t)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		w := serveWith(srv, method, "/admin/requests", bearer(historyAdminKey))
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != http.StatusMethodNotAllowed || body.Error.Code != "method_not_allowed" {
			t.Errorf("%s: %d %s", method, w.Code, w.Body.String())
		}
	}
}

func TestAdminRequestsInvalidCursor(t *testing.T) {
	srv, _, _ := newHistoryServer(t)
	for _, cursor := range []string{"nonsense", "!!!", "e30", "eyJkIjoiMjAyNi0xMi0xNyIsIm8iOi0xfQ"} {
		code, _, raw := getRequests(t, srv, url.Values{"cursor": {cursor}})
		if code != http.StatusBadRequest || !strings.Contains(raw, `"code":"invalid_cursor"`) {
			t.Errorf("cursor %q: %d %s", cursor, code, raw)
		}
	}
}

func TestAdminRequestsPagesNewestFirstWithoutDuplicates(t *testing.T) {
	srv, h, _ := newHistoryServer(t)
	all := seedHistory(h, 130, nil) // ~16 days of lines: the oldest days are past the retention only on the next open
	want := reversed(all)

	var got []telemetry.RequestRecord
	query := url.Values{"limit": {"40"}}
	pages := 0
	for {
		code, body, raw := getRequests(t, srv, query)
		if code != http.StatusOK {
			t.Fatalf("%d %s", code, raw)
		}
		if body.RetentionDays != 14 || body.ScanLimited || len(body.Entries) > 40 {
			t.Fatalf("page %d: %+v", pages, body)
		}
		got = append(got, body.Entries...)
		pages++
		// A request completes between two pages.
		if pages == 1 {
			h.Add(telemetry.RequestRecord{ID: "late", Timestamp: time.Now().Unix(), Model: "quick-smart", Status: "ok", HTTPStatus: 200})
		}
		if body.NextCursor == "" {
			break
		}
		query.Set("cursor", body.NextCursor)
	}
	if pages != 4 || !reflect.DeepEqual(got, want) {
		t.Fatalf("%d pages, %d entries; want 4 pages, %d entries equal to the history", pages, len(got), len(want))
	}
	// The newest page now starts with the request that completed meanwhile.
	if _, body, _ := getRequests(t, srv, url.Values{"limit": {"1"}}); len(body.Entries) != 1 || body.Entries[0].ID != "late" {
		t.Fatalf("newest = %+v", body.Entries)
	}
}

func TestAdminRequestsLimitDefaultAndClamp(t *testing.T) {
	srv, h, _ := newHistoryServer(t)
	seedHistory(h, 230, func(i int, rec *telemetry.RequestRecord) { rec.Timestamp = time.Now().Unix() })
	for limit, want := range map[string]int{"": 50, "abc": 50, "0": 1, "-3": 1, "1": 1, "75": 75, "200": 200, "9999": 200} {
		query := url.Values{}
		if limit != "" {
			query.Set("limit", limit)
		}
		if code, body, raw := getRequests(t, srv, query); code != http.StatusOK || len(body.Entries) != want {
			t.Errorf("limit %q: %d, %d entries, want %d (%s)", limit, code, len(body.Entries), want, raw[:min(len(raw), 80)])
		}
	}
}

func TestAdminRequestsFilters(t *testing.T) {
	srv, h, _ := newHistoryServer(t)
	all := seedHistory(h, 90, func(i int, rec *telemetry.RequestRecord) {
		if i%9 == 2 {
			rec.Model = "quick-fast"
		}
		switch i % 10 {
		case 3:
			rec.Status, rec.HTTPStatus = "upstream_error", 502
		case 4:
			rec.Status, rec.HTTPStatus = "ok", 500
		case 5:
			rec.Status, rec.HTTPStatus = "ok", 0
		}
		if i%15 == 1 {
			rec.SessionID = "s_one"
		}
		if i == 17 {
			rec.ServedModel, rec.AccountID = "Claude-Haiku-X", "Acct-Special"
		}
		if i == 18 {
			rec.RequestedModel = "Requested-Alias"
		}
	})
	pick := func(keep func(telemetry.RequestRecord) bool) []telemetry.RequestRecord {
		var out []telemetry.RequestRecord
		for _, rec := range reversed(all) {
			if keep(rec) {
				out = append(out, rec)
			}
		}
		return out
	}
	ok := func(r telemetry.RequestRecord) bool {
		return r.Status == "ok" && (r.HTTPStatus == 0 || r.HTTPStatus >= 200 && r.HTTPStatus < 300)
	}
	cases := []struct {
		name  string
		query url.Values
		want  []telemetry.RequestRecord
	}{
		{"model", url.Values{"model": {"quick-fast"}}, pick(func(r telemetry.RequestRecord) bool { return r.Model == "quick-fast" })},
		{"status ok", url.Values{"status": {"ok"}}, pick(ok)},
		{"status err", url.Values{"status": {"err"}}, pick(func(r telemetry.RequestRecord) bool { return !ok(r) })},
		{"session", url.Values{"session": {"s_one"}}, pick(func(r telemetry.RequestRecord) bool { return r.SessionID == "s_one" })},
		{"q served model", url.Values{"q": {"haiku-x"}}, pick(func(r telemetry.RequestRecord) bool { return r.ID == "req-017" })},
		{"q requested model", url.Values{"q": {"requested-alias"}}, pick(func(r telemetry.RequestRecord) bool { return r.ID == "req-018" })},
		{"model requested", url.Values{"model": {"Requested-Alias"}}, pick(func(r telemetry.RequestRecord) bool { return r.ID == "req-018" })},
		{"q account", url.Values{"q": {"ACCT-SPECIAL"}}, pick(func(r telemetry.RequestRecord) bool { return r.ID == "req-017" })},
		{"q id", url.Values{"q": {"req-05"}}, pick(func(r telemetry.RequestRecord) bool { return strings.Contains(r.ID, "req-05") })},
		{"combined", url.Values{"model": {"quick-fast"}, "status": {"err"}}, pick(func(r telemetry.RequestRecord) bool { return r.Model == "quick-fast" && !ok(r) })},
		{"no match", url.Values{"model": {"nope"}}, nil},
	}
	for _, c := range cases {
		// A small limit makes the page boundary cross filtered-out lines.
		query := url.Values{"limit": {"3"}}
		for k, v := range c.query {
			query[k] = v
		}
		var got []telemetry.RequestRecord
		for range 100 {
			code, body, raw := getRequests(t, srv, query)
			if code != http.StatusOK {
				t.Fatalf("%s: %d %s", c.name, code, raw)
			}
			got = append(got, body.Entries...)
			if body.NextCursor == "" {
				break
			}
			query.Set("cursor", body.NextCursor)
		}
		if len(got) == 0 && len(c.want) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %d entries, want %d", c.name, len(got), len(c.want))
		}
	}
	if len(pickModel(all, "quick-fast")) == 0 {
		t.Fatal("test data has no quick-fast requests")
	}
}

func pickModel(all []telemetry.RequestRecord, model string) []telemetry.RequestRecord {
	var out []telemetry.RequestRecord
	for _, r := range all {
		if r.Model == model {
			out = append(out, r)
		}
	}
	return out
}

func TestAdminRequestsWithoutHistoryIsEmpty(t *testing.T) {
	srv := newTestServer(t)
	code, body, raw := getRequests(t, srv, nil)
	if code != http.StatusOK || len(body.Entries) != 0 || body.NextCursor != "" || body.RetentionDays != 14 || !strings.Contains(raw, `"entries":[]`) {
		t.Fatalf("%d %s", code, raw)
	}
}

// What a finished request writes to the history is what the statistics keep in
// their recent list, and resetting the statistics leaves the history alone.
func TestRequestHistoryMirrorsRecentAndSurvivesReset(t *testing.T) {
	srv, h, dir := newHistoryServer(t)
	srv.recordChatMetrics(chatMetrics{
		id: "chatcmpl-h1", model: "quick-opus-5.5", catalogModel: "quick-smart", account: "t1", stream: true,
		started: time.Now().Add(-250 * time.Millisecond), status: "ok", httpStatus: http.StatusOK,
		usage:     &quick.TurnUsage{InputTokens: 500, CacheReadTokens: 66000, OutputTokens: 120, CostUSD: 0.01},
		toolCalls: 1, sessionID: "s_hist",
	})
	srv.recordChatMetrics(chatMetrics{
		id: "chatcmpl-h2", account: "t1", started: time.Now().Add(-time.Second), httpStatus: http.StatusBadGateway,
	})

	recent := srv.metrics.Snapshot().Recent
	if len(recent) != 2 {
		t.Fatalf("recent = %d", len(recent))
	}
	code, body, raw := getRequests(t, srv, nil)
	if code != http.StatusOK || !reflect.DeepEqual(body.Entries, recent) {
		t.Fatalf("history %s\nrecent %+v", raw, recent)
	}
	if body.Entries[1].SessionID != "s_hist" {
		t.Fatalf("entries = %+v", body.Entries)
	}
	if body.Entries[1].RequestedModel != "quick-opus-5.5" || body.Entries[1].Model != "quick-smart" {
		t.Fatalf("requested/served labels = %q / %q, want quick-opus-5.5 / quick-smart", body.Entries[1].RequestedModel, body.Entries[1].Model)
	}

	if w := serveWith(srv, http.MethodPost, "/admin/metrics/reset", bearer(historyAdminKey)); w.Code != http.StatusOK {
		t.Fatalf("reset: %d %s", w.Code, w.Body.String())
	}
	if n := len(srv.metrics.Snapshot().Recent); n != 0 {
		t.Fatalf("recent after reset = %d", n)
	}
	if _, after, _ := getRequests(t, srv, nil); !reflect.DeepEqual(after.Entries, recent) {
		t.Fatalf("the reset changed the history: %+v", after.Entries)
	}

	// On disk: one JSON line per request in today's day file.
	h.Flush()
	files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if len(files) != 1 {
		t.Fatalf("day files = %v", files)
	}
	raw2, err := os.ReadFile(files[0])
	if err != nil || strings.Count(string(raw2), "\n") != 2 || strings.Contains(string(raw2), "messages") {
		t.Fatalf("file = %q, %v", raw2, err)
	}
}

func TestRequestHistoryDaysIsARestartSetting(t *testing.T) {
	if applyClass("request_history_days") != applyRestart {
		t.Fatalf("request_history_days applies as %q", applyClass("request_history_days"))
	}
}

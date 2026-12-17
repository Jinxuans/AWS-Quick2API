package reqhistory

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"quick2api/internal/telemetry"
)

var testNow = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

func openTest(t *testing.T, days int, opts ...Option) (*Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "requests")
	s, err := open(dir, days, func() time.Time { return testNow }, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, dir
}

// at is the unix time of hour h on the day that is back days before testNow.
func at(back, h int) int64 {
	d := testNow.AddDate(0, 0, -back)
	return time.Date(d.Year(), d.Month(), d.Day(), h, 0, 0, 0, time.UTC).Unix()
}

func record(id string, ts int64) telemetry.RequestRecord {
	return telemetry.RequestRecord{ID: id, Timestamp: ts, Model: "quick-smart", Status: "ok", HTTPStatus: 200, AccountID: "acct-1", InputTokens: 10, OutputTokens: 5}
}

func ids(entries []telemetry.RequestRecord) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.ID
	}
	return out
}

// pages follows the cursor until it is empty and returns each page's IDs.
func pages(t *testing.T, s *Store, q Query) [][]string {
	t.Helper()
	var out [][]string
	for range 10_000 {
		page, err := s.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Entries) > 0 || page.NextCursor != "" {
			out = append(out, ids(page.Entries))
		}
		if page.NextCursor == "" {
			return out
		}
		q.Cursor = page.NextCursor
	}
	t.Fatal("the cursor never ended")
	return nil
}

func flatten(p [][]string) []string {
	var out []string
	for _, page := range p {
		out = append(out, page...)
	}
	return out
}

// seed adds perDay records for each of the last days days (oldest first), IDs
// "d<back>-<n>", and returns every ID newest first.
func seed(s *Store, days, perDay int) []string {
	var want []string
	for back := days - 1; back >= 0; back-- {
		for n := range perDay {
			id := fmt.Sprintf("d%d-%03d", back, n)
			// Same timestamp for neighbours: order must follow the file.
			s.Add(record(id, at(back, 1)+int64(n/2)))
			want = append(want, id)
		}
	}
	s.Flush()
	for i, j := 0, len(want)-1; i < j; i, j = i+1, j-1 {
		want[i], want[j] = want[j], want[i]
	}
	return want
}

func TestNormalizeMatchesMetricsRecord(t *testing.T) {
	cases := []telemetry.RequestRecord{
		{},
		{ID: "a", HTTPStatus: 200, InputTokens: 1, CacheReadTokens: 2, CacheWriteTokens: 3, OutputTokens: 4},
		{ID: "b", HTTPStatus: 502, LatencyMs: -5, TTFTMs: -1},
		{ID: "c", Status: "rate_limited", HTTPStatus: 429, TotalTokens: 99, Timestamp: 1234},
		{ID: "d", Model: "m", Status: "ok"},
	}
	for _, rec := range cases {
		m := telemetry.NewMetrics()
		m.Record(rec)
		recent := m.Snapshot().Recent
		if len(recent) != 1 {
			t.Fatalf("%+v: recent = %v", rec, recent)
		}
		got := Normalize(rec, time.Now())
		if rec.Timestamp == 0 {
			// Record read its own clock; allow the seconds in between.
			if d := recent[0].Timestamp - got.Timestamp; d < -2 || d > 2 {
				t.Fatalf("timestamp %d vs %d", got.Timestamp, recent[0].Timestamp)
			}
			got.Timestamp = recent[0].Timestamp
		}
		if !reflect.DeepEqual(got, recent[0]) {
			t.Errorf("history %+v differs from recent %+v", got, recent[0])
		}
	}
}

func TestAddWritesNormalizedLineInDayFile(t *testing.T) {
	s, dir := openTest(t, 14)
	s.Add(telemetry.RequestRecord{ID: "x", Timestamp: at(0, 3), HTTPStatus: 200, InputTokens: 4, OutputTokens: 6})
	s.Flush()
	raw, err := os.ReadFile(filepath.Join(dir, "2026-12-17.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var rec telemetry.RequestRecord
	if err := json.Unmarshal(bytes.TrimSpace(raw), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Model != "unknown" || rec.Status != "ok" || rec.TotalTokens != 10 || !bytes.HasSuffix(raw, []byte("\n")) {
		t.Fatalf("line = %q", raw)
	}
}

func TestDayFileFollowsLocation(t *testing.T) {
	zone := time.FixedZone("UTC+8", 8*3600)
	s, dir := openTest(t, 14, WithLocation(func() *time.Location { return zone }))
	// 20:00 UTC is 04:00 the next day at UTC+8.
	s.Add(record("x", at(1, 20)))
	s.Flush()
	if _, err := os.Stat(filepath.Join(dir, "2026-12-17.jsonl")); err != nil {
		t.Fatalf("expected the zone's day: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "2026-12-16.jsonl")); err == nil {
		t.Fatal("the UTC day must not be written")
	}
}

func TestPagesAcrossDayFilesHaveNoDuplicatesOrGaps(t *testing.T) {
	s, _ := openTest(t, 14)
	// 5 days of 700 records: each file is ~200 KB, several read chunks.
	want := seed(s, 5, 700)
	for _, limit := range []int{1, 7, 50, 200, 333} {
		got := flatten(pages(t, s, Query{Limit: limit}))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("limit %d: %d entries, want %d; first difference at %d", limit, len(got), len(want), firstDiff(got, want))
		}
	}
	page, err := s.Query(Query{Limit: 3})
	if err != nil || !reflect.DeepEqual(ids(page.Entries), []string{"d0-699", "d0-698", "d0-697"}) {
		t.Fatalf("newest page = %v, %v", ids(page.Entries), err)
	}
}

func firstDiff(a, b []string) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}

func TestPageBoundariesStayExactWhileLinesAreAppended(t *testing.T) {
	s, _ := openTest(t, 14)
	want := seed(s, 3, 20)

	var got []string
	q := Query{Limit: 7}
	for i := 0; ; i++ {
		page, err := s.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, ids(page.Entries)...)
		// New requests arrive between pages: today's file, and a flush that may
		// land mid-scan.
		s.Add(record(fmt.Sprintf("new-%d", i), at(0, 5)))
		s.Flush()
		if page.NextCursor == "" {
			break
		}
		q.Cursor = page.NextCursor
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pages with appends:\n got %v\nwant %v", got, want)
	}
	// A fresh read sees the new lines first.
	page, _ := s.Query(Query{Limit: 2})
	if len(page.Entries) != 2 || !strings.HasPrefix(page.Entries[0].ID, "new-") {
		t.Fatalf("newest = %v", ids(page.Entries))
	}
}

func TestFilters(t *testing.T) {
	s, _ := openTest(t, 14)
	var wantModel, wantErr, wantOK, wantSession, wantQ []string
	for back := 3; back >= 0; back-- {
		for n := range 60 {
			rec := record(fmt.Sprintf("r%d-%02d", back, n), at(back, 2)+int64(n))
			rec.Model = "quick-smart"
			if n%25 == 3 {
				rec.Model = "quick-fast"
			}
			switch {
			case n%20 == 7:
				rec.Status, rec.HTTPStatus = "upstream_error", 502
			case n%20 == 8:
				rec.Status, rec.HTTPStatus = "ok", 500 // ok status, failing HTTP
			case n%20 == 9:
				rec.Status, rec.HTTPStatus = "ok", 0 // counts as ok
			}
			if n%30 == 11 {
				rec.SessionID = "s_abc"
			}
			if n == 40 {
				rec.ServedModel, rec.AccountID = "Claude-Opus-Special", "Acct-Zed"
			}
			s.Add(rec)
			if rec.Model == "quick-fast" {
				wantModel = append(wantModel, rec.ID)
			}
			if recordOK(&rec) {
				wantOK = append(wantOK, rec.ID)
			} else {
				wantErr = append(wantErr, rec.ID)
			}
			if rec.SessionID == "s_abc" {
				wantSession = append(wantSession, rec.ID)
			}
			if n == 40 {
				wantQ = append(wantQ, rec.ID)
			}
		}
	}
	s.Flush()
	rev := func(in []string) []string {
		out := make([]string, len(in))
		for i, v := range in {
			out[len(in)-1-i] = v
		}
		return out
	}
	cases := []struct {
		name string
		f    Filter
		want []string
	}{
		{"model", Filter{Model: "quick-fast"}, rev(wantModel)},
		{"model is exact", Filter{Model: "quick"}, nil},
		{"status err", Filter{Status: "err"}, rev(wantErr)},
		{"status ok", Filter{Status: "ok"}, rev(wantOK)},
		{"session", Filter{Session: "s_abc"}, rev(wantSession)},
		{"q on served model", Filter{Q: "opus-SPECIAL"}, rev(wantQ)},
		{"q on account", Filter{Q: "acct-zed"}, rev(wantQ)},
		{"q on id", Filter{Q: "R2-40"}, []string{"r2-40"}},
		{"model and status", Filter{Model: "quick-fast", Status: "ok"}, nil},
	}
	for _, c := range cases {
		if c.name == "model and status" {
			for _, id := range rev(wantModel) {
				if contains(wantOK, id) {
					c.want = append(c.want, id)
				}
			}
		}
		for _, limit := range []int{1, 4, 200} {
			got := flatten(pages(t, s, Query{Filter: c.f, Limit: limit}))
			if len(got) == 0 && len(c.want) == 0 {
				continue
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("%s limit %d: got %v, want %v", c.name, limit, got, c.want)
			}
		}
	}
	// A rare match is found by scanning past many lines to fill a page.
	page, err := s.Query(Query{Filter: Filter{Q: "acct-zed"}, Limit: 4})
	if err != nil || len(page.Entries) != 4 || page.NextCursor != "" || page.ScanLimited {
		t.Fatalf("rare filter page = %d entries, cursor %q, limited %t, %v", len(page.Entries), page.NextCursor, page.ScanLimited, err)
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func TestScanLimitStopsAndContinues(t *testing.T) {
	s, _ := openTest(t, 14)
	var want []string
	for n := range 100 {
		rec := record(fmt.Sprintf("r%03d", n), at(0, 1)+int64(n))
		if n == 5 || n == 95 {
			rec.SessionID = "s_rare"
			want = append([]string{rec.ID}, want...)
		}
		s.Add(rec)
	}
	s.Flush()
	s.scanLimit = 30

	q := Query{Filter: Filter{Session: "s_rare"}, Limit: 10}
	var got []string
	var limited, requests int
	for ; ; requests++ {
		page, err := s.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, ids(page.Entries)...)
		if page.ScanLimited {
			limited++
			if page.NextCursor == "" || len(page.Entries) >= 10 {
				t.Fatalf("a limited page needs a cursor and room left: %+v", page)
			}
		}
		if page.NextCursor == "" {
			break
		}
		q.Cursor = page.NextCursor
		if requests > 20 {
			t.Fatal("no progress")
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if limited == 0 {
		t.Fatal("the scan limit never stopped a scan")
	}
}

func TestTornAndDamagedLinesAreSkipped(t *testing.T) {
	s, dir := openTest(t, 14)
	path := filepath.Join(dir, "2026-12-17.jsonl")
	line := func(id string) string {
		b, _ := jsonLine(record(id, at(0, 4)))
		return string(b)
	}
	// A torn last line, a garbage line in the middle and an oversized line.
	content := line("a") + "garbage{\n" + line("b") + strings.Repeat("x", maxLineBytes+5000) + "\n" + line("c") + "\n" + line("d") + `{"id":"torn","timest`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	page, err := s.Query(Query{})
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(page.Entries); !reflect.DeepEqual(got, []string{"d", "c", "b", "a"}) || page.NextCursor != "" {
		t.Fatalf("entries = %v cursor %q", got, page.NextCursor)
	}

	// The next process to append pads the torn line instead of gluing to it.
	s.Add(record("e", at(0, 6)))
	s.Flush()
	page, _ = s.Query(Query{})
	if got := ids(page.Entries); !reflect.DeepEqual(got, []string{"e", "d", "c", "b", "a"}) {
		t.Fatalf("after append = %v", got)
	}
}

func TestOnlyTornLine(t *testing.T) {
	s, dir := openTest(t, 14)
	if err := os.WriteFile(filepath.Join(dir, "2026-12-17.jsonl"), []byte(`{"id":"torn"`), 0o600); err != nil {
		t.Fatal(err)
	}
	page, err := s.Query(Query{})
	if err != nil || len(page.Entries) != 0 || page.NextCursor != "" {
		t.Fatalf("page = %+v, %v", page, err)
	}
}

func TestInvalidCursor(t *testing.T) {
	s, _ := openTest(t, 14)
	for _, bad := range []string{"!!!", "bm90LWpzb24", "e30", "eyJkIjoiMjAyNi0xMi0xNyIsIm8iOi0xfQ", "eyJkIjoiLi4vLi4veCIsIm8iOjB9"} {
		if _, err := s.Query(Query{Cursor: bad}); !errors.Is(err, ErrInvalidCursor) {
			t.Errorf("cursor %q: err = %v", bad, err)
		}
	}
}

func TestCursorSurvivesASweptDayFile(t *testing.T) {
	s, dir := openTest(t, 14)
	want := seed(s, 3, 5)
	page, err := s.Query(Query{Limit: 7}) // ends inside day d1
	if err != nil || len(page.Entries) != 7 {
		t.Fatal(page, err)
	}
	// The cursor's own day goes: the page continues with the older day.
	if err := os.Remove(filepath.Join(dir, "2026-12-16.jsonl")); err != nil {
		t.Fatal(err)
	}
	rest, err := s.Query(Query{Limit: 50, Cursor: page.NextCursor})
	if err != nil || !reflect.DeepEqual(ids(rest.Entries), want[10:]) || rest.NextCursor != "" {
		t.Fatalf("after the cursor day was swept: %v, %v", ids(rest.Entries), err)
	}
	// An older day goes: nothing is left after the cursor.
	if err := os.Remove(filepath.Join(dir, "2026-12-15.jsonl")); err != nil {
		t.Fatal(err)
	}
	if rest, err = s.Query(Query{Limit: 50, Cursor: page.NextCursor}); err != nil || len(rest.Entries) != 0 || rest.NextCursor != "" {
		t.Fatalf("after every older day was swept: %+v, %v", rest, err)
	}
}

func TestSweeperDeletesOnlyWholeExpiredDays(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "requests")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// With 14 days kept at 2026-12-17, 12-03 is the oldest day that stays.
	for _, name := range []string{"2026-11-01.jsonl", "2026-12-02.jsonl", "2026-12-03.jsonl", "2026-12-16.jsonl", "2026-12-17.jsonl", "2027-01-01.jsonl", "notes.txt", "2026-12-01.jsonl.bak", "2026-12-01.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(`{"id":"x"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "2026-10-10.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := open(dir, 14, func() time.Time { return testNow })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := listDir(t, dir); !reflect.DeepEqual(got, []string{"2026-10-10.jsonl", "2026-12-01.json", "2026-12-01.jsonl.bak", "2026-12-03.jsonl", "2026-12-16.jsonl", "2026-12-17.jsonl", "2027-01-01.jsonl", "notes.txt"}) {
		t.Fatalf("after open: %v", got)
	}

	// Later: the sweeper's own pass, with today's file the oldest left.
	later := testNow.AddDate(0, 0, 20)
	s.now = func() time.Time { return later }
	s.removeExpired()
	if got := listDir(t, dir); contains(got, "2026-12-03.jsonl") || contains(got, "2026-12-16.jsonl") || contains(got, "2026-12-17.jsonl") || !contains(got, "2027-01-01.jsonl") {
		t.Fatalf("after the sweep: %v", got)
	}

	// Retention of one day never reaches today's file, even one dated "old".
	dir2 := filepath.Join(t.TempDir(), "requests")
	_ = os.MkdirAll(dir2, 0o700)
	for _, name := range []string{"2026-12-16.jsonl", "2026-12-17.jsonl", "2026-12-15.jsonl"} {
		_ = os.WriteFile(filepath.Join(dir2, name), []byte("\n"), 0o600)
	}
	s2, err := open(dir2, 1, func() time.Time { return testNow })
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if got := listDir(t, dir2); !reflect.DeepEqual(got, []string{"2026-12-16.jsonl", "2026-12-17.jsonl"}) {
		t.Fatalf("one day kept: %v", got)
	}
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestSweepUsesTheConfiguredZone(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "requests")
	_ = os.MkdirAll(dir, 0o700)
	// 2026-12-17 12:00 UTC is already 2026-12-18 in UTC+14: today is 12-18, so
	// with one day kept 12-16 goes and 12-17 stays.
	zone := time.FixedZone("UTC+14", 14*3600)
	for _, name := range []string{"2026-12-16.jsonl", "2026-12-17.jsonl", "2026-12-18.jsonl"} {
		_ = os.WriteFile(filepath.Join(dir, name), []byte("\n"), 0o600)
	}
	s, err := open(dir, 1, func() time.Time { return testNow }, WithLocation(func() *time.Location { return zone }))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := listDir(t, dir); !reflect.DeepEqual(got, []string{"2026-12-17.jsonl", "2026-12-18.jsonl"}) {
		t.Fatalf("got %v", got)
	}
}

func TestDefaultsAndNilStore(t *testing.T) {
	s, _ := openTest(t, 0)
	if s.RetentionDays() != DefaultDays {
		t.Fatalf("retention = %d", s.RetentionDays())
	}
	var none *Store
	none.Add(record("x", 1))
	none.Flush()
	none.Close()
	page, err := none.Query(Query{})
	if err != nil || page.Entries == nil || len(page.Entries) != 0 || none.RetentionDays() != DefaultDays {
		t.Fatalf("nil store: %+v %v", page, err)
	}
	if _, err := Open(" ", 14); err == nil {
		t.Fatal("an empty directory must be refused")
	}
}

func TestCloseFlushesAndConcurrentAddsAreWhole(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "requests")
	s, err := open(dir, 14, func() time.Time { return testNow })
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range 250 {
				s.Add(record(fmt.Sprintf("g%d-%03d", g, n), at(0, 1)))
			}
		}()
	}
	wg.Wait()
	s.Close()
	s.Close() // idempotent
	s.Add(record("late", at(0, 1)))

	reopened, err := open(dir, 14, func() time.Time { return testNow })
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got := flatten(pages(t, reopened, Query{Limit: 200}))
	if len(got) != 2000 {
		t.Fatalf("%d lines after Close, want 2000", len(got))
	}
	seen := map[string]bool{}
	last := map[int]int{}
	for i := len(got) - 1; i >= 0; i-- { // file order
		if seen[got[i]] {
			t.Fatalf("duplicate %s", got[i])
		}
		seen[got[i]] = true
		var g, n int
		_, _ = fmt.Sscanf(got[i], "g%d-%d", &g, &n)
		if prev, ok := last[g]; ok && n != prev+1 {
			t.Fatalf("goroutine %d wrote %d after %d", g, n, prev)
		}
		last[g] = n
	}
	if seen["late"] {
		t.Fatal("a line added after Close was written")
	}
}

func TestLimitClamp(t *testing.T) {
	s, _ := openTest(t, 14)
	seed(s, 1, 260)
	for limit, want := range map[int]int{0: DefaultLimit, -5: DefaultLimit, 1: 1, 200: 200, 5000: MaxLimit} {
		page, err := s.Query(Query{Limit: limit})
		if err != nil || len(page.Entries) != want {
			t.Errorf("limit %d: %d entries, %v; want %d", limit, len(page.Entries), err, want)
		}
	}
}

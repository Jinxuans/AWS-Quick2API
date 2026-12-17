package main

import (
	"testing"
	"time"

	"quick2api/internal/convlog"
	"quick2api/internal/reqhistory"
)

// A request the last process left open becomes one "interrupted" history row,
// once.
func TestRecordInterruptedAddsOneHistoryRowOnce(t *testing.T) {
	logDir := t.TempDir()
	l, err := convlog.Open(logDir, 0)
	if err != nil {
		t.Fatal(err)
	}
	finished := l.Begin("", "r-ok", convlog.Session{Protocol: "anthropic"}, convlog.TurnStart{Model: "quick-fast"})
	finished.End("", convlog.TurnEnd{Status: "ok", HTTP: 200})
	cut := l.Begin("", "r-cut", convlog.Session{Protocol: "anthropic"}, convlog.TurnStart{Model: "quick-opus-5.5", Stream: true})
	cut.Attempt(convlog.Attempt{N: 1, Account: "acc-1"})
	sid := cut.SessionID()
	l.Close()

	l, err = convlog.Open(logDir, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	history, err := reqhistory.Open(t.TempDir(), 14)
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()

	recordInterrupted(l, history, interruptedWindow)
	recordInterrupted(l, history, interruptedWindow)
	history.Flush()
	page, err := history.Query(reqhistory.Query{Filter: reqhistory.Filter{Status: "interrupted"}})
	if err != nil || len(page.Entries) != 1 {
		t.Fatalf("one interrupted row expected: %+v %v", page.Entries, err)
	}
	rec := page.Entries[0]
	if rec.ID != "r-cut" || rec.Status != "interrupted" || rec.HTTPStatus != 0 || rec.Model != "quick-smart" || rec.AccountID != "acc-1" ||
		!rec.Stream || rec.SessionID != sid || rec.TotalTokens != 0 || rec.CostUSD != 0 {
		t.Fatalf("history row: %+v", rec)
	}
	if age := time.Since(time.Unix(rec.Timestamp, 0)); age < -2*time.Second || age > time.Minute {
		t.Fatalf("timestamp %d must be the request's last event", rec.Timestamp)
	}
}

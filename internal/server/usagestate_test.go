package server

import (
	"os"
	"path/filepath"
	"testing"

	"quick2api/internal/telemetry"
)

func TestUsageStateSurvivesRestartAndDropsDeletedAccounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")

	first := newTestServer(t)
	if err := first.SaveUsageState(); err != nil {
		t.Fatalf("SaveUsageState before EnableUsageState: %v", err)
	}
	if restored, err := first.EnableUsageState(path); err != nil || restored {
		t.Fatalf("first start: restored=%v err=%v", restored, err)
	}
	first.metrics.Record(telemetry.RequestRecord{Model: "m", AccountID: "t1", HTTPStatus: 200, Status: "ok", InputTokens: 7})
	first.metrics.Record(telemetry.RequestRecord{Model: "m", AccountID: "deleted", HTTPStatus: 200, Status: "ok", InputTokens: 3})
	if err := first.SaveUsageState(); err != nil {
		t.Fatal(err)
	}

	second := newTestServer(t)
	restored, err := second.EnableUsageState(path)
	if err != nil || !restored {
		t.Fatalf("restart: restored=%v err=%v", restored, err)
	}
	snap := second.metrics.Snapshot()
	if snap.Totals.Requests != 2 || snap.Totals.InputTokens != 10 {
		t.Errorf("totals after restart = %+v", snap.Totals)
	}
	if len(snap.ByAccount) != 1 || snap.ByAccount[0].AccountID != "t1" {
		t.Errorf("by account = %+v, want only the account that still exists", snap.ByAccount)
	}
}

func TestUsageStateUnreadableFileStartsEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := newTestServer(t)
	if restored, err := srv.EnableUsageState(path); restored || err == nil {
		t.Fatalf("restored=%v err=%v, want an error", restored, err)
	}
	srv.metrics.Record(telemetry.RequestRecord{Model: "m", HTTPStatus: 200, Status: "ok"})
	if err := srv.SaveUsageState(); err != nil {
		t.Fatal(err)
	}
	// The next save replaced the bad file.
	again := newTestServer(t)
	if restored, err := again.EnableUsageState(path); err != nil || !restored {
		t.Fatalf("after the replacing save: restored=%v err=%v", restored, err)
	}
}

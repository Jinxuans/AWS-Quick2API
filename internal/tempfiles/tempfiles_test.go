package tempfiles

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A sweep removes only files that match the writer's temp pattern and are old
// enough, so a write in progress and unrelated files survive.
func TestSweepRemovesOnlyStaleTemps(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, age time.Duration) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Now().Add(-age)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		return path
	}
	stale := write(".state.json-123.tmp", 2*time.Hour)
	fresh := write(".state.json-456.tmp", time.Minute)
	other := write("state.json", 2*time.Hour)

	removed, err := Sweep(dir, ".state.json-*.tmp", StaleAge)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 {
		t.Fatalf("removed %d files, want 1", removed)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale temp file survived: %v", err)
	}
	for _, keep := range []string{fresh, other} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("%s must survive: %v", filepath.Base(keep), err)
		}
	}
}

// A sweep of a directory that does not exist yet is not an error.
func TestSweepMissingDir(t *testing.T) {
	removed, err := Sweep(filepath.Join(t.TempDir(), "missing"), "*.tmp", StaleAge)
	if err != nil || removed != 0 {
		t.Fatalf("Sweep = %d, %v; want 0, nil", removed, err)
	}
}

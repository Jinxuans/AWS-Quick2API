package apikeys

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// holdFirstWrite makes the first save wait for release and reports when it
// starts; later saves go through. It returns the channels and a restore func.
func holdFirstWrite(t *testing.T) (started chan struct{}, release chan struct{}, second chan struct{}) {
	t.Helper()
	started, release, second = make(chan struct{}), make(chan struct{}), make(chan struct{}, 1)
	calls := 0
	orig := writeFile
	t.Cleanup(func() { writeFile = orig })
	writeFile = func(file string, data []byte) error {
		calls++
		switch calls {
		case 1:
			close(started)
			<-release
		case 2:
			second <- struct{}{}
		}
		return orig(file, data)
	}
	return started, release, second
}

func tokensOnDisk(t *testing.T, file string) int64 {
	t.Helper()
	s, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	_, u := s.Lookup("k")
	return u.Tokens
}

// Two saves must reach the disk in the order their snapshots were taken: an
// older snapshot finishing its write late must not replace a newer one.
func TestFlushOlderSnapshotDoesNotOverwriteNewer(t *testing.T) {
	file := filepath.Join(t.TempDir(), "keys.json")
	s, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	started, release, second := holdFirstWrite(t)

	s.AddTokens("k", 1)
	firstDone := make(chan error, 1)
	go func() { firstDone <- s.Flush() }() // snapshot with 1 token, write held
	<-started

	s.AddTokens("k", 1) // now 2 tokens
	secondDone := make(chan error, 1)
	go func() { secondDone <- s.Flush() }()
	// Unfixed, the second save writes while the first is held. Fixed, it waits
	// for the first, so give it a moment and then let the first go.
	select {
	case <-second:
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	if got := tokensOnDisk(t, file); got != 2 {
		t.Fatalf("file holds %d tokens, want 2: an older snapshot overwrote the newer one", got)
	}
}

// A save that finds nothing dirty because another save already took the
// snapshot must not return before that save's write is on disk: the shutdown
// flush relies on Flush returning only once everything is written.
func TestFlushWaitsForWriteInFlight(t *testing.T) {
	file := filepath.Join(t.TempDir(), "keys.json")
	s, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	started, release, _ := holdFirstWrite(t)

	s.AddTokens("k", 5)
	firstDone := make(chan error, 1)
	go func() { firstDone <- s.Flush() }()
	<-started

	secondDone := make(chan error, 1)
	go func() { secondDone <- s.Flush() }()
	select {
	case <-secondDone:
		close(release)
		<-firstDone
		t.Fatal("Flush returned while the write of the same snapshot was still in flight")
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	if got := tokensOnDisk(t, file); got != 5 {
		t.Fatalf("file holds %d tokens, want 5", got)
	}
}

// A policy whose save fails must not stay in effect while the caller is told
// it was not set.
func TestSetPolicyWriteFailureRollsBack(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "missing-dir", "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetPolicy("k", &Policy{TotalTokens: 10}); err == nil {
		t.Fatal("SetPolicy succeeded although the file cannot be written")
	}
	if p, _ := s.Lookup("k"); p != nil {
		t.Fatalf("policy %+v is in effect after SetPolicy reported failure", p)
	}

	// An existing policy comes back too.
	dir := t.TempDir()
	file := filepath.Join(dir, "keys.json")
	s, err = Open(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetPolicy("k", &Policy{TotalTokens: 10}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPolicy("k", &Policy{TotalTokens: 99}); err == nil {
		t.Fatal("SetPolicy succeeded although the directory is gone")
	}
	if p, _ := s.Lookup("k"); p == nil || p.TotalTokens != 10 {
		t.Fatalf("policy after failed update = %+v, want the previous one (10 tokens)", p)
	}
}

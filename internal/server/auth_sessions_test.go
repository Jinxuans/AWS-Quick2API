package server

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A session file outlives a restart only while the admin credentials are the
// same. Changing the password must drop every session issued under the old
// one, while the file never holds the password or its bare hash.
func TestAdminSessionsDropWhenPasswordChangesAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admin_sessions.json")
	first := newAdminAuthManager("root", "old-password")
	if err := first.enablePersistence(path); err != nil {
		t.Fatal(err)
	}
	tok, _, err := first.createSession(time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	plain := sha256.Sum256([]byte("old-password"))
	if strings.Contains(string(raw), "old-password") || strings.Contains(string(raw), hex.EncodeToString(plain[:])) {
		t.Fatalf("the session file stores the password or its bare hash: %s", raw)
	}

	same := newAdminAuthManager("root", "old-password")
	if err := same.enablePersistence(path); err != nil {
		t.Fatal(err)
	}
	if _, ok := same.validateToken(tok, time.Now()); !ok {
		t.Fatal("a restart with the same password lost the session")
	}

	changed := newAdminAuthManager("root", "new-password")
	if err := changed.enablePersistence(path); err != nil {
		t.Fatal(err)
	}
	if _, ok := changed.validateToken(tok, time.Now()); ok {
		t.Fatal("a session issued under the old password survived the change")
	}
	if len(changed.sessions) != 0 {
		t.Fatalf("%d sessions survived the password change", len(changed.sessions))
	}

	// The mismatch rewrote the file under the new fingerprint: a later
	// restart with the new password starts cleanly and can persist again.
	if _, _, err := changed.createSession(time.Hour, time.Now()); err != nil {
		t.Fatal(err)
	}
	again := newAdminAuthManager("root", "new-password")
	if err := again.enablePersistence(path); err != nil {
		t.Fatal(err)
	}
	if len(again.sessions) != 1 {
		t.Fatalf("restart with the new password loaded %d sessions, want 1", len(again.sessions))
	}
}

// setPassword revokes the other sessions in memory and must also rewrite the
// fingerprint, so the kept session survives a restart under the new password.
func TestSetPasswordRewritesFingerprint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admin_sessions.json")
	a := newAdminAuthManager("root", "old-password")
	if err := a.enablePersistence(path); err != nil {
		t.Fatal(err)
	}
	keep, _, err := a.createSession(time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := a.createSession(time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	a.setPassword("new-password", keep)

	old := newAdminAuthManager("root", "old-password")
	if err := old.enablePersistence(path); err != nil {
		t.Fatal(err)
	}
	if len(old.sessions) != 0 {
		t.Fatalf("the old password still loads %d sessions", len(old.sessions))
	}

	fresh := newAdminAuthManager("root", "new-password")
	if err := fresh.enablePersistence(path); err != nil {
		t.Fatal(err)
	}
	if _, ok := fresh.validateToken(keep, time.Now()); !ok {
		t.Fatal("the kept session did not survive the password change")
	}
	if _, ok := fresh.validateToken(other, time.Now()); ok {
		t.Fatal("a revoked session came back after the restart")
	}
}

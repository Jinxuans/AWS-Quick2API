package auth

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// SetReadOnly saves the state changed before it; after it the successor owns
// the account files: no file changes (state flushes, edits, deletions) and an
// expired token is not refreshed, which would rotate the refresh token behind
// the successor's back.
func TestReadOnlyStoreWritesNothingAndDoesNotRefresh(t *testing.T) {
	oidcCalled := false
	store, dir := newRefreshStore(t, func(w http.ResponseWriter, r *http.Request) {
		oidcCalled = true
		oidcTokens(w, "aoa_new")
	})
	original, err := os.ReadFile(filepath.Join(dir, "01.json"))
	if err != nil {
		t.Fatal(err)
	}

	store.MarkCooldown("acc-1", time.Minute, "test")
	if !store.runtime["acc-1"].dirty {
		t.Fatal("setup: the cooldown should leave runtime state to flush")
	}
	if written, err := store.SetReadOnly(); written != 1 || err != nil {
		t.Fatalf("SetReadOnly = %d, %v; want the cooldown saved", written, err)
	}
	// The save may rename the file after the account; it stays the only one.
	names := dirNames(t, dir)
	if len(names) != 1 {
		t.Fatalf("directory holds %v after the save, want one account file", names)
	}
	file := filepath.Join(dir, names[0])
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(original, before) {
		t.Fatal("the cooldown set before SetReadOnly is not in the account file")
	}
	stamp, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}

	store.MarkCooldown("acc-1", 2*time.Minute, "test")
	if written, err := store.FlushState(); written != 0 || err != nil {
		t.Fatalf("FlushState = %d, %v; want nothing written and no error", written, err)
	}
	if _, _, err := store.SetAccountDisabled("acc-1", true); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("SetAccountDisabled error = %v, want ErrReadOnly", err)
	}
	if _, err := store.DeleteAccount("acc-1"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("DeleteAccount error = %v, want ErrReadOnly", err)
	}
	// A token that is still valid but inside the refresh lead (a proactive
	// refresh) is served as is.
	store.refreshLead.Store(int64(30 * 365 * 24 * time.Hour))
	if acct, err := store.EnsureFresh(context.Background(), "acc-1", false); err != nil || acct.AccessToken != "aoa_old" {
		t.Fatalf("EnsureFresh = %q, %v; want the current token", acct.AccessToken, err)
	}
	// A refresh that is needed (forced here) fails instead of calling the sign-in service.
	if _, err := store.EnsureFresh(context.Background(), "acc-1", true); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("forced EnsureFresh error = %v, want ErrReadOnly", err)
	}
	if oidcCalled {
		t.Fatal("a read-only store called the sign-in service")
	}

	after, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("account file changed:\nbefore %s\nafter  %s", before, after)
	}
	if info, err := os.Stat(file); err != nil || !info.ModTime().Equal(stamp.ModTime()) {
		t.Fatalf("account file modification time changed: %v, %v", info, err)
	}
	if names := dirNames(t, dir); len(names) != 1 {
		t.Fatalf("directory holds %v, want only the original file", names)
	}
}

// An expired token cannot be served: the caller sees a failed refresh.
func TestReadOnlyStoreExpiredTokenIsAnError(t *testing.T) {
	dir := t.TempDir()
	writeAccountFiles(t, dir, `{"accounts":[{"id":"acc-1","tenant_url":"`+refreshTestTenant+`",`+
		`"client_id":"cid","client_secret":"csec","access_token":"aoa_old","access_token_expiry":1000,"refresh_token":"aor_old"}]}`)
	store, err := NewStore(dir, 10*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	store.SetReadOnly()
	if _, err := store.EnsureFresh(context.Background(), "acc-1", false); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("EnsureFresh error = %v, want ErrReadOnly", err)
	}
}

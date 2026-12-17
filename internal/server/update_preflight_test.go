package server

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"

	"quick2api/internal/update"
)

// A release that would refuse to start on this configuration must not be
// installed: the old program keeps running and the console learns why.
func TestUpdateApplyStopsWhenTheNewVersionRefusesTheConfiguration(t *testing.T) {
	g := newFakeGitHub(t, "v1.1.0")
	srv, cookie, exe := updateServer(t, g, "v1.0.0")
	var staged string
	srv.update.preflight = func(_ context.Context, path string) error {
		staged = path
		return errors.New("load config: tls_cert_file and tls_key_file must both be set")
	}

	w := updAdmin(srv, cookie, http.MethodPost, "/admin/update/apply", `{"tag":"v1.1.0"}`)
	if w.Code != http.StatusUnprocessableEntity || errorCode(w.Body.String()) != "config_rejected" {
		t.Fatalf("apply: %d %s", w.Code, w.Body.String())
	}
	if body := w.Body.String(); !strings.Contains(body, "tls_cert_file and tls_key_file must both be set") ||
		!strings.Contains(body, "v1.1.0") || !strings.Contains(body, "v1.0.0 keeps running") {
		t.Fatalf("the answer must name the release, the cause and what keeps running: %s", body)
	}
	if read(t, exe) != "the old program" {
		t.Fatal("the program file was replaced although the new version refuses the configuration")
	}
	if _, err := os.Stat(update.Previous(exe)); err == nil {
		t.Fatal("nothing was installed, so no previous program may be kept")
	}
	if staged == "" {
		t.Fatal("the preflight never ran")
	}
	if _, err := os.Stat(staged); err == nil {
		t.Fatal("the downloaded program must be removed after a refused preflight")
	}
	if srv.update.applying.Load() || srv.update.draining.Load() {
		t.Fatal("a refused update must leave the server ready for another try")
	}
	select {
	case <-srv.RestartRequested():
		t.Fatal("a refused update must not restart")
	default:
	}

	// Once the configuration is fixed the same update goes through.
	srv.update.preflight = func(context.Context, string) error { return nil }
	if w := updAdmin(srv, cookie, http.MethodPost, "/admin/update/apply", `{"tag":"v1.1.0"}`); w.Code != http.StatusOK {
		t.Fatalf("second apply: %d %s", w.Code, w.Body.String())
	}
	if read(t, exe) != newProgram {
		t.Fatal("the update was not installed after the preflight passed")
	}
}

// The master tells the serving process that the successor could not start; the
// console must stop saying "updating" and say why.
func TestUpdateAbortedEndsTheUpdatingStateAndKeepsTheReason(t *testing.T) {
	g := newFakeGitHub(t, "v1.1.0")
	srv, cookie, _ := updateServer(t, g, "v1.0.0")
	srv.update.applying.Store(true)
	if info := checkUpdate(t, srv, cookie, ""); !info.Applying || info.ApplyFailure != "" {
		t.Fatalf("info = %+v", info)
	}

	const why = "it exited with code 1; the previous program is back in place"
	srv.UpdateAborted(why)
	if info := checkUpdate(t, srv, cookie, ""); info.Applying || info.ApplyFailure != why {
		t.Fatalf("after the abort: %+v", info)
	}

	// The next attempt starts clean: an old failure is not shown beside it.
	if w := updAdmin(srv, cookie, http.MethodPost, "/admin/update/apply", `{"tag":"v1.1.0"}`); w.Code != http.StatusOK {
		t.Fatalf("apply after an aborted update: %d %s", w.Code, w.Body.String())
	}
	if info := checkUpdate(t, srv, cookie, ""); info.ApplyFailure != "" {
		t.Fatalf("a new attempt must clear the old failure: %+v", info)
	}
}

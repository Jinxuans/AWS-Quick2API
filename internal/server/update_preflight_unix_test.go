//go:build !windows

package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// script is a stand-in for the downloaded program.
func script(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "quick2api-new")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCheckStagedConfigPassesWhatTheNewProgramAccepts(t *testing.T) {
	srv := newTestServer(t)
	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv.SetConfigFile(cfg)
	// The program sees the live config file and the flag, in that order.
	prog := script(t, `[ "$1" = "-check-config" ] && [ "$2" = "-config" ] && [ "$3" = "`+cfg+`" ] && echo "config ok"`)
	if err := srv.checkStagedConfig(context.Background(), prog); err != nil {
		t.Fatalf("an accepted configuration must pass: %v", err)
	}
}

func TestCheckStagedConfigOmitsConfigWhenThereIsNoFile(t *testing.T) {
	srv := newTestServer(t)
	srv.SetConfigFile(filepath.Join(t.TempDir(), "absent.yaml"))
	prog := script(t, `[ "$#" -eq 1 ] && [ "$1" = "-check-config" ]`)
	if err := srv.checkStagedConfig(context.Background(), prog); err != nil {
		t.Fatalf("without a config file the program is asked with the flag alone: %v", err)
	}
}

func TestCheckStagedConfigReportsTheLastLineOfARefusal(t *testing.T) {
	srv := newTestServer(t)
	prog := script(t, `echo "starting" >&2; echo "load config: api_keys must be a list" >&2; exit 1`)
	err := srv.checkStagedConfig(context.Background(), prog)
	if err == nil || err.Error() != "load config: api_keys must be a list" {
		t.Fatalf("err = %v, want the program's last line", err)
	}
}

// A program from before -check-config rejects the flag; that is not the
// configuration's fault and must not block the update.
func TestCheckStagedConfigSkipsAProgramWithoutTheFlag(t *testing.T) {
	srv := newTestServer(t)
	prog := script(t, `echo "flag provided but not defined: -check-config" >&2; exit 2`)
	if err := srv.checkStagedConfig(context.Background(), prog); err != nil {
		t.Fatalf("a program without -check-config must be installed without a preflight: %v", err)
	}
}

func TestCheckStagedConfigGivesUpOnAProgramThatHangs(t *testing.T) {
	srv := newTestServer(t)
	prog := script(t, `sleep 60`)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err := srv.checkStagedConfig(ctx, prog)
	if err == nil || !strings.Contains(err.Error(), "in time") {
		t.Fatalf("err = %v, want a timeout", err)
	}
}

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckStartConfig(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	// No config.yaml and no -config: defaults and environment, which start.
	if err := checkStartConfig(defaultConfigPath, false); err != nil {
		t.Fatalf("a missing default file must pass: %v", err)
	}
	// A file that is named but absent is a mistake a start reports too.
	if err := checkStartConfig("nope.yaml", true); err == nil || !strings.Contains(err.Error(), "load config") {
		t.Fatalf("an explicit missing file: %v", err)
	}

	good := filepath.Join(dir, "good.yaml")
	if err := os.WriteFile(good, []byte("listen_addrs: [\"127.0.0.1:0\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkStartConfig(good, true); err != nil {
		t.Fatalf("a valid file: %v", err)
	}

	// What a start refuses must be refused here, with the same words.
	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte("tls_cert_file: cert.pem\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := checkStartConfig(bad, true)
	if err == nil || !strings.Contains(err.Error(), "tls_cert_file and tls_key_file must both be set") {
		t.Fatalf("a certificate without a key: %v", err)
	}
	// The default file is read when it exists, even without -config.
	if err := os.WriteFile(filepath.Join(dir, defaultConfigPath), []byte("tls_cert_file: cert.pem\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkStartConfig(defaultConfigPath, false); err == nil {
		t.Fatal("a present default file with a bad setting must fail")
	}
}

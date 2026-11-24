package config

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func TestEnsureAPIKeyGeneratesOnceThenReuses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "api_key.txt")
	cfg := Default()
	cfg.APIKeyFile = path

	key, generated, err := cfg.EnsureAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	if !generated || !regexp.MustCompile(`^sk-q2a-[0-9a-f]{48}$`).MatchString(key) {
		t.Fatalf("expected a generated sk-q2a- key, got %q generated=%v", key, generated)
	}
	if len(cfg.APIKeys) != 1 || cfg.APIKeys[0] != key {
		t.Fatalf("the generated key must become the only api key: %v", cfg.APIKeys)
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(data)) != key {
		t.Fatalf("key file must hold the key: %q %v", data, err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("key file must be 0600: %v %v", info.Mode(), err)
		}
	}
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".api_key-*")); len(leftovers) != 0 {
		t.Fatalf("temporary files left behind: %v", leftovers)
	}

	again := Default()
	again.APIKeyFile = path
	key2, generated2, err := again.EnsureAPIKey()
	if err != nil || generated2 || key2 != key || len(again.APIKeys) != 1 || again.APIKeys[0] != key {
		t.Fatalf("second start must reuse the file's key: %q generated=%v keys=%v err=%v", key2, generated2, again.APIKeys, err)
	}
}

func TestEnsureAPIKeyConfiguredKeysWin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "api_key.txt")
	cfg := Default()
	cfg.APIKeyFile = path
	cfg.APIKeys = []string{" sk-mine ", "  "}
	key, generated, err := cfg.EnsureAPIKey()
	if err != nil || generated || key != "" || len(cfg.APIKeys) != 1 || cfg.APIKeys[0] != "sk-mine" {
		t.Fatalf("configured keys must be used as-is: %q %v %v %v", key, generated, cfg.APIKeys, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("no key file may be written when keys are configured: %v", err)
	}

	// Only blank entries is no key at all.
	blank := Default()
	blank.APIKeyFile = path
	blank.APIKeys = []string{""}
	if _, generated, err := blank.EnsureAPIKey(); err != nil || !generated {
		t.Fatalf("blank api_keys must fall back to the key file: generated=%v err=%v", generated, err)
	}
}

func TestEnsureAPIKeyRejectsUnusableFile(t *testing.T) {
	for name, body := range map[string]string{
		"empty":      "",
		"whitespace": " \n\t\n",
		"two keys":   "sk-a\nsk-b\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "api_key.txt")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := Default()
			cfg.APIKeyFile = path
			if _, _, err := cfg.EnsureAPIKey(); err == nil || !strings.Contains(err.Error(), path) {
				t.Fatalf("expected an error naming %s, got %v", path, err)
			}
			if data, _ := os.ReadFile(path); string(data) != body {
				t.Fatalf("the key file must not be overwritten: %q", data)
			}
			if len(cfg.APIKeys) != 0 {
				t.Fatalf("no key may be adopted: %v", cfg.APIKeys)
			}
		})
	}
}

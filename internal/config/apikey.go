package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"quick2api/internal/tempfiles"
)

// generatedKeyPrefix marks keys this gateway minted, so a leaked one is
// recognizable as a quick2api key.
const generatedKeyPrefix = "sk-q2a-"

// EnsureAPIKey guarantees c.APIKeys is non-empty, so /v1/* is never served
// without a key. Configured keys win and key is "". Otherwise the key in
// APIKeyFile is used, generated and written there (0600) on first start.
//
// A key file that exists but holds no key is an error rather than a reason to
// mint a new one: overwriting it would silently revoke the key clients use.
func (c *Config) EnsureAPIKey() (key string, generated bool, err error) {
	_, _ = tempfiles.Sweep(filepath.Dir(c.APIKeyFile), "."+filepath.Base(c.APIKeyFile)+"-*.tmp", tempfiles.StaleAge)
	keys := c.APIKeys[:0:0]
	for _, k := range c.APIKeys {
		if k = strings.TrimSpace(k); k != "" {
			keys = append(keys, k)
		}
	}
	c.APIKeys = keys
	if len(c.APIKeys) > 0 {
		return "", false, nil
	}
	path := c.APIKeyFile
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		key = strings.TrimSpace(string(data))
		if key == "" {
			return "", false, fmt.Errorf("api key file %s is empty; put a key in it or delete it to generate one", path)
		}
		if strings.ContainsAny(key, " \t\r\n") {
			return "", false, fmt.Errorf("api key file %s must hold exactly one key; list several keys in api_keys instead", path)
		}
	case errors.Is(err, os.ErrNotExist):
		key, err = NewAPIKey()
		if err != nil {
			return "", false, err
		}
		if err := WriteFileAtomic(path, []byte(key+"\n")); err != nil {
			return "", false, fmt.Errorf("write api key file %s: %w", path, err)
		}
		generated = true
	default:
		return "", false, fmt.Errorf("read api key file %s: %w", path, err)
	}
	c.APIKeys = []string{key}
	return key, generated, nil
}

// placeholderKeyRe matches the stand-ins documentation and templates use for
// a key. Such a key is public; a gateway guarded by one is open.
var placeholderKeyRe = regexp.MustCompile(`(?i)replace|change-?me|your[-_ ]?(api[-_ ]?)?key|^<.*>$|^[x*]+$|^sk-[x*]+$`)

// PlaceholderKey reports whether k looks like a template's stand-in rather
// than a secret.
func PlaceholderKey(k string) bool {
	k = strings.TrimSpace(k)
	return k != "" && placeholderKeyRe.MatchString(k)
}

// MinKeyLength is the length below which a configured key is reported as
// weak at startup. Such keys still work: a short key is the operator's
// choice, a placeholder is a mistake.
const MinKeyLength = 16

// NewAPIKey generates a random key with the gateway's prefix.
func NewAPIKey() (string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("crypto/rand failed: %w", err)
	}
	return generatedKeyPrefix + hex.EncodeToString(raw[:]), nil
}

// WriteFileAtomic replaces path with data (0600) without ever leaving a torn
// file behind: a partial key file would read back as a different key, a
// partial config as a broken one.
func WriteFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	// CreateTemp already uses 0600 on Unix; the explicit chmod keeps that
	// guarantee independent of its implementation (Windows ignores it).
	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"quick2api/internal/netproxy"
)

// Accounts live one per file in a directory, named <email>__<id>.json, or
// <id>.json for an account without an email. The file's content names the
// account; the name only orders the console's list and tells files apart for
// a human. Every change rewrites its own account's file and nothing else,
// atomically, so processes adding or refreshing different accounts never
// touch each other's files, and one unreadable file leaves the rest of the
// pool loading.

const accountFileExt = ".json"

// AccountFileName is the file an account is stored in. The email part is
// lower-cased: case-insensitive filesystems (Windows, macOS) would otherwise
// see an email's new casing as the same file and its old name's removal
// would delete it.
func AccountFileName(a *Account) string {
	id := fileNamePart(a.ID)
	if email := strings.ToLower(strings.TrimSpace(a.Email)); email != "" {
		return fileNamePart(email) + "__" + id + accountFileExt
	}
	return id + accountFileExt
}

// fileNamePart keeps a name readable and valid on every filesystem. A value
// that had to change gets a hash of the original, so two IDs that differ only
// in unsafe characters ("a:b", "a/b") still get different files.
func fileNamePart(s string) string {
	s = strings.TrimSpace(s)
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '-', r == '@', r == '+':
			return r
		}
		return '_'
	}, s)
	safe = strings.TrimLeft(safe, ".")
	if safe == "" || safe != s || windowsReserved(safe) {
		sum := sha256.Sum256([]byte(s))
		safe = strings.Trim(safe, "_") + "-" + hex.EncodeToString(sum[:4])
		safe = strings.TrimLeft(safe, "-")
	}
	if len(safe) > 120 {
		sum := sha256.Sum256([]byte(s))
		safe = safe[:110] + "-" + hex.EncodeToString(sum[:4])
	}
	return safe
}

func windowsReserved(name string) bool {
	base := strings.ToUpper(strings.SplitN(name, ".", 2)[0])
	switch base {
	case "CON", "PRN", "AUX", "NUL":
		return true
	}
	return len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '1' && base[3] <= '9'
}

// normalizeAccount trims and checks the fields every stored account needs.
// The ID may be empty only for an account about to be imported.
func normalizeAccount(a *Account) error {
	a.ID = strings.TrimSpace(a.ID)
	a.Email = strings.TrimSpace(a.Email)
	a.Provider = strings.ToLower(strings.TrimSpace(a.Provider))
	a.TenantURL = strings.TrimRight(strings.TrimSpace(a.TenantURL), "/")
	if a.TenantURL == "" {
		return errors.New("missing tenant_url")
	}
	if a.Region == "" {
		a.Region = inferRegion(a.TenantURL, a.ClientID)
	}
	a.ProxyURL = strings.TrimSpace(a.ProxyURL)
	return netproxy.Validate(a.ProxyURL)
}

// parseAccountFile reads one account file: a single account object and,
// when the gateway wrote one, its runtime state. Fields the gateway does not
// know (another tool's output) are ignored.
func parseAccountFile(data []byte) (*Account, *RuntimeState, error) {
	var a Account
	file := accountFile{Account: &a}
	if err := json.Unmarshal(data, &file); err != nil {
		var probe any
		if json.Unmarshal(data, &probe) == nil {
			if _, isList := probe.([]any); isList {
				return nil, nil, errors.New("holds a list of accounts; import it in the console to split it into one file per account")
			}
		}
		return nil, nil, fmt.Errorf("invalid JSON: %w", err)
	}
	var envelope struct {
		Accounts json.RawMessage `json:"accounts"`
	}
	if json.Unmarshal(data, &envelope) == nil && envelope.Accounts != nil {
		return nil, nil, errors.New("holds a list of accounts; import it in the console to split it into one file per account")
	}
	if err := normalizeAccount(&a); err != nil {
		return nil, nil, err
	}
	if a.ID == "" {
		return nil, nil, errors.New("missing id; import the file in the console to assign one")
	}
	return &a, file.Runtime, nil
}

// skippedFile is an account file a read could not use.
type skippedFile struct {
	name string
	err  error
}

func (f skippedFile) String() string { return f.name + ": " + f.err.Error() }

// accountsDir is what a read of the directory found: the accounts in file
// name order, the file each came from (and when that file was last
// modified), the runtime state the files kept, and the files it could not
// use.
type accountsDir struct {
	accounts []*Account
	files    map[string]string
	stamps   map[string]time.Time
	state    map[string]*RuntimeState
	skipped  []skippedFile
}

// readAccountsDir loads every account file in dir, creating dir if it is
// missing. Only a directory that cannot be listed is an error.
func readAccountsDir(dir string) (accountsDir, error) {
	out := accountsDir{files: map[string]string{}, stamps: map[string]time.Time{}, state: map[string]*RuntimeState{}}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return out, fmt.Errorf("accounts directory %s: %w", dir, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out, fmt.Errorf("read accounts directory %s: %w", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		// Dot files include the temporaries of an atomic write in progress.
		if entry.IsDir() || strings.HasPrefix(name, ".") || !strings.EqualFold(filepath.Ext(name), accountFileExt) {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		// The stamp is taken before the read: a file changed in between
		// then reads as edited, never as unchanged.
		var stamp time.Time
		if info, err := os.Stat(filepath.Join(dir, name)); err == nil {
			stamp = info.ModTime()
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			out.skipped = append(out.skipped, skippedFile{name, err})
			continue
		}
		a, st, err := parseAccountFile(data)
		if err != nil {
			out.skipped = append(out.skipped, skippedFile{name, err})
			continue
		}
		if first, dup := out.files[a.ID]; dup {
			out.skipped = append(out.skipped, skippedFile{name, fmt.Errorf("account id %q is already in %s", a.ID, first)})
			continue
		}
		out.files[a.ID] = name
		out.stamps[a.ID] = stamp
		if st != nil {
			out.state[a.ID] = st
		}
		out.accounts = append(out.accounts, a)
	}
	return out, nil
}

// LoadAccountsDir reads the accounts in dir for tools that only look at
// them; files that cannot be used are skipped.
func LoadAccountsDir(dir string) ([]*Account, error) {
	found, err := readAccountsDir(dir)
	return found.accounts, err
}

// writeAccountFile stores a, with its runtime state rs (nil for none), in
// dir under its file name and removes oldName when the name changed (a newly
// learned email renames the file). It returns the name written.
func writeAccountFile(dir string, a *Account, rs *RuntimeState, oldName string) (string, error) {
	name := AccountFileName(a)
	data, err := json.MarshalIndent(accountFile{Account: a, Runtime: rs}, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	if err := writeFileAtomic(path, append(data, '\n')); err != nil {
		return "", err
	}
	if oldName == "" || oldName == name {
		return name, nil
	}
	oldPath := filepath.Join(dir, oldName)
	if oldInfo, err := os.Stat(oldPath); err == nil {
		// On a case-insensitive filesystem a name that differs only in case
		// is the file just written.
		if newInfo, err := os.Stat(path); err == nil && os.SameFile(oldInfo, newInfo) {
			return name, nil
		}
	}
	if err := os.Remove(oldPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		// Both files now hold the account; the next read keeps the first.
		log.Printf("[auth] WARNING: wrote %s but could not remove its old file %s: %v", name, oldName, err)
	}
	return name, nil
}

// writeFileAtomic replaces path (0600) without leaving a torn file behind: a
// partial account file would be skipped on the next read.
func writeFileAtomic(path string, data []byte) error {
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

// UpsertAccounts stores incoming accounts in dir. An account matching a
// stored one by ID, or by external_id or email on the same tenant_url,
// updates it, keeping its ID, proxy, identity and skill state where incoming
// leaves them empty; any other account is added, with a new ID when it has
// none. A newly added account has its RuntimeState.ImportedAt stamped with
// the current time, once: an account that matches (this is an update, not
// an add) keeps whatever ImportedAt its file already held, 0 included
// (docs/internal/gateway-ban-hardening-plan.md task 2). Accounts are written
// one file at a time: an error leaves the accounts before it stored.
func UpsertAccounts(dir string, incoming []Account) (added, updated []string, err error) {
	if len(incoming) == 0 {
		return nil, nil, errors.New("no accounts to upsert")
	}
	found, err := readAccountsDir(dir)
	if err != nil {
		return nil, nil, err
	}
	now := time.Now()
	existing := found.accounts
	for _, cand := range incoming {
		a := cand
		if err := normalizeAccount(&a); err != nil {
			return added, updated, fmt.Errorf("account %s: %w", a.Label(), err)
		}
		matched := -1
		for i, ex := range existing {
			if (a.ID != "" && ex.ID == a.ID) ||
				(a.ExternalID != "" && ex.ExternalID == a.ExternalID && ex.TenantURL == a.TenantURL) ||
				(a.Email != "" && strings.EqualFold(ex.Email, a.Email) && ex.TenantURL == a.TenantURL) {
				matched = i
				break
			}
		}
		oldName := ""
		var rs *RuntimeState
		if matched >= 0 {
			ex := existing[matched]
			a.ID = ex.ID
			if a.ProxyURL == "" {
				a.ProxyURL = ex.ProxyURL
			}
			if a.Email == "" {
				a.Email = ex.Email
			}
			if a.DisplayName == "" {
				a.DisplayName = ex.DisplayName
			}
			if a.AWSAccountID == "" {
				a.AWSAccountID = ex.AWSAccountID
			}
			if a.ExternalID == "" {
				a.ExternalID = ex.ExternalID
			}
			if a.Provider == "" {
				a.Provider = ex.Provider
			}
			if a.Edition == "" {
				a.Edition = ex.Edition
			}
			if a.AuthEndpoint == "" {
				a.AuthEndpoint = ex.AuthEndpoint
			}
			if a.TokenEndpoint == "" {
				a.TokenEndpoint = ex.TokenEndpoint
			}
			if a.Namespace == "" {
				a.Namespace = ex.Namespace
			}
			if a.AccountName == "" {
				a.AccountName = ex.AccountName
			}
			if a.UserARN == "" {
				a.UserARN = ex.UserARN
			}
			// A fresh login carries no skill state; keep what the gateway recorded.
			if a.CloudSkillsRestore.Empty() {
				a.CloudSkillsRestore = ex.CloudSkillsRestore
			}
			a.CloudSkillsManual = a.CloudSkillsManual || ex.CloudSkillsManual
			oldName = found.files[ex.ID]
			rs = stateAfterLogin(found.state[ex.ID])
		} else {
			if a.ID == "" {
				if a.ID, err = newAccountID(existing); err != nil {
					return added, updated, err
				}
			}
			rs = &RuntimeState{SavedAt: now.Unix(), ImportedAt: now.Unix(), UsageTracked: true}
		}
		name, err := writeAccountFile(dir, &a, rs, oldName)
		if err != nil {
			return added, updated, fmt.Errorf("save account %s: %w", a.ID, err)
		}
		cp := a
		found.files[a.ID] = name
		found.state[a.ID] = rs
		if matched >= 0 {
			existing[matched] = &cp
			updated = append(updated, a.ID)
		} else {
			existing = append(existing, &cp)
			added = append(added, a.ID)
		}
	}
	return added, updated, nil
}

func newAccountID(existing []*Account) (string, error) {
	for range 8 {
		var raw [4]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return "", err
		}
		id := "account-" + hex.EncodeToString(raw[:])
		taken := false
		for _, ex := range existing {
			taken = taken || ex.ID == id
		}
		if !taken {
			return id, nil
		}
	}
	return "", errors.New("could not pick an unused account id")
}

// Label names an account in messages, before it has an ID too.
func (a Account) Label() string {
	switch {
	case a.ID != "":
		return a.ID
	case a.Email != "":
		return a.Email
	}
	return "(no id)"
}

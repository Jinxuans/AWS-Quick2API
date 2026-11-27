package auth

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// writeAccountFiles stores each account of an {"accounts":[...]} literal as
// its own file, in order (01.json, 02.json, ...), the way a user drops files
// into the directory.
func writeAccountFiles(t *testing.T, dir, envelope string) {
	t.Helper()
	var doc struct {
		Accounts []json.RawMessage `json:"accounts"`
	}
	if err := json.Unmarshal([]byte(envelope), &doc); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i, raw := range doc.Accounts {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%02d.json", i+1)), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names
}

const testTenant = "https://c1.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev"

func TestAccountFileNameIsEmailAndID(t *testing.T) {
	cases := []struct {
		acct Account
		want string
	}{
		{Account{ID: "social-40a4", Email: "a_b.c@icloud.com"}, "a_b.c@icloud.com__social-40a4.json"},
		{Account{ID: "social-40a4"}, "social-40a4.json"},
		{Account{ID: "con"}, "con-"},
	}
	for _, tc := range cases {
		if got := AccountFileName(&tc.acct); !strings.HasPrefix(got, tc.want) || !strings.HasSuffix(got, ".json") {
			t.Errorf("AccountFileName(%+v) = %q, want prefix %q", tc.acct, got, tc.want)
		}
	}
	// IDs that differ only in characters a file name cannot hold still get
	// different files, and every name is a plain file in the directory.
	arn := Account{ID: "arn:aws:quicksight:us-east-1:1:user/default/x@y.com", Email: "x@y.com"}
	other := Account{ID: "arn_aws_quicksight_us-east-1_1_user_default_x@y.com", Email: "x@y.com"}
	a, b := AccountFileName(&arn), AccountFileName(&other)
	if a == b || strings.ContainsAny(a, `:/\`) {
		t.Fatalf("unsafe IDs: %q and %q", a, b)
	}
}

// One unusable file must not keep the rest of the pool from loading, and on
// a reload it must not count as the deletion of the account it held.
func TestUnreadableAccountFileIsSkippedAndKeepsItsAccount(t *testing.T) {
	dir := t.TempDir()
	writeAccountFiles(t, dir, `{"accounts":[
		{"id":"a1","tenant_url":"`+testTenant+`","access_token":"t1","access_token_expiry":2000000000},
		{"id":"a2","tenant_url":"`+testTenant+`","access_token":"t2","access_token_expiry":2000000000}
	]}`)
	files := map[string]string{
		"broken.json":    `{"id":"x",`,
		"list.json":      `{"accounts":[{"id":"y","tenant_url":"` + testTenant + `"}]}`,
		"noid.json":      `{"tenant_url":"` + testTenant + `"}`,
		"dup.json":       `{"id":"a1","tenant_url":"` + testTenant + `"}`,
		"notes.txt":      `not an account`,
		".03.json-1.tmp": `{"id":"tmp","tenant_url":"` + testTenant + `"}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	if store.AccountCount() != 2 {
		t.Fatalf("loaded %d accounts, want the 2 readable ones", store.AccountCount())
	}

	// a2's file breaks mid-edit: the account stays, unchanged.
	if err := os.WriteFile(filepath.Join(dir, "02.json"), []byte(`{"id":"a2",`), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := store.Reload()
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 0 || store.AccountCount() != 2 {
		t.Fatalf("a broken file removed its account: %+v", res)
	}
	if a, ok := store.GetAccount("a2"); !ok || a.AccessToken != "t2" {
		t.Fatalf("a2 = %+v, %v", a, ok)
	}
	var skipped []string
	for _, s := range res.Skipped {
		skipped = append(skipped, strings.SplitN(s, ":", 2)[0])
	}
	slices.Sort(skipped)
	if strings.Join(skipped, ",") != "02.json,broken.json,dup.json,list.json,noid.json" {
		t.Fatalf("skipped = %v", res.Skipped)
	}
}

// Imports land in canonical files: a matched account keeps its ID and its
// old file is replaced, an account without an ID gets a fresh one.
func TestUpsertAccountsWritesOneCanonicalFilePerAccount(t *testing.T) {
	dir := t.TempDir()
	writeAccountFiles(t, dir, `{"accounts":[
		{"id":"social-1","email":"a@x.com","tenant_url":"`+testTenant+`","access_token":"old","access_token_expiry":2000000000}
	]}`)
	added, updated, err := UpsertAccounts(dir, []Account{
		{Email: "A@x.com", TenantURL: testTenant, AccessToken: "new"},
		{Email: "b@x.com", TenantURL: testTenant, AccessToken: "tb"},
	})
	if err != nil || len(updated) != 1 || updated[0] != "social-1" || len(added) != 1 || !strings.HasPrefix(added[0], "account-") {
		t.Fatalf("added=%v updated=%v err=%v", added, updated, err)
	}
	want := []string{"a@x.com__social-1.json", "b@x.com__" + added[0] + ".json"}
	if got := dirNames(t, dir); !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
	accts, err := LoadAccountsDir(dir)
	if err != nil || len(accts) != 2 || accts[0].AccessToken != "new" {
		t.Fatalf("read back %+v, %v", accts, err)
	}
}

// A hand-named file whose name differs from the canonical one only in case
// is the same file on Windows and macOS: rewriting it must not delete it.
func TestRewritingCaseOnlyDifferentFileNameKeepsTheAccount(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "A@X.COM__social-1.json"), []byte(`{"id":"social-1","email":"a@x.com","tenant_url":"`+testTenant+`","access_token":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := UpsertAccounts(dir, []Account{{ID: "social-1", TenantURL: testTenant, AccessToken: "new"}}); err != nil {
		t.Fatal(err)
	}
	accts, err := LoadAccountsDir(dir)
	if err != nil || len(accts) != 1 || accts[0].AccessToken != "new" || len(dirNames(t, dir)) != 1 {
		t.Fatalf("accounts %+v, files %v, err %v", accts, dirNames(t, dir), err)
	}
}

func TestParseAccountsJSONLeavesMissingIDsForImport(t *testing.T) {
	list, err := ParseAccountsJSONBytes([]byte(`[{"tenant_url":"` + testTenant + `"},{"tenant_url":"` + testTenant + `"}]`))
	if err != nil || len(list) != 2 || list[0].ID != "" || list[1].ID != "" {
		t.Fatalf("got %+v, %v", list, err)
	}
	if _, err := ParseAccountsJSONBytes([]byte(`[{"id":"a","tenant_url":"` + testTenant + `"},{"id":"a","tenant_url":"` + testTenant + `"}]`)); err == nil {
		t.Fatal("duplicate IDs must be refused")
	}
}

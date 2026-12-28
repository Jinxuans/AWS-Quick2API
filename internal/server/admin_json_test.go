package server

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/config"
	"quick2api/internal/quick"
)

func newEmptyPoolServer(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := quick.NewManager(store, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	cfg := config.Default()
	cfg.APIKeys = []string{"sk-test"}
	cfg.AdminAPIKeys = []string{"sk-test-admin"}
	cfg.AccountsDir = dir
	return New(cfg, store, manager)
}

func decodeAdminJSON(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		t.Fatalf("response is not a JSON object: %v\n%s", err, body)
	}
	return root
}

// walkPath finds a nested value by object keys.
func walkPath(t *testing.T, root map[string]any, path ...string) any {
	t.Helper()
	var current any = root
	for _, key := range path {
		object, ok := current.(map[string]any)
		if !ok {
			t.Fatalf("%v: %q is not inside an object", path, key)
		}
		value, ok := object[key]
		if !ok {
			t.Fatalf("%v: key %q is missing", path, key)
		}
		current = value
	}
	return current
}

func requireJSONArray(t *testing.T, root map[string]any, path ...string) {
	t.Helper()
	if _, ok := walkPath(t, root, path...).([]any); !ok {
		t.Fatalf("%v is %#v, want an array", path, walkPath(t, root, path...))
	}
}

func requireJSONObject(t *testing.T, root map[string]any, path ...string) {
	t.Helper()
	if _, ok := walkPath(t, root, path...).(map[string]any); !ok {
		t.Fatalf("%v is %#v, want an object", path, walkPath(t, root, path...))
	}
}

// With an empty pool every list the console reads as an array must encode as
// [], not null; the object fields next to them must stay objects.
func TestEmptyPoolAdminJSONKeepsArrayShapes(t *testing.T) {
	srv := newEmptyPoolServer(t)
	cases := []struct {
		path    string
		arrays  [][]string
		objects [][]string
	}{
		{"/admin/status", [][]string{
			{"accounts"}, {"served_models", "modes"}, {"served_models", "accounts"},
		}, [][]string{{"served_models"}, {"capacity"}}},
		{"/admin/accounts", [][]string{
			{"items"}, {"summary", "alerts"},
		}, [][]string{{"summary", "states"}, {"summary", "regions"}}},
		{"/admin/accounts/summary", [][]string{{"alerts"}}, [][]string{{"states"}, {"regions"}}},
		{"/admin/usage/accounts", [][]string{{"models"}, {"accounts"}}, nil},
		{"/admin/usage/reconcile", [][]string{{"models"}, {"accounts"}}, nil},
		{"/admin/config", [][]string{
			{"fields"}, {"api_keys", "keys"}, {"admin_api_keys", "keys"},
		}, [][]string{{"api_keys"}}},
		{"/admin/prompts", [][]string{{"items"}}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			w := serve(t, srv, http.MethodGet, tc.path, "sk-test-admin", "", nil)
			if w.Code != http.StatusOK {
				t.Fatalf("%s = %d %s", tc.path, w.Code, w.Body.String())
			}
			root := decodeAdminJSON(t, w.Body.Bytes())
			for _, path := range tc.arrays {
				requireJSONArray(t, root, path...)
			}
			for _, path := range tc.objects {
				requireJSONObject(t, root, path...)
			}
		})
	}
}

package quick

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"quick2api/internal/auth"
)

// fakeSkillTenant serves Quick's two skill views and the ws-rpc switches.
// skill_toggle flips the skill and its "skill:" entry, except for ids in
// sticky, whose entry it leaves on (as seen on real accounts).
type fakeSkillTenant struct {
	mu           sync.Mutex
	skills       map[string]bool
	integrations map[string]bool
	sticky       map[string]bool
	calls        []string
}

func (f *fakeSkillTenant) snapshot() (map[string]bool, map[string]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return clone(f.skills), clone(f.integrations)
}

func clone(m map[string]bool) map[string]bool {
	out := make(map[string]bool, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (f *fakeSkillTenant) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var envelope struct {
		EventBody struct {
			InvokeAgent struct {
				Path string          `json:"path"`
				Body json.RawMessage `json:"body"`
			} `json:"invokeAgent"`
		} `json:"eventBody"`
	}
	_ = json.NewDecoder(r.Body).Decode(&envelope)
	f.mu.Lock()
	defer f.mu.Unlock()
	var body any
	switch envelope.EventBody.InvokeAgent.Path {
	case "api/capabilities":
		list := []map[string]any{}
		for id, on := range f.skills {
			list = append(list, map[string]any{"id": id, "enabled": on})
		}
		body = map[string]any{"skills": list, "allToolNames": []string{}}
	case "api/integrations":
		list := []map[string]any{{"id": "quick_suite", "type": "integration", "enabled": true}}
		for id, on := range f.integrations {
			list = append(list, map[string]any{"id": id, "type": "skill", "enabled": on})
		}
		body = map[string]any{"integrations": list}
	case "api/ws-rpc":
		var cmd struct {
			Type    string `json:"type"`
			Payload struct {
				SkillID string `json:"skill_id"`
				ID      string `json:"id"`
				Enabled bool   `json:"enabled"`
			} `json:"payload"`
		}
		_ = json.Unmarshal(envelope.EventBody.InvokeAgent.Body, &cmd)
		switch cmd.Type {
		case "skill_toggle":
			id := cmd.Payload.SkillID
			f.calls = append(f.calls, "skill "+id)
			f.skills[id] = cmd.Payload.Enabled
			if _, ok := f.integrations["skill:"+id]; ok && !f.sticky[id] {
				f.integrations["skill:"+id] = cmd.Payload.Enabled
			}
			body = map[string]any{"frames": []any{map[string]any{"type": "skill_updated", "payload": map[string]any{"skill": map[string]any{"id": id, "enabled": cmd.Payload.Enabled}}}}}
		case "integration_toggle":
			f.calls = append(f.calls, "integration "+cmd.Payload.ID)
			f.integrations[cmd.Payload.ID] = cmd.Payload.Enabled
			body = map[string]any{"frames": []any{map[string]any{"type": "integration_toggle_result", "payload": map[string]any{"success": true}}}}
		}
	}
	encoded, _ := json.Marshal(body)
	apiResp, _ := json.Marshal(map[string]any{"type": "api_response", "status": 200, "body": string(encoded)})
	_ = json.NewEncoder(w).Encode(map[string]any{"eventResponse": map[string]any{"invokeAgentResponse": string(apiResp)}})
}

func newSkillTestManager(t *testing.T) *Manager {
	t.Helper()
	path := filepath.Join(t.TempDir(), "accounts.json")
	_ = os.WriteFile(path, []byte(`{"accounts":[{"id":"a1","tenant_url":"https://127.0.0.1:1","access_token":"at","access_token_expiry":2000000000}]}`), 0o600)
	store, err := auth.NewStore(path, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(store, "QUICK_WORK_DESKTOP_WINDOWS", true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	return mgr
}

func TestDisableAndRestoreCloudSkillsReturnsAccountToItsState(t *testing.T) {
	tenant := &fakeSkillTenant{
		// b's integration entry ignores skill_toggle; c is off as a skill but
		// on as an integration; kb exists only as an integration.
		skills:       map[string]bool{"a": true, "b": true, "c": false, "quick2api": true},
		integrations: map[string]bool{"skill:a": true, "skill:b": true, "skill:c": true, "skill:kb": true, "skill:quick2api": true},
		sticky:       map[string]bool{"b": true},
	}
	srv := httptest.NewServer(tenant)
	defer srv.Close()
	mgr := newSkillTestManager(t)
	acct := auth.Account{ID: "a1", TenantURL: srv.URL, AccessToken: "at"}
	beforeSkills, beforeIntegrations := tenant.snapshot()

	switched, state, err := mgr.DisableCloudSkills(context.Background(), acct)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Enabled) != 0 || state.Total != 4 {
		t.Fatalf("state after disable = %+v, want 0 of 4 on", state)
	}
	skills, integrations := tenant.snapshot()
	for id, on := range skills {
		if on && id != "quick2api" {
			t.Fatalf("skill %s still on: %v", id, skills)
		}
	}
	for id, on := range integrations {
		if on && id != "skill:quick2api" {
			t.Fatalf("integration %s still on: %v", id, integrations)
		}
	}
	if !skills["quick2api"] || !integrations["skill:quick2api"] {
		t.Fatalf("the gateway's own skill was switched off: %v %v", skills, integrations)
	}
	for _, call := range tenant.calls {
		if strings.Contains(call, "quick2api") {
			t.Fatalf("switched the gateway's own skill: %v", tenant.calls)
		}
	}
	got := append(slices.Clone(switched.Skills), switched.Integrations...)
	slices.Sort(got)
	if want := []string{"a", "b", "skill:b", "skill:c", "skill:kb"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("switched = %v, want %v", got, want)
	}

	remaining, state, err := mgr.RestoreCloudSkills(context.Background(), acct, switched)
	if err != nil {
		t.Fatal(err)
	}
	if !remaining.Empty() {
		t.Fatalf("remaining after restore = %+v", remaining)
	}
	skills, integrations = tenant.snapshot()
	if !reflect.DeepEqual(skills, beforeSkills) || !reflect.DeepEqual(integrations, beforeIntegrations) {
		t.Fatalf("restore did not return the account to its state:\n skills %v want %v\n integrations %v want %v", skills, beforeSkills, integrations, beforeIntegrations)
	}
	if len(state.Enabled) != 4 {
		t.Fatalf("state after restore = %+v", state)
	}
}

func TestFetchUsageReportsInnerRouteFailure(t *testing.T) {
	// The tunnel answers 200 even when the route behind it failed.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiResp, _ := json.Marshal(map[string]any{"type": "api_response", "status": 404, "body": "404: Not Found"})
		_ = json.NewEncoder(w).Encode(map[string]any{"eventResponse": map[string]any{"invokeAgentResponse": string(apiResp)}})
	}))
	defer srv.Close()
	mgr := newSkillTestManager(t)
	_, err := mgr.FetchUsage(context.Background(), auth.Account{ID: "a1", TenantURL: srv.URL, AccessToken: "at"})
	if err == nil || !strings.Contains(err.Error(), "profile/usage failed (404)") {
		t.Fatalf("err = %v", err)
	}
}

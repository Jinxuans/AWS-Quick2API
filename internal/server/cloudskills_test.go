package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/config"
	"quick2api/internal/quick"
)

// skillTenant fakes Quick's skill views and ws-rpc switches, one account per
// bearer token.
type skillTenant struct {
	mu     sync.Mutex
	skills map[string]map[string]bool // token -> skill id -> enabled
}

func (f *skillTenant) on(token string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var on []string
	for id, enabled := range f.skills[token] {
		if enabled {
			on = append(on, id)
		}
	}
	return on
}

func (f *skillTenant) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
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
	skills := f.skills[token]
	var body any
	switch envelope.EventBody.InvokeAgent.Path {
	case "api/capabilities":
		list := []map[string]any{}
		for id, on := range skills {
			list = append(list, map[string]any{"id": id, "enabled": on})
		}
		body = map[string]any{"skills": list}
	case "api/integrations":
		list := []map[string]any{}
		for id, on := range skills {
			list = append(list, map[string]any{"id": "skill:" + id, "type": "skill", "enabled": on})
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
		if cmd.Type == "skill_toggle" {
			skills[cmd.Payload.SkillID] = cmd.Payload.Enabled
			body = map[string]any{"frames": []any{map[string]any{"type": "skill_updated", "payload": map[string]any{"skill": map[string]any{"enabled": cmd.Payload.Enabled}}}}}
		} else {
			skills[strings.TrimPrefix(cmd.Payload.ID, "skill:")] = cmd.Payload.Enabled
			body = map[string]any{"frames": []any{map[string]any{"type": "integration_toggle_result", "payload": map[string]any{"success": true}}}}
		}
	}
	f.mu.Unlock()
	encoded, _ := json.Marshal(body)
	apiResp, _ := json.Marshal(map[string]any{"type": "api_response", "status": 200, "body": string(encoded)})
	_ = json.NewEncoder(w).Encode(map[string]any{"eventResponse": map[string]any{"invokeAgentResponse": string(apiResp)}})
}

func skillAccountJSON(id, tenant, token string, extra string) string {
	return fmt.Sprintf(`{"id":%q,"tenant_url":%q,"access_token":%q,"access_token_expiry":2000000000%s}`, id, tenant, token, extra)
}

func TestCloudSkillsSweepDisablesNewAndExistingAccountsButNotRestoredOnes(t *testing.T) {
	tenant := &skillTenant{skills: map[string]map[string]bool{}}
	for _, token := range []string{"ta", "tm", "td", "tn"} {
		tenant.skills[token] = map[string]bool{"browser": true, "canvas_pptx": true}
	}
	srv := httptest.NewServer(tenant)
	defer srv.Close()

	accPath := filepath.Join(t.TempDir(), "accounts.json")
	accounts := []string{
		skillAccountJSON("a", srv.URL, "ta", ""),
		skillAccountJSON("m", srv.URL, "tm", `,"cloud_skills_manual":true`),
		skillAccountJSON("d", srv.URL, "td", `,"disabled":true`),
	}
	if err := os.WriteFile(accPath, []byte(`{"accounts":[`+strings.Join(accounts, ",")+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewStore(accPath, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := quick.NewManager(store, "QUICK_WORK_DESKTOP_WINDOWS", true, "", false)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.AdminAPIKeys = []string{"sk-admin"}
	cfg.AccountsFile = accPath
	cfg.CloudSkillsAutoDisable = true
	s := New(cfg, store, mgr)
	ctx := context.Background()

	// Startup sweep: the disabled account is queued too, to show it is skipped.
	s.queueCloudSkills(append(s.enabledAccountIDs(), "d")...)
	s.drainCloudSkills(ctx)
	if on := tenant.on("ta"); len(on) != 0 {
		t.Fatalf("existing account still has %v on", on)
	}
	if len(tenant.on("tm")) != 2 || len(tenant.on("td")) != 2 {
		t.Fatalf("sweep touched the restored or the disabled account: m=%v d=%v", tenant.on("tm"), tenant.on("td"))
	}

	// An account added the way OAuth login and import add one is swept.
	if _, _, err := auth.UpsertAccountsFile(accPath, []auth.Account{{ID: "n", TenantURL: srv.URL, AccessToken: "tn", AccessTokenExpiry: 2000000000}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReloadAccounts(); err != nil {
		t.Fatal(err)
	}
	s.drainCloudSkills(ctx)
	if on := tenant.on("tn"); len(on) != 0 {
		t.Fatalf("added account still has %v on", on)
	}

	admin := func(id, action string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/admin/accounts/cloud-skills", strings.NewReader(fmt.Sprintf(`{"id":%q,"action":%q}`, id, action)))
		req.Header.Set("Authorization", "Bearer sk-admin")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", action, id, w.Code, w.Body.String())
		}
	}

	// Restoring by hand takes the account out of the sweep...
	admin("a", "restore")
	if acct, _ := store.GetAccount("a"); !acct.CloudSkillsManual || len(tenant.on("ta")) != 2 {
		t.Fatalf("restore: manual=%v on=%v", acct.CloudSkillsManual, tenant.on("ta"))
	}
	s.queueCloudSkills(s.enabledAccountIDs()...)
	s.drainCloudSkills(ctx)
	if on := tenant.on("ta"); len(on) != 2 {
		t.Fatalf("sweep switched off a restored account: %v", on)
	}

	// ...until it is switched off by hand again.
	admin("a", "disable")
	if acct, _ := store.GetAccount("a"); acct.CloudSkillsManual || len(tenant.on("ta")) != 0 {
		t.Fatalf("disable: manual=%v on=%v", acct.CloudSkillsManual, tenant.on("ta"))
	}
}

package quick

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/clientversion"
	"quick2api/internal/netproxy"
)

// maxAPIResponseBytes caps one qbs-event response; api/capabilities alone is
// about 200 KB.
const maxAPIResponseBytes = 8 << 20

// invokeAgent calls one Quick cloud API route through the qbs-event tunnel
// and returns the route's JSON body. The tunnel answers HTTP 200 for routes
// that failed, so the api_response status inside it decides.
func (m *Manager) invokeAgent(ctx context.Context, acct auth.Account, method, path string, body any) (json.RawMessage, error) {
	return m.invokeAgentQuery(ctx, acct, method, path, nil, body)
}

// invokeAgentQuery is invokeAgent with the route's own query parameters,
// such as the name of the agent file a request is about.
func (m *Manager) invokeAgentQuery(ctx context.Context, acct auth.Account, method, path string, query map[string]string, body any) (json.RawMessage, error) {
	if body == nil {
		body = map[string]any{}
	}
	if acct.IsGateway() {
		return m.gatewayInvokeAgentQuery(ctx, acct, method, path, query, body)
	}
	params := map[string]string{"_method": method, "surfaceType": surfaceType, "appVersion": clientversion.Version}
	for key, value := range query {
		params[key] = value
	}
	rawBody, err := json.Marshal(map[string]any{
		"eventType": "invokeAgent",
		"eventBody": map[string]any{
			"invokeAgent": map[string]any{
				"path":             path,
				"queryParams":      params,
				"body":             body,
				"outpostId":        stableOutpostID(acct),
				"workingSessionId": NewUUID(),
			},
		},
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, acct.TenantURL+"/integration/quick-work/qbs-event", bytes.NewReader(rawBody))
	if err != nil {
		return nil, err
	}
	setQuickHeaders(req, acct, "application/json")
	effProxy := m.effectiveProxy(acct)
	hc, err := m.httpClientForProxy(effProxy)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, netproxy.SanitizeError(err, effProxy)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxAPIResponseBytes {
		return nil, fmt.Errorf("qbs-event %s response exceeds %d bytes", path, maxAPIResponseBytes)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, &AuthError{Status: resp.StatusCode, Msg: string(raw)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("qbs-event %s failed (%d): %s", path, resp.StatusCode, truncate(string(raw), 300))
	}
	return unwrapAPIResponse(path, raw)
}

// unwrapAPIResponse peels the qbs-event envelope: eventResponse →
// invokeAgentResponse (often a JSON string) → api_response → body (a JSON
// string again).
func unwrapAPIResponse(path string, raw []byte) (json.RawMessage, error) {
	var outer struct {
		ErrorMessage  string `json:"errorMessage"`
		EventResponse struct {
			InvokeAgentResponse json.RawMessage `json:"invokeAgentResponse"`
		} `json:"eventResponse"`
	}
	if err := json.Unmarshal(raw, &outer); err != nil {
		return nil, fmt.Errorf("qbs-event %s returned invalid JSON: %w", path, err)
	}
	if outer.ErrorMessage != "" {
		return nil, fmt.Errorf("qbs-event %s: %s", path, outer.ErrorMessage)
	}
	inner := json.RawMessage(raw)
	if len(outer.EventResponse.InvokeAgentResponse) > 0 {
		inner = unquoteJSON(outer.EventResponse.InvokeAgentResponse)
	}
	var api struct {
		Type   string          `json:"type"`
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	}
	if json.Unmarshal(inner, &api) != nil || api.Type != "api_response" {
		if !json.Valid(inner) {
			return nil, fmt.Errorf("qbs-event %s returned a non-JSON result", path)
		}
		return inner, nil
	}
	body := unquoteJSON(api.Body)
	if api.Status != 0 && (api.Status < 200 || api.Status >= 300) {
		return nil, fmt.Errorf("Quick %s failed (%d): %s", path, api.Status, truncate(string(body), 200))
	}
	if !json.Valid(body) {
		return nil, fmt.Errorf("Quick %s returned a non-JSON body: %s", path, truncate(string(body), 200))
	}
	return body, nil
}

// unquoteJSON returns the document a JSON string holds, or raw unchanged
// when it is not a string.
func unquoteJSON(raw json.RawMessage) json.RawMessage {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return json.RawMessage(text)
	}
	return raw
}

// Quick keeps two switches per built-in skill: the skill's own (api/capabilities,
// flipped by skill_toggle) and its "skill:<id>" entry among the integrations
// (api/integrations, flipped by integration_toggle). skill_toggle usually
// flips both, but accounts are seen with the two out of step, and some
// entries exist only as integrations, so both views are read and switched.
const (
	toggleSkill       = "skill_toggle"
	toggleIntegration = "integration_toggle"
	integrationPrefix = "skill:"
)

type cloudSkillView struct {
	skills       map[string]bool // skill id -> enabled
	integrations map[string]bool // "skill:<id>" -> enabled
}

// protectedSkill guards the skill Quick builds from the gateway's own device
// tools: switching it off would hide every client tool from the model.
func protectedSkill(id string) bool {
	id = strings.TrimPrefix(id, integrationPrefix)
	return strings.HasPrefix(id, "mcp__") || strings.Contains(id, strings.TrimPrefix(connectorName, "mcp__"))
}

func (m *Manager) readCloudSkills(ctx context.Context, acct auth.Account) (cloudSkillView, error) {
	raw, err := m.invokeAgent(ctx, acct, http.MethodGet, "api/capabilities", nil)
	if err != nil {
		return cloudSkillView{}, err
	}
	var caps struct {
		Skills *[]struct {
			ID      string `json:"id"`
			Enabled bool   `json:"enabled"`
		} `json:"skills"`
	}
	if err := json.Unmarshal(raw, &caps); err != nil || caps.Skills == nil {
		return cloudSkillView{}, fmt.Errorf("Quick api/capabilities returned no skill list")
	}
	raw, err = m.invokeAgent(ctx, acct, http.MethodGet, "api/integrations", nil)
	if err != nil {
		return cloudSkillView{}, err
	}
	var integ struct {
		Integrations *[]struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Enabled bool   `json:"enabled"`
		} `json:"integrations"`
	}
	if err := json.Unmarshal(raw, &integ); err != nil || integ.Integrations == nil {
		return cloudSkillView{}, fmt.Errorf("Quick api/integrations returned no integration list")
	}
	view := cloudSkillView{skills: map[string]bool{}, integrations: map[string]bool{}}
	for _, s := range *caps.Skills {
		if s.ID != "" && !protectedSkill(s.ID) {
			view.skills[s.ID] = s.Enabled
		}
	}
	for _, it := range *integ.Integrations {
		if it.Type == "skill" && strings.HasPrefix(it.ID, integrationPrefix) && !protectedSkill(it.ID) {
			view.integrations[it.ID] = it.Enabled
		}
	}
	return view, nil
}

// summary merges both views by bare skill id: a skill counts as on while
// either switch is on.
func (v cloudSkillView) summary() *auth.CloudSkills {
	on := make(map[string]bool, len(v.skills)+len(v.integrations))
	for id, enabled := range v.skills {
		on[id] = on[id] || enabled
	}
	for id, enabled := range v.integrations {
		bare := strings.TrimPrefix(id, integrationPrefix)
		on[bare] = on[bare] || enabled
	}
	out := &auth.CloudSkills{Enabled: []string{}, Total: len(on), CheckedAt: time.Now().Unix()}
	for id, enabled := range on {
		if enabled {
			out.Enabled = append(out.Enabled, id)
		}
	}
	sort.Strings(out.Enabled)
	return out
}

// toggleCloudSkill sends one switch through api/ws-rpc and requires Quick's
// confirmation frame. Quick also confirms ids it does not know, so callers
// read the state back to learn the outcome.
func (m *Manager) toggleCloudSkill(ctx context.Context, acct auth.Account, kind, id string, enabled bool) error {
	payload := map[string]any{"skill_id": id, "enabled": enabled}
	if kind == toggleIntegration {
		payload = map[string]any{"id": id, "enabled": enabled, "surfaceType": surfaceType}
	}
	raw, err := m.invokeAgent(ctx, acct, http.MethodPost, "api/ws-rpc", map[string]any{"type": kind, "payload": payload})
	if err != nil {
		return err
	}
	var reply struct {
		Frames []struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		} `json:"frames"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return fmt.Errorf("Quick %s %s returned no frames", kind, id)
	}
	for _, frame := range reply.Frames {
		body := unquoteJSON(frame.Payload)
		switch frame.Type {
		case "skill_updated":
			var updated struct {
				Skill struct {
					Enabled bool `json:"enabled"`
				} `json:"skill"`
			}
			if kind == toggleSkill && json.Unmarshal(body, &updated) == nil && updated.Skill.Enabled == enabled {
				return nil
			}
		case "integration_toggle_result":
			var result struct {
				Success bool `json:"success"`
			}
			if kind == toggleIntegration && json.Unmarshal(body, &result) == nil && result.Success {
				return nil
			}
		case "status", "error":
			return fmt.Errorf("Quick refused %s %s: %s", kind, id, truncate(string(body), 200))
		}
	}
	return fmt.Errorf("Quick did not confirm %s %s", kind, id)
}

// CloudSkills reads which built-in Quick skills are on for an account.
func (m *Manager) CloudSkills(ctx context.Context, acct auth.Account) (*auth.CloudSkills, error) {
	view, err := m.readCloudSkills(ctx, acct)
	if err != nil {
		return nil, err
	}
	return view.summary(), nil
}

// DisableCloudSkills switches off every built-in skill still on in either of
// Quick's views. switched lists every switch it tried, all of which were on
// before, so switching them back on restores the account even after a
// failure partway; it is returned with the error. state is the read after
// the last switch and nil when that read failed.
func (m *Manager) DisableCloudSkills(ctx context.Context, acct auth.Account) (switched *auth.CloudSkillsRestore, state *auth.CloudSkills, err error) {
	view, err := m.readCloudSkills(ctx, acct)
	if err != nil {
		return nil, nil, err
	}
	switched = &auth.CloudSkillsRestore{}
	triedSkill := map[string]bool{}
	triedIntegration := map[string]bool{}
	// The second pass catches integration entries skill_toggle left on.
	for pass := range 2 {
		calls := 0
		for _, id := range sortedKeys(view.skills) {
			if !view.skills[id] || triedSkill[id] {
				continue
			}
			triedSkill[id] = true
			switched.Skills = append(switched.Skills, id)
			calls++
			if err := m.toggleCloudSkill(ctx, acct, toggleSkill, id, false); err != nil {
				return switched, nil, err
			}
		}
		for _, id := range sortedKeys(view.integrations) {
			if !view.integrations[id] || triedIntegration[id] {
				continue
			}
			if pass == 0 && triedSkill[strings.TrimPrefix(id, integrationPrefix)] {
				continue
			}
			triedIntegration[id] = true
			switched.Integrations = append(switched.Integrations, id)
			calls++
			if err := m.toggleCloudSkill(ctx, acct, toggleIntegration, id, false); err != nil {
				return switched, nil, err
			}
		}
		if calls == 0 {
			break
		}
		if view, err = m.readCloudSkills(ctx, acct); err != nil {
			return switched, nil, err
		}
	}
	return switched, view.summary(), nil
}

// RestoreCloudSkills switches back on what DisableCloudSkills switched off.
// remaining is what a final read still shows off (ids Quick no longer lists
// are dropped); when that read fails it is every switch not confirmed.
func (m *Manager) RestoreCloudSkills(ctx context.Context, acct auth.Account, list *auth.CloudSkillsRestore) (remaining *auth.CloudSkillsRestore, state *auth.CloudSkills, err error) {
	remaining = &auth.CloudSkillsRestore{}
	var callErr error
	for i, id := range list.Skills {
		if callErr = m.toggleCloudSkill(ctx, acct, toggleSkill, id, true); callErr != nil {
			remaining.Skills = append(remaining.Skills, list.Skills[i:]...)
			remaining.Integrations = append(remaining.Integrations, list.Integrations...)
			break
		}
	}
	if callErr == nil {
		for i, id := range list.Integrations {
			if callErr = m.toggleCloudSkill(ctx, acct, toggleIntegration, id, true); callErr != nil {
				remaining.Integrations = append(remaining.Integrations, list.Integrations[i:]...)
				break
			}
		}
	}
	view, readErr := m.readCloudSkills(ctx, acct)
	if readErr != nil {
		return remaining, nil, errors.Join(callErr, readErr)
	}
	remaining = &auth.CloudSkillsRestore{}
	for _, id := range list.Skills {
		if enabled, listed := view.skills[id]; listed && !enabled {
			remaining.Skills = append(remaining.Skills, id)
		}
	}
	for _, id := range list.Integrations {
		if enabled, listed := view.integrations[id]; listed && !enabled {
			remaining.Integrations = append(remaining.Integrations, id)
		}
	}
	return remaining, view.summary(), callErr
}

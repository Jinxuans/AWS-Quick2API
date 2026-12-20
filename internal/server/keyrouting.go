package server

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"quick2api/internal/apikeys"
	"quick2api/internal/auth"
)

// Active API keys with account routing, sorted by their console id so owner
// selection for display is deterministic.
type activeKeyRoute struct {
	storeID string // apikeys.ID(key), the policy file's key
	viewID  string // keyID(key), the console's short id
	masked  string
	name    string
	routing *apikeys.AccountRouting
}

func (s *Server) activeKeyRoutes() []activeKeyRoute {
	if s.keys == nil {
		return nil
	}
	var out []activeKeyRoute
	for _, k := range s.conf().APIKeys {
		p, _ := s.keys.Lookup(k)
		if p == nil || p.AccountRouting == nil {
			continue
		}
		routing, err := apikeys.CleanAccountRouting(p.AccountRouting)
		if err != nil || routing == nil {
			continue
		}
		out = append(out, activeKeyRoute{
			storeID: apikeys.ID(k),
			viewID:  keyID(k),
			masked:  maskKey(k),
			name:    strings.TrimSpace(p.Name),
			routing: routing,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].viewID < out[j].viewID })
	return out
}

// keyBindingRef names the API key an account is exclusively bound to.
type keyBindingRef struct {
	ID     string `json:"id"`
	Masked string `json:"masked,omitempty"`
	Name   string `json:"name,omitempty"`
}

// exclusiveAccountOwners maps each exclusively bound account to its owner.
func (s *Server) exclusiveAccountOwners() map[string]keyBindingRef {
	out := map[string]keyBindingRef{}
	for _, rt := range s.activeKeyRoutes() {
		if rt.routing.Shared {
			continue
		}
		ref := keyBindingRef{ID: rt.viewID, Masked: rt.masked, Name: rt.name}
		for _, id := range rt.routing.Accounts {
			if _, exists := out[id]; !exists {
				out[id] = ref
			}
		}
	}
	return out
}

func (s *Server) reservedAccountIDs() []string {
	owners := s.exclusiveAccountOwners()
	ids := make([]string, 0, len(owners))
	for id := range owners {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// syncReservedAccounts tells the warm-spare pool which accounts are outside
// the global pool, so it neither dials nor hands out spares for them.
func (s *Server) syncReservedAccounts() {
	if s.manager != nil {
		s.manager.SetReservedAccounts(s.reservedAccountIDs())
	}
}

// keyAccountSelector derives the request's account selector from the key in
// ctx and every active key's routing. Exclusively bound accounts are opaque
// to other keys and to the global pool; shared allowlists leave accounts in
// the global pool.
func (s *Server) keyAccountSelector(ctx context.Context) *auth.AccountSelector {
	currentKey := requestKey(ctx)
	currentID := ""
	var current *apikeys.AccountRouting
	if currentKey != "" {
		currentID = apikeys.ID(currentKey)
		if s.keys != nil {
			if p, _ := s.keys.Lookup(currentKey); p != nil && p.AccountRouting != nil {
				cleaned, err := apikeys.CleanAccountRouting(p.AccountRouting)
				if err != nil {
					// A hand-edited invalid rule must never silently fall back
					// to the global pool; this key gets no account.
					return &auth.AccountSelector{Allowed: map[string]bool{}}
				}
				current = cleaned
			}
		}
	}
	routes := s.activeKeyRoutes()
	if len(routes) == 0 {
		return nil
	}
	exclusive := map[string]map[string]bool{}
	for _, rt := range routes {
		if currentKey != "" && rt.storeID == currentID {
			current = rt.routing
		}
		if rt.routing.Shared {
			continue
		}
		for _, id := range rt.routing.Accounts {
			if exclusive[id] == nil {
				exclusive[id] = map[string]bool{}
			}
			exclusive[id][rt.storeID] = true
		}
	}
	foreignOwned := func(accountID string) bool {
		owners := exclusive[accountID]
		if len(owners) == 0 {
			return false
		}
		if currentID == "" {
			return true
		}
		for owner := range owners {
			if owner != currentID {
				return true
			}
		}
		return false
	}
	if current == nil || (current.Mode != apikeys.AccountRouteFixed && current.Mode != apikeys.AccountRouteWeighted) {
		denied := make(map[string]bool, len(exclusive))
		for id := range exclusive {
			denied[id] = true
		}
		if len(denied) == 0 {
			return nil
		}
		return &auth.AccountSelector{Denied: denied}
	}
	allowed := make(map[string]bool, len(current.Accounts))
	var weights map[string]int
	if current.Mode == apikeys.AccountRouteWeighted {
		weights = make(map[string]int, len(current.Accounts))
	}
	for _, id := range current.Accounts {
		if foreignOwned(id) {
			continue
		}
		allowed[id] = true
		if weights != nil {
			w := current.Weights[id]
			if w <= 0 {
				w = 1
			}
			weights[id] = w
		}
	}
	return &auth.AccountSelector{Allowed: allowed, Weights: weights}
}

// keyAccountSelectorFromContext reads the selector resolved once for this
// request, falling back to computing it from ctx (handy for direct startTurn
// callers in tests).
func (s *Server) keyAccountSelectorFromContext(ctx context.Context) *auth.AccountSelector {
	if h, ok := ctx.Value(keySelectorCtx{}).(keySelectorHolder); ok {
		return h.sel
	}
	return s.keyAccountSelector(ctx)
}

type keySelectorCtx struct{}
type keySelectorHolder struct{ sel *auth.AccountSelector }

func withKeySelector(ctx context.Context, sel *auth.AccountSelector) context.Context {
	return context.WithValue(ctx, keySelectorCtx{}, keySelectorHolder{sel: sel})
}

// validateKeyRouting checks account existence and exclusivity conflicts for a
// cleaned routing rule being attached to currentKey.
func (s *Server) validateKeyRouting(currentKey string, routing *apikeys.AccountRouting) error {
	if routing == nil {
		return nil
	}
	if s.store != nil {
		for _, id := range routing.Accounts {
			if _, ok := s.store.GetAccount(id); !ok {
				return fmt.Errorf("account %q does not exist", id)
			}
		}
	}
	currentID := apikeys.ID(currentKey)
	selected := make(map[string]bool, len(routing.Accounts))
	for _, id := range routing.Accounts {
		selected[id] = true
	}
	for _, rt := range s.activeKeyRoutes() {
		if rt.storeID == currentID {
			continue
		}
		for _, id := range rt.routing.Accounts {
			if !selected[id] {
				continue
			}
			owner := "API key #" + rt.viewID
			if rt.name != "" {
				owner += " (" + rt.name + ")"
			}
			if !routing.Shared {
				return fmt.Errorf("account %q is already selected by %s; remove it there before binding it exclusively", id, owner)
			}
			if !rt.routing.Shared {
				return fmt.Errorf("account %q is exclusively bound to %s", id, owner)
			}
		}
	}
	return nil
}

// attachAccountBindings fills BoundKey on account rows that are exclusively
// bound to an API key.
func (s *Server) attachAccountBindings(rows []accountRow) {
	if len(rows) == 0 {
		return
	}
	owners := s.exclusiveAccountOwners()
	for i := range rows {
		if ref, ok := owners[rows[i].ID]; ok {
			cp := ref
			rows[i].BoundKey = &cp
		}
	}
}

func (s *Server) accountRowWithBinding(st auth.AccountStatus, slim bool) accountRow {
	row := s.newAccountRow(st, slim)
	if ref, ok := s.exclusiveAccountOwners()[st.ID]; ok {
		cp := ref
		row.BoundKey = &cp
	}
	return row
}

type keyRoutingAccountOption struct {
	ID           string          `json:"id"`
	Email        string          `json:"email,omitempty"`
	DisplayName  string          `json:"display_name,omitempty"`
	Provider     string          `json:"provider,omitempty"`
	Edition      string          `json:"edition,omitempty"`
	Quota        *auth.QuotaInfo `json:"quota,omitempty"`
	Region       string          `json:"region,omitempty"`
	Disabled     bool            `json:"disabled,omitempty"`
	State        string          `json:"state"`
	Tags         []string        `json:"tags,omitempty"`
	ExclusiveKey *keyBindingRef  `json:"exclusive_key,omitempty"`
}

// handleAdminKeyRoutingOptions lists accounts for the console's key routing
// picker, including which accounts are exclusively bound to which key.
func (s *Server) handleAdminKeyRoutingOptions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only GET is allowed.")
		return
	}
	owners := s.exclusiveAccountOwners()
	accounts := make([]keyRoutingAccountOption, 0)
	for _, st := range s.store.Statuses() {
		opt := keyRoutingAccountOption{
			ID:          st.ID,
			Email:       st.Email,
			DisplayName: st.DisplayName,
			Provider:    st.Provider,
			Edition:     st.Edition,
			Quota:       st.Quota,
			Region:      st.Region,
			Disabled:    st.Disabled,
			State:       accountState(st),
			Tags:        append([]string(nil), st.Tags...),
		}
		if ref, ok := owners[st.ID]; ok {
			cp := ref
			opt.ExclusiveKey = &cp
		}
		accounts = append(accounts, opt)
	}
	sort.Slice(accounts, func(i, j int) bool {
		ni := accounts[i].Email
		if ni == "" {
			ni = accounts[i].ID
		}
		nj := accounts[j].Email
		if nj == "" {
			nj = accounts[j].ID
		}
		if ni == nj {
			return accounts[i].ID < accounts[j].ID
		}
		return ni < nj
	})
	writeJSON(w, http.StatusOK, map[string]any{"accounts": accounts})
}

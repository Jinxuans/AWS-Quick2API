package server

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"quick2api/internal/apikeys"
	"quick2api/internal/auth"
	"quick2api/internal/models"
)

// Active API keys with account routing, sorted by their console id so owner
// selection for display is deterministic.
type activeKeyRoute struct {
	storeID        string // apikeys.ID(key), the policy file's key
	viewID         string // keyID(key), the console's short id
	masked         string
	name           string
	defaultRouting *apikeys.AccountRouting
	modelRouting   []apikeys.ModelAccountRouting
}

// routingPools returns every account routing pool owned by this key: the
// default pool plus every per-model rule.
func (rt activeKeyRoute) routingPools() []*apikeys.AccountRouting {
	pools := make([]*apikeys.AccountRouting, 0, 1+len(rt.modelRouting))
	if rt.defaultRouting != nil {
		pools = append(pools, rt.defaultRouting)
	}
	for i := range rt.modelRouting {
		pools = append(pools, &rt.modelRouting[i].AccountRouting)
	}
	return pools
}

// routingForModel returns the per-model rule matching the request, or the
// key's default pool when no model rule matches.
func (rt activeKeyRoute) routingForModel(requested, canonical string) *apikeys.AccountRouting {
	if r := apikeys.ModelRoutingFor(rt.modelRouting, requested, canonical); r != nil {
		return r
	}
	return rt.defaultRouting
}

func (s *Server) activeKeyRoutes() []activeKeyRoute {
	if s.keys == nil {
		return nil
	}
	var out []activeKeyRoute
	for _, k := range s.conf().APIKeys {
		p, _ := s.keys.Lookup(k)
		if p == nil {
			continue
		}
		defaultRouting, _ := apikeys.CleanAccountRouting(p.AccountRouting)
		modelRouting, _ := apikeys.CleanModelAccountRouting(p.ModelAccountRouting)
		if defaultRouting == nil && len(modelRouting) == 0 {
			continue
		}
		out = append(out, activeKeyRoute{
			storeID:        apikeys.ID(k),
			viewID:         keyID(k),
			masked:         maskKey(k),
			name:           strings.TrimSpace(p.Name),
			defaultRouting: defaultRouting,
			modelRouting:   modelRouting,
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
// A key owns an account exclusively when any of its routing pools (default
// or per-model) selects it without Shared.
func (s *Server) exclusiveAccountOwners() map[string]keyBindingRef {
	out := map[string]keyBindingRef{}
	for _, rt := range s.activeKeyRoutes() {
		ref := keyBindingRef{ID: rt.viewID, Masked: rt.masked, Name: rt.name}
		for _, pool := range rt.routingPools() {
			if pool.Shared {
				continue
			}
			for _, id := range pool.Accounts {
				if _, exists := out[id]; !exists {
					out[id] = ref
				}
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

// keyAccountSelector derives the request's account selector for keys without
// a model context. It is equivalent to keyAccountSelectorForModel with an
// empty requested and canonical model, so the key's default routing applies.
func (s *Server) keyAccountSelector(ctx context.Context) *auth.AccountSelector {
	return s.keyAccountSelectorForModel(ctx, "", "")
}

// keyAccountSelectorForModel derives the request's account selector from the
// key in ctx, the request's model and every active key's routing. A matching
// per-model rule overrides the key's default routing for this request.
// Exclusively bound accounts are opaque to other keys and to the global pool;
// shared allowlists leave accounts in the global pool. When no rule applies,
// the global pool excludes every exclusively bound account (including those
// owned by the current key for other models).
func (s *Server) keyAccountSelectorForModel(ctx context.Context, requested, canonical string) *auth.AccountSelector {
	currentKey := requestKey(ctx)
	currentID := ""
	var current *apikeys.AccountRouting
	if currentKey != "" {
		currentID = apikeys.ID(currentKey)
		if s.keys != nil {
			if p, _ := s.keys.Lookup(currentKey); p != nil {
				defaultRouting, err := apikeys.CleanAccountRouting(p.AccountRouting)
				if err != nil {
					// A hand-edited invalid rule must never silently fall back
					// to the global pool; this key gets no account.
					return &auth.AccountSelector{Allowed: map[string]bool{}}
				}
				modelRouting, err := apikeys.CleanModelAccountRouting(p.ModelAccountRouting)
				if err != nil {
					return &auth.AccountSelector{Allowed: map[string]bool{}}
				}
				current = apikeys.ModelRoutingFor(modelRouting, requested, canonical)
				if current == nil {
					current = defaultRouting
				}
			}
		}
	}
	routes := s.activeKeyRoutes()
	if len(routes) == 0 {
		return nil
	}
	exclusive := map[string]map[string]bool{}
	for _, rt := range routes {
		for _, pool := range rt.routingPools() {
			if pool.Shared {
				continue
			}
			for _, id := range pool.Accounts {
				if exclusive[id] == nil {
					exclusive[id] = map[string]bool{}
				}
				exclusive[id][rt.storeID] = true
			}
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
// request, falling back to computing it from ctx and the target model (handy
// for direct startTurn callers in tests).
func (s *Server) keyAccountSelectorFromContext(ctx context.Context, requested, canonical string) *auth.AccountSelector {
	if h, ok := ctx.Value(keySelectorCtx{}).(keySelectorHolder); ok {
		return h.sel
	}
	return s.keyAccountSelectorForModel(ctx, requested, canonical)
}

type keySelectorCtx struct{}
type keySelectorHolder struct{ sel *auth.AccountSelector }

func withKeySelector(ctx context.Context, sel *auth.AccountSelector) context.Context {
	return context.WithValue(ctx, keySelectorCtx{}, keySelectorHolder{sel: sel})
}

// validateKeyRouting checks account existence and exclusivity conflicts for
// all cleaned routing pools (default and per-model) being attached to
// currentKey.
func (s *Server) validateKeyRouting(currentKey string, pools []*apikeys.AccountRouting) error {
	if len(pools) == 0 {
		return nil
	}
	if s.store != nil {
		for _, routing := range pools {
			if routing == nil {
				continue
			}
			for _, id := range routing.Accounts {
				if _, ok := s.store.GetAccount(id); !ok {
					return fmt.Errorf("account %q does not exist", id)
				}
			}
		}
	}
	currentID := apikeys.ID(currentKey)
	routes := s.activeKeyRoutes()
	for _, routing := range pools {
		if routing == nil {
			continue
		}
		selected := make(map[string]bool, len(routing.Accounts))
		for _, id := range routing.Accounts {
			selected[id] = true
		}
		for _, rt := range routes {
			if rt.storeID == currentID {
				continue
			}
			for _, other := range rt.routingPools() {
				if other == nil {
					continue
				}
				for _, id := range other.Accounts {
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
					if !other.Shared {
						return fmt.Errorf("account %q is exclusively bound to %s", id, owner)
					}
				}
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

// keyRoutingModelOption is one model choice for the console's per-model
// routing picker. Kind is "tier" for the three catalog models and "route"
// for a configured model alias; Tier names the target tier of an alias.
type keyRoutingModelOption struct {
	Name string `json:"name"`
	Tier string `json:"tier,omitempty"`
	Kind string `json:"kind"`
}

// routingModelOptions returns the three underlying catalog models first
// (in catalog order), then every configured model alias sorted by name.
func routingModelOptions() []keyRoutingModelOption {
	seen := map[string]bool{}
	out := make([]keyRoutingModelOption, 0, len(models.Catalog)+len(models.Routes()))
	add := func(opt keyRoutingModelOption) {
		name := strings.TrimSpace(opt.Name)
		if name == "" || seen[strings.ToLower(name)] {
			return
		}
		seen[strings.ToLower(name)] = true
		opt.Name = name
		out = append(out, opt)
	}
	for _, spec := range models.Catalog {
		add(keyRoutingModelOption{Name: spec.ID, Kind: "tier"})
	}
	routes := models.Routes()
	sort.Slice(routes, func(i, j int) bool { return strings.ToLower(routes[i].Pattern) < strings.ToLower(routes[j].Pattern) })
	for _, route := range routes {
		add(keyRoutingModelOption{Name: route.Pattern, Tier: route.Tier, Kind: "route"})
	}
	return out
}

// handleAdminKeyRoutingOptions lists accounts for the console's key routing
// picker, including which accounts are exclusively bound to which key, and
// the model names available for per-model rules.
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
	writeJSON(w, http.StatusOK, map[string]any{"accounts": accounts, "models": routingModelOptions()})
}

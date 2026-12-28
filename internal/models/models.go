package models

import (
	"fmt"
	"strings"
	"sync/atomic"
)

// ModelSpec is one Quick tier exposed on /v1/models.
type ModelSpec struct {
	ID                string `json:"id"`
	AgentMode         string `json:"-"`
	MaxEffort         string `json:"-"` // highest thinking_effort the tier takes; higher values are lowered to it
	OwnedBy           string `json:"owned_by"`
	ContextWindow     int    `json:"context_window"`
	MaxOutputTokens   int    `json:"max_output_tokens"`
	SupportsImages    bool   `json:"supports_images"`
	SupportsToolCall  bool   `json:"supports_tool_call"`
	SupportsReasoning bool   `json:"supports_reasoning"`
}

// effortRank orders Quick's thinking_effort values.
var effortRank = map[string]int{"off": 0, "low": 1, "medium": 2, "high": 3, "max": 4}

// ContextWindow is the context window every tier reports, below Quick's real
// limit: about 1,000,000 tokens with Quick's own ~58,000-token prompt
// included, past which Quick answers from a summary of the conversation
// instead of failing. A client that compacts at its context window then
// compacts before Quick summarizes.
const ContextWindow = 900000

// MaxOutputTokens is the most output tokens one Quick turn can produce.
// Quick fails the turn with a turn_fatal error frame once a model call
// reaches this ceiling instead of ending it with a length stop.
const MaxOutputTokens = 64000

// SafeMaxOutputTokens is the output ceiling the gateway enforces and
// advertises. It sits below MaxOutputTokens so the gateway's estimated cut
// lands before Quick fails the turn.
const SafeMaxOutputTokens = 60000

// Catalog lists the Quick tiers. IDs name the tier, not the Claude model
// behind it, so they stay correct when Quick swaps the underlying model.
// These three are not configurable: a tier's ID always resolves to itself
// first, ahead of any Route, because billing, the served-model statistics
// and key policies anchor on it.
var Catalog = []ModelSpec{
	tier("quick-fast", "fast", "high"),
	tier("quick-balanced", "balanced", "high"),
	tier("quick-smart", "smart", "max"),
}

func tier(id, mode, maxEffort string) ModelSpec {
	return ModelSpec{
		ID:                id,
		AgentMode:         mode,
		MaxEffort:         maxEffort,
		OwnedBy:           "amazon-quick",
		ContextWindow:     ContextWindow,
		MaxOutputTokens:   SafeMaxOutputTokens,
		SupportsImages:    true,
		SupportsToolCall:  true,
		SupportsReasoning: true,
	}
}

// Route maps a model name a client may send onto one of the Catalog tiers.
// It is configurable (config.yaml's model_routes, edited from the console):
// unlike the tiers themselves, routes may be added, edited or removed
// without a code change. A route is also the model's advertised name: its
// Pattern always appears on /v1/models too, besides the three tier IDs
// which are always listed.
type Route struct {
	// Pattern is matched case-insensitively, exactly, against the model name
	// once Quick's own provider prefixes and any effort suffix are stripped.
	Pattern string `yaml:"pattern" json:"pattern"`
	// Tier is the Catalog ID this route resolves to.
	Tier string `yaml:"tier" json:"tier"`
	// Effort pins the tier's thinking_effort, overriding the request's own;
	// "" leaves it unpinned.
	Effort string `yaml:"effort,omitempty" json:"effort,omitempty"`
}

// DefaultRoutes is the out-of-the-box route table, installed when
// config.yaml has no model_routes of its own. It gives each tier a real
// Claude-style advertised name, as editable rows instead of code, so a
// client listing /v1/models sees a familiar name rather than only the three
// tier IDs. A client sending one of these names resolves the same way even
// if the row is edited away: claude-haiku-5.5 etc. still contain a family
// name, caught by the baked-in fallback below.
func DefaultRoutes() []Route {
	return []Route{
		{Pattern: "claude-haiku-5.5", Tier: "quick-fast"},
		{Pattern: "claude-sonnet-5.5", Tier: "quick-balanced"},
		{Pattern: "claude-opus-5.5", Tier: "quick-smart"},
	}
}

// familyAliases is the gateway's baked-in, non-configurable fallback for the
// three Claude family names Anthropic clients and Claude Code send with an
// ever-changing version suffix (e.g. "claude-opus-4-5-20251101"), which no
// admin could realistically keep up to date as exact model_routes rows. It
// is separate from Route: there is no "contains" match kind in config, only
// this one fixed table, tried after every exact name (tier ID or route) has
// already failed to match.
var familyAliases = []struct{ substr, tier string }{
	{"haiku", "quick-fast"},
	{"sonnet", "quick-balanced"},
	{"opus", "quick-smart"},
	{"fable", "quick-smart"},
}

// matchFamily maps any name containing one of familyAliases' substrings onto
// the tier it names. The first matching row in table order wins.
func matchFamily(norm string) (ModelSpec, bool) {
	for _, fa := range familyAliases {
		if strings.Contains(norm, fa.substr) {
			return LookupCatalog(fa.tier)
		}
	}
	return ModelSpec{}, false
}

// activeRoutes is the route table Resolve consults, installed by SetRoutes.
// It defaults to DefaultRoutes so a build that never loads a config (a unit
// test, a tool importing this package directly) still resolves every name
// the gateway has always accepted.
var activeRoutes atomic.Pointer[[]Route]

func init() {
	SetRoutes(DefaultRoutes())
}

// SetRoutes replaces the active route table. The caller must validate rs
// with ValidateRoutes first; SetRoutes itself does not reject a bad table,
// so a route that can never match is merely inert, not a crash.
func SetRoutes(rs []Route) {
	cp := append([]Route(nil), rs...)
	activeRoutes.Store(&cp)
}

// Routes returns the active route table, for the console to display and
// edit. The caller may freely modify the returned slice.
func Routes() []Route {
	p := activeRoutes.Load()
	if p == nil {
		return nil
	}
	return append([]Route(nil), *p...)
}

// ValidateRoutes checks a route table a config file or the console wants to
// install. Clearing the table to empty is valid: it leaves only the tier IDs
// reachable, by name or pre-tier alias.
func ValidateRoutes(rs []Route) error {
	seen := map[string]bool{}
	for i, r := range rs {
		n := i + 1
		pat := strings.ToLower(strings.TrimSpace(r.Pattern))
		if pat == "" {
			return fmt.Errorf("model route %d: pattern must not be empty", n)
		}
		if _, ok := LookupCatalog(r.Tier); !ok {
			return fmt.Errorf("model route %d (%q): tier must be one of the catalog IDs, got %q", n, r.Pattern, r.Tier)
		}
		if _, ok := LookupCatalog(pat); ok {
			return fmt.Errorf("model route %d (%q): a tier ID always matches first, so this rule could never take effect", n, r.Pattern)
		}
		if r.Effort != "" {
			if _, ok := NormalizeReasoningEffort(r.Effort); !ok {
				return fmt.Errorf("model route %d (%q): effort %q is not a thinking effort", n, r.Pattern, r.Effort)
			}
		}
		if seen[pat] {
			return fmt.Errorf("model route %d (%q): duplicate pattern", n, r.Pattern)
		}
		seen[pat] = true
	}
	return nil
}

// LookupCatalog returns the ModelSpec matching a tier ID.
func LookupCatalog(id string) (ModelSpec, bool) {
	for _, m := range Catalog {
		if strings.EqualFold(m.ID, id) {
			return m, true
		}
	}
	return ModelSpec{}, false
}

// ResolvedTarget is the effective Quick agent_mode and thinking_effort for a request.
type ResolvedTarget struct {
	RequestedModel string
	CanonicalID    string // tier ID
	AgentMode      string
	ThinkingEffort string
}

// NormalizeReasoningEffort maps OpenAI reasoning_effort values onto Quick's thinking_effort.
func NormalizeReasoningEffort(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return "", false
	case "none", "off", "disabled", "false", "0":
		return "off", true
	case "minimal", "low":
		return "low", true
	case "medium", "med":
		return "medium", true
	case "high":
		return "high", true
	case "max", "xhigh", "very_high":
		return "max", true
	default:
		return "", false
	}
}

// BudgetToEffort maps Anthropic/Gemini thinking budget_tokens onto Quick's thinking_effort.
func BudgetToEffort(budget int) string {
	switch {
	case budget <= 0:
		return "off"
	case budget <= 4096:
		return "low"
	case budget <= 16384:
		return "medium"
	case budget <= 32768:
		return "high"
	default:
		return "max"
	}
}

// Resolve maps a model name and the request's reasoning effort onto a Quick tier.
// Effort precedence: pinned by the route's own Effort > request > "off"; an
// effort above the tier's MaxEffort is lowered to it.
func Resolve(modelName, reasoningEffort string) (ResolvedTarget, bool) {
	raw := strings.TrimSpace(modelName)
	if raw == "" {
		raw = "quick-balanced"
	}
	norm := strings.ToLower(raw)
	for _, pfx := range []string{"amazon-quick/", "quick/", "[quick]-", "[aws]-"} {
		norm = strings.TrimPrefix(norm, pfx)
	}

	// Tier ID, then an exact route, then the baked-in family names.
	rs := Routes()
	spec, pinned, ok := lookupName(rs, norm)
	if !ok {
		spec, ok = matchFamily(norm)
		pinned = ""
	}
	if !ok {
		return ResolvedTarget{}, false
	}

	effort := pinned
	if effort == "" {
		effort = "off"
		if eff, ok := NormalizeReasoningEffort(reasoningEffort); ok {
			effort = eff
		}
	}
	if effortRank[effort] > effortRank[spec.MaxEffort] {
		effort = spec.MaxEffort
	}
	return ResolvedTarget{
		RequestedModel: raw,
		CanonicalID:    spec.ID,
		AgentMode:      spec.AgentMode,
		ThinkingEffort: effort,
	}, true
}

// lookupName resolves norm as a tier ID -- always first, independent of the
// configured routes -- or else as an exact route.
func lookupName(rs []Route, norm string) (ModelSpec, string, bool) {
	if spec, ok := LookupCatalog(norm); ok {
		return spec, "", true
	}
	for _, r := range rs {
		if strings.ToLower(strings.TrimSpace(r.Pattern)) == norm {
			spec, ok := LookupCatalog(r.Tier)
			return spec, r.Effort, ok
		}
	}
	return ModelSpec{}, "", false
}

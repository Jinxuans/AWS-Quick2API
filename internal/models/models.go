package models

import "strings"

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

// contextWindow is the context window every tier reports, below Quick's real
// limit: about 1,000,000 tokens with Quick's own ~58,000-token prompt
// included, past which Quick answers from a summary of the conversation
// instead of failing. A client that compacts at its context window then
// compacts before Quick summarizes.
const contextWindow = 900000

// Catalog lists the Quick tiers. IDs name the tier, not the Claude model
// behind it, so they stay correct when Quick swaps the underlying model.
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
		ContextWindow:     contextWindow,
		MaxOutputTokens:   64000,
		SupportsImages:    true,
		SupportsToolCall:  true,
		SupportsReasoning: true,
	}
}

// alias maps an accepted model name onto a tier and, when set, a pinned effort.
type alias struct {
	tier   string
	effort string // "" = not pinned: request parameter, else "off"
}

// aliases are the exact names accepted besides the tier IDs, including the
// pre-tier IDs so existing client configs keep working.
var aliases = map[string]alias{
	"fast":                      {"quick-fast", ""},
	"balanced":                  {"quick-balanced", ""},
	"smart":                     {"quick-smart", ""},
	"quick-haiku-5.5":           {"quick-fast", ""},
	"quick-sonnet-5.5":          {"quick-balanced", ""},
	"quick-sonnet-5.5-thinking": {"quick-balanced", "high"},
	"quick-opus-5.5":            {"quick-smart", ""},
	"quick-opus-5.5-thinking":   {"quick-smart", "high"},
	"quick-opus-5.5-max":        {"quick-smart", "max"},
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

var hyphenSuffixes = []struct{ s, eff string }{
	{"-thinking", "high"},
	{"-xhigh", "max"},
	{"-max", "max"},
	{"-high", "high"},
	{"-medium", "medium"},
	{"-med", "medium"},
	{"-low", "low"},
	{"-minimal", "low"},
	{"-none", "off"},
	{"-off", "off"},
}

// Resolve maps a model name and the request's reasoning effort onto a Quick tier.
// Effort precedence: pinned by the model name (suffix or alias) > request > "off";
// an effort above the tier's MaxEffort is lowered to it.
func Resolve(modelName, reasoningEffort string) (ResolvedTarget, bool) {
	raw := strings.TrimSpace(modelName)
	if raw == "" {
		raw = "quick-balanced"
	}
	norm := strings.ToLower(raw)
	for _, pfx := range []string{"amazon-quick/", "quick/", "[quick]-", "[aws]-"} {
		norm = strings.TrimPrefix(norm, pfx)
	}

	// Exact names first so aliases ending in "-thinking"/"-max" keep their pin;
	// then strip the effort suffix before the Claude family substring match.
	spec, pinned, ok := lookupExact(norm)
	if !ok {
		base, eff, hasSuffix := splitEffortSuffix(norm)
		spec, pinned, ok = lookupExact(base)
		if !ok {
			spec, ok = lookupFamily(base)
		}
		if hasSuffix {
			pinned = eff
		}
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

// lookupExact resolves a tier ID or alias.
func lookupExact(norm string) (ModelSpec, string, bool) {
	id, pinned := norm, ""
	if a, ok := aliases[norm]; ok {
		id, pinned = a.tier, a.effort
	}
	spec, ok := LookupCatalog(id)
	return spec, pinned, ok
}

// lookupFamily maps any name naming a Claude family (e.g. Anthropic clients'
// "claude-opus-4-5", or Claude Code's "claude-fable-5") onto the tier serving it.
func lookupFamily(norm string) (ModelSpec, bool) {
	switch {
	case strings.Contains(norm, "haiku"):
		return LookupCatalog("quick-fast")
	case strings.Contains(norm, "sonnet"):
		return LookupCatalog("quick-balanced")
	case strings.Contains(norm, "opus"), strings.Contains(norm, "fable"):
		// Fable is Claude Code's top "toughest challenges" model; like Opus
		// it takes the smart tier.
		return LookupCatalog("quick-smart")
	}
	return ModelSpec{}, false
}

// splitEffortSuffix strips a "(effort)" or "-effort" suffix.
func splitEffortSuffix(norm string) (string, string, bool) {
	if strings.HasSuffix(norm, ")") {
		if open := strings.LastIndexByte(norm, '('); open > 0 {
			if eff, ok := NormalizeReasoningEffort(norm[open+1 : len(norm)-1]); ok {
				return strings.TrimSpace(norm[:open]), eff, true
			}
		}
	}
	for _, suf := range hyphenSuffixes {
		if strings.HasSuffix(norm, suf.s) {
			return strings.TrimSuffix(norm, suf.s), suf.eff, true
		}
	}
	return norm, "", false
}

package server

import (
	"log"
	"strings"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
	"quick2api/internal/config"
	"quick2api/internal/models"
)

// Soft scheduling policy wiring and the conservative simple one-shot request
// classifier (docs/internal/gateway-ban-hardening-plan.md task 3).

// setPriority pushes the priority settings from cfg into the account store.
// It applies at once; the store's default off keeps the historical draw.
func (s *Server) setPriority(cfg config.Config) {
	if s.store == nil {
		return
	}
	s.store.SetAccountPriority(auth.PrioritySettings{
		Mode:                   cfg.AccountPriorityMode,
		ReserveFresh:           cfg.ReserveFreshEnabled,
		MinRunwaySec:           cfg.FreshReserveMinRunwaySec,
		MinFreeConnections:     cfg.FreshReserveMinFreeConnections,
		DrainSimple:            cfg.DrainSimpleEnabled,
		DrainMaxMonthlyLeft:    cfg.DrainMaxMonthlyLeft,
		DrainMinRemainingUnits: cfg.DrainMinRemainingUnits,
		HysteresisSec:          cfg.PriorityHysteresisSec,
	})
}

// classifySimpleRequest is the conservative white-list classifier for the
// simple one-shot request class that may use the low-balance drain pool. It
// works on the unified internal request, not a protocol's JSON, and returns
// false on any uncertainty:
//   - no tool definitions and no tool call/result blocks;
//   - no continuation: not marked Continued (previous_response_id), and a
//     single user message (system prompt may be present separately);
//   - estimated input tokens (existing estimateRequestTokens byte/image rule)
//     at most drain_max_input_tokens;
//   - a client-supplied output limit (request.MaxTokens > 0) at most
//     drain_max_output_tokens; no limit is never simple;
//   - not a thinking/agent-heavy request: resolved thinking effort and any
//     request Effort must be empty/off, and the message carries no thinking.
func (s *Server) classifySimpleRequest(target models.ResolvedTarget, request chat.Request) bool {
	cfg := s.conf()
	maxInput, maxOutput := cfg.DrainMaxInputTokens, cfg.DrainMaxOutputTokens
	if strings.EqualFold(strings.TrimSpace(cfg.AccountPriorityMode), config.PriorityModeAuto) {
		// Auto mode is zero-configuration: keep the conservative bounds even
		// if the legacy static drain bounds were set to 0.
		if maxInput <= 0 {
			maxInput = config.DefaultDrainMaxInputTokens
		}
		if maxOutput <= 0 {
			maxOutput = config.DefaultDrainMaxOutputTokens
		}
	}
	if maxInput <= 0 || maxOutput <= 0 {
		return false
	}
	if request.Continued || request.ThinkingRequested {
		return false
	}
	if strings.TrimSpace(request.Directive) != "" {
		return false
	}
	if len(request.Tools) > 0 {
		return false
	}
	if request.MaxTokens <= 0 || request.MaxTokens > maxOutput {
		return false
	}
	if eff := strings.TrimSpace(target.ThinkingEffort); eff != "" && !strings.EqualFold(eff, "off") {
		return false
	}
	if eff := strings.TrimSpace(request.Effort); eff != "" {
		normalized, ok := models.NormalizeReasoningEffort(eff)
		if !ok || normalized != "off" {
			return false
		}
	}
	if len(request.Messages) != 1 {
		return false
	}
	message := request.Messages[0]
	if !strings.EqualFold(strings.TrimSpace(message.Role), "user") {
		return false
	}
	if strings.TrimSpace(message.Thinking) != "" {
		return false
	}
	for _, block := range message.Blocks {
		switch block.Type {
		case "text", "image", "document":
			// Allowed content. A nested content list on one of these is not
			// expected; conservatively reject it if present.
			if len(block.Content) > 0 {
				return false
			}
		default:
			// tool_use, tool_result, thinking and any unknown block type are
			// not simple one-shot content.
			return false
		}
	}
	if estimateRequestTokens(request) > maxInput {
		return false
	}
	return true
}

// simpleOneShotNoSticky reports whether a simple one-shot request must avoid
// establishing a new sticky conversation binding: only a request that was
// actually routed to a soft drain-pool account must not make a later
// continuation stick to that low-balance account. Soft reserve-only mode and
// observe do not disable sticky binding.
func (s *Server) simpleOneShotNoSticky(simple, drainSelected bool) bool {
	if !simple || !drainSelected {
		return false
	}
	mode := strings.ToLower(strings.TrimSpace(s.conf().AccountPriorityMode))
	return mode == config.PriorityModeSoft || mode == config.PriorityModeAuto
}

// notePriorityPick records a PickAccountPolicy result for observation:
// request diagnostic, bounded Prometheus counters and debug log.
func (s *Server) notePriorityPick(res auth.PickResult, via string, rl *requestLog) {
	tier := res.Tier
	if tier == "" {
		tier = auth.PriorityTierUnknown
	}
	if rl != nil {
		rl.prioritySelect(res.Account.ID, tier, res.Fallback, via, res.Simple)
	}
	s.prom.countPriorityPick(tier, res.Fallback)
	if res.FreshReserveTriggered {
		s.prom.countPriorityEvent("fresh_reserve_triggered")
	}
	if res.FreshReserveBlocked {
		s.prom.countPriorityEvent("fresh_reserve_blocked")
	}
	if res.DrainSelected {
		switch res.Fallback {
		case auth.PriorityFallbackDrain:
			s.prom.countPriorityEvent("drain_selected")
		case auth.PriorityFallbackDrainFallback:
			s.prom.countPriorityEvent("drain_fallback")
		}
	}
	if s.conf().Debug {
		log.Printf("[chat] priority pick account=%s tier=%s fallback=%s via=%s simple=%v mode=%s triggered=%v blocked=%v released=%d",
			res.Account.ID, tier, res.Fallback, via, res.Simple, res.Mode, res.FreshReserveTriggered, res.FreshReserveBlocked, res.FreshReleased)
	}
}

// notePriorityRoute records a selection made by an existing priority path
// (sticky conversation, pending tool calls or warm spare), which takes
// precedence over the soft scheduling policy and never reroutes a request.
// The diagnostic reports the account's lifecycle tier only (never drain);
// drainSelected is true only for a soft simple warm-spare choice from the
// drain pool, for the same outcome observation as a direct pick.
func (s *Server) notePriorityRoute(accountID, via string, simple, drainSelected bool, rl *requestLog) {
	tier := s.store.AccountLifecycleTier(accountID)
	if rl != nil {
		rl.prioritySelect(accountID, tier, via, via, simple)
	}
	s.prom.countPriorityPick(tier, via)
	if drainSelected {
		if simple {
			s.prom.countPriorityEvent("drain_selected")
		} else {
			s.prom.countPriorityEvent("drain_fallback")
		}
	}
	if s.conf().Debug {
		log.Printf("[chat] priority route account=%s tier=%s via=%s simple=%v drain=%v", accountID, tier, via, simple, drainSelected)
	}
}

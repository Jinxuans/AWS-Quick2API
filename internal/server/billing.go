package server

import (
	"quick2api/internal/config"
	"quick2api/internal/quick"
	"quick2api/internal/tokens"
)

// minCacheTokens is the shortest prompt prefix the virtual prompt cache
// keeps: the minimum Anthropic caches for its Sonnet and Opus models, and
// OpenAI for all of its own.
const minCacheTokens = 1024

// billingMode is how the requests of key are billed: the key's own billing
// mode, else the gateway's billing_mode. The console's playground has no key
// and follows the gateway's.
func (s *Server) billingMode(key string) string {
	if key != "" {
		if policy, _ := s.keys.Lookup(key); policy != nil && policy.BillingMode != "" {
			return policy.BillingMode
		}
	}
	return s.conf().BillingMode
}

// billing is the gateway's own count of one request (billing_mode local),
// made for every key: a key billed locally is told and charged it, and for
// one billed upstream it is recorded next to what Quick reported. Its prompt
// is the client's request, priced by the prompt cache the client's API would
// keep for the key: Anthropic's for /v1/messages, which caches the prefixes
// its cache_control breakpoints mark, OpenAI's for the other endpoints,
// which caches every prefix. Its output is what Quick reported, less the
// acknowledgements of a staged prompt's parts.
type billing struct {
	// local says the key is billed this count rather than what Quick
	// reported.
	local  bool
	bill   tokens.Bill
	commit func()
}

// newBilling prices the request in the key's prompt cache, which changes
// only when the request is billed (charged).
func (s *Server) newBilling(key string, opts completionOptions) *billing {
	rules := tokens.Rules{MinTokens: minCacheTokens, Automatic: opts.protocol != "anthropic"}
	scope := key + "\x00" + opts.target.CanonicalID + "\x00" + opts.protocol
	bill, commit := s.promptCache.Price(scope, s.counter.Prompt(opts.request), rules)
	return &billing{local: s.billingMode(key) == config.BillingLocal, bill: bill, commit: commit}
}

// usage is what the client is told and its key charged for a reply Quick
// reported u for: the gateway's count when the key is billed locally, u
// otherwise and for a nil *billing (pumpTurn without a count).
func (b *billing) usage(u *quick.TurnUsage) *quick.TurnUsage {
	if b == nil || !b.local {
		return u
	}
	return b.count(u)
}

// count is the gateway's count of a reply Quick reported u for, nil when it
// reported nothing. The model fields stay Quick's.
func (b *billing) count(u *quick.TurnUsage) *quick.TurnUsage {
	if u == nil {
		return nil
	}
	out := quick.TurnUsage{
		InputTokens:        b.bill.Input,
		CacheReadTokens:    b.bill.CacheRead,
		CacheWriteTokens:   b.bill.CacheWrite + b.bill.CacheWrite1h,
		CacheWrite1hTokens: b.bill.CacheWrite1h,
		OutputTokens:       max(0, u.OutputTokens-u.StagedOutputTokens),
		Model:              u.Model,
		ResolvedModelID:    u.ResolvedModelID,
		ServedModelID:      u.ServedModelID,
		ContextWindow:      u.ContextWindow,
	}
	out.TotalTokens = out.InputTokens + out.CacheReadTokens + out.CacheWriteTokens + out.OutputTokens
	return &out
}

// charged records that the request was billed for a reply Quick reported u
// for: the prompt it sent is in the key's cache from now on, whichever way
// the key is billed.
func (b *billing) charged(u *quick.TurnUsage) {
	if u != nil {
		b.commit()
	}
}

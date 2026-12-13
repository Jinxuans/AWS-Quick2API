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

// billing bills one request from the gateway's own count (billing_mode
// local). Its prompt is the client's request, priced by the prompt cache the
// client's API would keep for the key: Anthropic's for /v1/messages, which
// caches the prefixes its cache_control breakpoints mark, OpenAI's for the
// other endpoints, which caches every prefix. Its output is what Quick
// reported, less the acknowledgements of a staged prompt's parts.
//
// A nil *billing is upstream billing: the client is billed what Quick
// reported.
type billing struct {
	bill   tokens.Bill
	commit func()
}

// newBilling prices the request when key bills locally; nil when it bills
// what Quick reports. The prompt cache changes only when the request is
// billed (charged).
func (s *Server) newBilling(key string, opts completionOptions) *billing {
	if s.billingMode(key) != config.BillingLocal {
		return nil
	}
	rules := tokens.Rules{MinTokens: minCacheTokens, Automatic: opts.protocol != "anthropic"}
	scope := key + "\x00" + opts.target.CanonicalID + "\x00" + opts.protocol
	bill, commit := s.promptCache.Price(scope, s.counter.Prompt(opts.request), rules)
	return &billing{bill: bill, commit: commit}
}

// usage is what the client is billed for a reply Quick reported u for, nil
// when it reported nothing. The model fields stay Quick's.
func (b *billing) usage(u *quick.TurnUsage) *quick.TurnUsage {
	if b == nil || u == nil {
		return u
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

// charged records that the request was billed u: the prompt it sent is in
// the key's cache from now on. Upstream billing keeps no cache.
func (b *billing) charged(u *quick.TurnUsage) {
	if b != nil && u != nil {
		b.commit()
	}
}

package server

import (
	"regexp"
	"strings"
	"sync"

	"quick2api/internal/quick"
)

// servedModels remembers the model Quick last reported serving for each
// account and agent mode. Every protocol's response names the model that
// served it, but a stream must name it before the turn's usage arrives; a
// mode maps to the same model turn after turn on one account, so the last
// report stands in. Quick may serve a mode with a different model on one
// account than on another (e.g. smart on Sonnet instead of Opus), so one
// account's report must not name another account's stream.
type servedModels struct {
	mu   sync.Mutex
	last map[string]string
}

func servedKey(accountID, agentMode string) string { return accountID + "|" + agentMode }

// lookup is the model to name when a response starts: the last one Quick
// reported for the account and mode, else the client's model name.
func (m *servedModels) lookup(accountID, agentMode, fallback string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if served := m.last[servedKey(accountID, agentMode)]; served != "" {
		return served
	}
	return fallback
}

func (m *servedModels) record(accountID, agentMode string, usage *quick.TurnUsage) {
	served := servedModel(usage)
	if served == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last == nil {
		m.last = make(map[string]string)
	}
	m.last[servedKey(accountID, agentMode)] = served
}

// servedModelID is the model Quick says served the turn, as Quick names it
// (a Bedrock model ID such as us.anthropic.claude-opus-5-5): served_model_id,
// else resolved_model_id, else "". Logs and statistics keep this form.
func servedModelID(usage *quick.TurnUsage) string {
	if usage == nil {
		return ""
	}
	if usage.ServedModelID != "" {
		return usage.ServedModelID
	}
	return usage.ResolvedModelID
}

// servedModel is the served model as a response names it (clientModelName).
func servedModel(usage *quick.TurnUsage) string {
	return clientModelName(servedModelID(usage))
}

// bedrockProfiles are the prefixes of Bedrock's cross-Region inference
// profiles, which pick where the model runs, not which model it is.
var bedrockProfiles = []string{"global.", "us-gov.", "us.", "eu.", "apac.", "jp.", "au.", "ca."}

// bedrockVersion is the version Bedrock appends to a dated model ID
// (anthropic.claude-haiku-4-5-20251001-v1:0).
var bedrockVersion = regexp.MustCompile(`-v\d+(:\d+)?$`)

// clientModelName turns a Bedrock Anthropic model ID into the name
// Anthropic's own API returns (us.anthropic.claude-opus-5-5 → claude-opus-5-5),
// which clients match for context windows and pricing. Any other ID is kept.
func clientModelName(id string) string {
	name := id
	for _, profile := range bedrockProfiles {
		if strings.HasPrefix(name, profile) {
			name = name[len(profile):]
			break
		}
	}
	if !strings.HasPrefix(name, "anthropic.") {
		return id
	}
	return bedrockVersion.ReplaceAllString(strings.TrimPrefix(name, "anthropic."), "")
}

package server

import (
	"sync"

	"quick2api/internal/quick"
)

// servedModels remembers the model Quick last reported serving for each
// region and agent mode. Every protocol's response names the model that
// served it, but a stream must name it before the turn's usage arrives; a
// mode maps to the same model turn after turn, so the last report stands in.
type servedModels struct {
	mu   sync.Mutex
	last map[string]string
}

func servedKey(region, agentMode string) string { return region + "|" + agentMode }

// lookup is the model to name when a response starts: the last one Quick
// reported for the region and mode, else the client's model name.
func (m *servedModels) lookup(region, agentMode, fallback string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if served := m.last[servedKey(region, agentMode)]; served != "" {
		return served
	}
	return fallback
}

func (m *servedModels) record(region, agentMode string, usage *quick.TurnUsage) {
	served := servedModel(usage)
	if served == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last == nil {
		m.last = make(map[string]string)
	}
	m.last[servedKey(region, agentMode)] = served
}

// servedModel is the model Quick says served the turn: served_model_id, else
// resolved_model_id, else "".
func servedModel(usage *quick.TurnUsage) string {
	if usage == nil {
		return ""
	}
	if usage.ServedModelID != "" {
		return usage.ServedModelID
	}
	return usage.ResolvedModelID
}

package quick

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"quick2api/internal/telemetry"
)

// Diagnostic is evidence for the conversation log about one attempt that the
// reply itself does not carry: how Quick asked for tool permissions and the
// error frames it sent. It never reaches the API client. Detail holds sizes,
// ids and Quick's own fields, never tool arguments.
type Diagnostic struct {
	// Event is "permission", "upstream_error", "soft_refusal" or "tool_step".
	Event  string
	Detail map[string]any
}

const (
	maxRawError   = 2048
	maxDiagString = 240
	maxTrail      = 16
)

// rawErrorText is the error frame as Quick sent it, with credentials redacted.
func rawErrorText(rawJSON []byte, payload map[string]any) string {
	text := strings.TrimSpace(string(rawJSON))
	if text == "" && len(payload) > 0 {
		encoded, _ := json.Marshal(payload)
		text = string(encoded)
	}
	return truncateBytes(telemetry.SanitizeLogLine(text), maxRawError)
}

// trailEntry is a run of one inbound frame kind; atMs is the run's last frame,
// measured from the start of the turn.
type trailEntry struct {
	kind  string
	count int
	atMs  int64
}

// beginTrail starts the current turn's record: its inbound frames and the
// permission requests it denied.
func (c *conversation) beginTrail() {
	c.turnStarted = time.Now()
	c.trail = c.trail[:0]
	c.denied = 0
}

// noteInbound appends one inbound frame to the turn's trail, folding repeats
// so streamed deltas take one entry.
func (c *conversation) noteInbound(kind string) {
	at := time.Since(c.turnStarted).Milliseconds()
	if n := len(c.trail); n > 0 && c.trail[n-1].kind == kind {
		c.trail[n-1].count++
		c.trail[n-1].atMs = at
		return
	}
	if len(c.trail) == maxTrail {
		copy(c.trail, c.trail[1:])
		c.trail = c.trail[:maxTrail-1]
	}
	c.trail = append(c.trail, trailEntry{kind: kind, count: 1, atMs: at})
}

// trailText renders the trail as "kind@ms" or "kind×n@ms".
func (c *conversation) trailText() []string {
	out := make([]string, 0, len(c.trail))
	for _, entry := range c.trail {
		if entry.count > 1 {
			out = append(out, fmt.Sprintf("%s×%d@%d", entry.kind, entry.count, entry.atMs))
		} else {
			out = append(out, fmt.Sprintf("%s@%d", entry.kind, entry.atMs))
		}
	}
	return out
}

// notePermission records a permission answer on this socket; a later error
// may belong to it even when it arrives in another turn.
func (c *conversation) notePermission(action string) {
	c.permissions++
	c.lastPermission = time.Now()
	c.lastPermissionAction = action
}

// permissionDiag describes a permission_request and what was done with it:
// decision is the reply sent ("tool_approval" or "permission_denied"), or
// "ignored" for another conversation's request. The request's params are
// tool arguments, so only their size is kept.
func (c *conversation) permissionDiag(payload map[string]any, decision string, writeErr error) *Diagnostic {
	connector := stringField(payload, "connectorId", "connector_id")
	action := stringField(payload, "actionId", "action_id")
	detail := map[string]any{
		"thread":          c.thread,
		"connector":       connector,
		"action":          action,
		"decision":        decision,
		"since_turn_ms":   time.Since(c.turnStarted).Milliseconds(),
		"nth_on_socket":   c.permissions,
		"denials_in_turn": c.denied,
		"pending_calls":   len(c.pending),
		"payload_keys":    sortedKeys(payload),
	}
	if c.registry != nil {
		if tool, ok := c.registry.aliases[action]; ok {
			detail["tool"] = tool.Name
		}
	}
	fields := map[string]any{}
	for key, value := range payload {
		switch key {
		case "connectorId", "connector_id", "actionId", "action_id":
			continue
		case "params":
			encoded, _ := json.Marshal(value)
			detail["params_bytes"] = len(encoded)
			continue
		}
		fields[key] = diagValue(value)
	}
	if len(fields) > 0 {
		detail["fields"] = fields
	}
	if writeErr != nil {
		detail["write_error"] = writeErr.Error()
	}
	return &Diagnostic{Event: "permission", Detail: detail}
}

// errorDiag describes an error frame with what preceded it on this socket.
func (c *conversation) errorDiag(event inbound) *Diagnostic {
	detail := map[string]any{
		"thread":                c.thread,
		"origin":                c.origin,
		"turns_on_socket":       c.turns,
		"since_turn_ms":         time.Since(c.turnStarted).Milliseconds(),
		"trail":                 c.trailText(),
		"pending_calls":         len(c.pending),
		"permissions_on_socket": c.permissions,
	}
	var upstream *UpstreamError
	if errors.As(event.failure(), &upstream) {
		detail["code"] = upstream.Code
		detail["retryable"] = upstream.Retryable
		if upstream.FailedFrame != "" {
			detail["failed_frame"] = upstream.FailedFrame
		}
		if upstream.Raw != "" {
			detail["raw"] = upstream.Raw
		}
	}
	if !c.lastPermission.IsZero() {
		detail["since_permission_ms"] = time.Since(c.lastPermission).Milliseconds()
		detail["last_permission_action"] = c.lastPermissionAction
	}
	return &Diagnostic{Event: "upstream_error", Detail: detail}
}

// refusalDiag describes a reply taken for a soft refusal (refusal.go): the
// pattern it matched, its length, and whether the turn failed for a retry
// or passed it on because reasoning had reached the client already.
func (c *conversation) refusalDiag(r *refusalCheck) *Diagnostic {
	return &Diagnostic{Event: "soft_refusal", Detail: map[string]any{
		"thread":          c.thread,
		"origin":          c.origin,
		"turns_on_socket": c.turns,
		"since_turn_ms":   time.Since(c.turnStarted).Milliseconds(),
		"trail":           c.trailText(),
		"chars":           r.chars,
		"pattern":         truncateBytes(r.pattern, maxDiagString),
		"retried":         r.failed,
	}}
}

// toolStepDiag describes a reply that carried several tool calls of one step
// or ended without one the step announced (toolstep.go): how many calls it
// has, how long it waited after the first, and how many never came.
func (c *conversation) toolStepDiag(firstCall time.Time, missing int) *Diagnostic {
	return &Diagnostic{Event: "tool_step", Detail: map[string]any{
		"thread":  c.thread,
		"calls":   len(c.pending),
		"wait_ms": time.Since(firstCall).Milliseconds(),
		"missing": missing,
	}}
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// diagValue keeps scalars and cuts anything else to a short JSON string.
func diagValue(value any) any {
	switch v := value.(type) {
	case nil, bool, float64, int, int64:
		return v
	case string:
		return truncateBytes(v, maxDiagString)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprintf("%T", value)
	}
	return truncateBytes(string(encoded), maxDiagString)
}

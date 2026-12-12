package quick

import "time"

// Quick streams each client tool_use while the model writes it: tool_start,
// tool_progress and tool_arguments frames carrying the same tooluse_ id and
// the device-prefixed name the model sees (modelToolName). turn_usage closes
// the generation step. About two seconds later Quick dispatches the step's
// calls as tool_call frames, one per WebSocket message and up to about half a
// second apart (captured 2026-12-12: gaps of 9-420 ms between calls). A reply
// that ended on the first call split a step of n parallel calls into n
// replies, and the client ran them one after another. toolStep counts the
// calls the step announced, so a reply with a call ends once all of them came.
type toolStep struct {
	announced map[string]struct{}
	called    int
	// open is set by an announcement and cleared by turn_usage: the model
	// may still be writing calls of this step.
	open bool
}

// toolSettle bounds the wait for an announced call Quick has not dispatched
// (one it refused, say). The reply then ends with the calls it has, as every
// reply did before steps were counted. A var so tests can shorten it.
var toolSettle = 3 * time.Second

// announce records one client tool_use of the step. An announcement after
// every call of the previous step came starts the next step.
func (s *toolStep) announce(id string) {
	if s.called > 0 && s.called >= len(s.announced) {
		*s = toolStep{}
	}
	if s.announced == nil {
		s.announced = make(map[string]struct{})
	}
	s.announced[id] = struct{}{}
	s.open = true
}

// generated records the step's turn_usage: the model wrote all its calls.
func (s *toolStep) generated() { s.open = false }

// dispatched records one tool_call addressed to this client.
func (s *toolStep) dispatched() { s.called++ }

// complete reports that every call the step announced was dispatched.
func (s *toolStep) complete() bool { return !s.open && s.called >= len(s.announced) }

// waiting is how many announced calls have not come yet.
func (s *toolStep) waiting() int {
	if n := len(s.announced) - s.called; n > 0 {
		return n
	}
	return 0
}

// clientToolNames is the set of names the model sees for the conversation's
// client tools, built once per registry.
func (c *conversation) clientToolNames() map[string]bool {
	if c.registry == nil || c.registry.empty() {
		return nil
	}
	if c.clientNamesOf != c.registry {
		names := make(map[string]bool, len(c.registry.tools))
		for _, tool := range c.registry.tools {
			names[modelToolName(c.deviceName, tool.Name)] = true
		}
		c.clientNames, c.clientNamesOf = names, c.registry
	}
	return c.clientNames
}

// noteToolStep feeds one frame to the conversation's step count and reports
// whether the frame was about the step.
func (c *conversation) noteToolStep(event inbound) bool {
	switch event.kind {
	case "tool_start", "tool_arguments":
		name, _ := event.payload["tool_name"].(string)
		id, _ := event.payload["tool_id"].(string)
		if id == "" || !c.clientToolNames()[name] {
			return false
		}
		c.step.announce(id)
		return true
	case "turn_usage":
		c.step.generated()
		return true
	}
	return false
}

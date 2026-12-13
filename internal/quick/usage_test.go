package quick

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/chat"
	"quick2api/internal/prompts"
)

// Two model calls of one turn as Quick reported them (livetest T,
// frames.log:78 and :115): the first wrote the prompt, the second read it.
var (
	firstCall = TurnUsage{CacheWriteTokens: 60954, OutputTokens: 243, TotalTokens: 61197, CostUSD: 0.1703,
		Model: "balanced", ServedModelID: "us.anthropic.claude-sonnet-5-5", ContextWindow: 1000000}
	secondCall = TurnUsage{InputTokens: 4, CacheReadTokens: 60954, CacheWriteTokens: 435, OutputTokens: 50,
		TotalTokens: 61443, CostUSD: 0.0146, Model: "balanced"}
)

func sameUsage(a, b TurnUsage) bool {
	costs := math.Abs(a.CostUSD-b.CostUSD) < 1e-9
	a.CostUSD, b.CostUSD = 0, 0
	return costs && a == b
}

// sumOf adds frames' counts and cost, without their model fields.
func sumOf(frames ...TurnUsage) TurnUsage {
	var sum TurnUsage
	for _, frame := range frames {
		sum.add(frame)
	}
	return sum
}

// counts is u without its model and context fields.
func counts(u TurnUsage) TurnUsage {
	u.Model, u.ResolvedModelID, u.ServedModelID, u.ContextWindow = "", "", "", 0
	return u
}

// An attempt's frames are summed field by field, the model fields come from
// the last frame that names them, and a frame equal to the one just before
// it is a repeat: it is counted but not added. Equal to an older frame, it
// is another call.
func TestUsageTotalSumsModelCallsAndSkipsRepeats(t *testing.T) {
	var total usageTotal
	for _, frame := range []TurnUsage{firstCall, secondCall, secondCall, firstCall} {
		total.add(frame)
	}
	event := total.event()
	want := TurnUsage{
		InputTokens: 4, CacheReadTokens: 60954, CacheWriteTokens: 2*60954 + 435, OutputTokens: 2*243 + 50,
		TotalTokens: 2*61197 + 61443, CostUSD: 2*0.1703 + 0.0146,
		Model: "balanced", ServedModelID: "us.anthropic.claude-sonnet-5-5", ContextWindow: 1000000,
	}
	if event.Kind != "turn_usage" || !sameUsage(*event.Usage, want) || event.UsageFrames != 4 || event.UsageRepeats != 1 || event.UsageMode != "summed" {
		t.Fatalf("event = %+v usage %+v, want %+v from 4 frames with 1 repeat", event, *event.Usage, want)
	}
	total.add(TurnUsage{OutputTokens: 1, ServedModelID: "us.anthropic.claude-opus-5-5"})
	if served := total.event().Usage.ServedModelID; served != "us.anthropic.claude-opus-5-5" {
		t.Fatalf("the last frame naming a model must decide it, got %q", served)
	}
	if event.Usage.OutputTokens != want.OutputTokens {
		t.Fatal("an event must keep the sum it was made with")
	}
}

// A frame that covers the reply's usage so far in every count and in cost is
// taken for a running total and replaces it, so nothing is billed twice; any
// other frame is another call and is added. A single frame is reported as it
// came.
func TestUsageTotalReplacesARunningTotal(t *testing.T) {
	running := sumOf(firstCall, secondCall)
	third := TurnUsage{InputTokens: 6, CacheReadTokens: 61389, CacheWriteTokens: 120, OutputTokens: 80, TotalTokens: 61595, CostUSD: 0.0201}
	for _, tc := range []struct {
		name   string
		frames []TurnUsage
		want   TurnUsage
		mode   string
	}{
		{"single", []TurnUsage{secondCall}, secondCall, "single"},
		{"per call", []TurnUsage{firstCall, secondCall}, running, "summed"},
		{"running total", []TurnUsage{firstCall, running, running}, running, "cumulative"},
		{"running total after calls", []TurnUsage{firstCall, secondCall, sumOf(firstCall, secondCall, third)}, sumOf(firstCall, secondCall, third), "mixed"},
	} {
		var total usageTotal
		for _, frame := range tc.frames {
			total.add(frame)
		}
		event := total.event()
		if !sameUsage(counts(*event.Usage), counts(tc.want)) || event.UsageMode != tc.mode || event.UsageFrames != len(tc.frames) {
			t.Fatalf("%s: usage %+v (%d frames, %s), want %+v (%s)", tc.name, *event.Usage, event.UsageFrames, event.UsageMode, counts(tc.want), tc.mode)
		}
	}
}

// Each user message is answered on its own, so a frame of the next message
// is added even when it covers the ones before: a staged part reads the
// cache the part before it wrote.
func TestUsageTotalAddsEachMessage(t *testing.T) {
	parts := []TurnUsage{
		{InputTokens: 2, CacheWriteTokens: 40, OutputTokens: 3},
		{InputTokens: 2, CacheReadTokens: 40, CacheWriteTokens: 40, OutputTokens: 3},
	}
	var total usageTotal
	for _, part := range parts {
		total.add(part)
		total.endMessage()
	}
	total.add(secondCall)
	event := total.event()
	staged := event.Usage.StagedOutputTokens
	event.Usage.StagedOutputTokens = 0
	if !sameUsage(counts(*event.Usage), sumOf(parts[0], parts[1], secondCall)) || event.UsageMode != "single" {
		t.Fatalf("usage %+v (%s), want each message added", *event.Usage, event.UsageMode)
	}
	if staged != parts[0].OutputTokens+parts[1].OutputTokens {
		t.Fatalf("staged output = %d, want the parts' %d", staged, parts[0].OutputTokens+parts[1].OutputTokens)
	}
}

// usageEvents runs one turn and returns its turn_usage events and the index of
// the first text event among all its events.
func usageEvents(t *testing.T, gateway *mockGateway, manager *Manager, req TurnRequest) (usage []StreamEvent, firstText, firstUsage int) {
	t.Helper()
	events, _, err := manager.Turn(context.Background(), testAccount(gateway.srv.URL), req)
	if err != nil {
		t.Fatalf("turn failed: %v", err)
	}
	firstText, firstUsage = -1, -1
	for i, event := range collectEvents(t, events) {
		switch event.Kind {
		case "turn_usage":
			if firstUsage < 0 {
				firstUsage = i
			}
			usage = append(usage, event)
		case "text_delta":
			if firstText < 0 {
				firstText = i
			}
		case "error":
			t.Fatalf("unexpected error: %+v", event)
		}
	}
	return usage, firstText, firstUsage
}

// Each turn_usage event carries the attempt's usage so far.
func TestConversationReportsEveryModelCallsUsage(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		_ = emitInnerFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "Hi."}})
		for _, frame := range []map[string]any{
			{"cache_write_tokens": 60954, "output_tokens": 243, "total_tokens": 61197, "cost_usd": 0.1703, "served_model_id": "us.anthropic.claude-sonnet-5-5"},
			{"input_tokens": 4, "cache_read_tokens": 60954, "cache_write_tokens": 435, "output_tokens": 50, "total_tokens": 61443, "cost_usd": 0.0146},
			{"input_tokens": 4, "cache_read_tokens": 60954, "cache_write_tokens": 435, "output_tokens": 50, "total_tokens": 61443, "cost_usd": 0.0146},
		} {
			_ = emitInnerFrame(ws, map[string]any{"type": "turn_usage", "payload": frame})
		}
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Hi."}})
	}
	usage, _, _ := usageEvents(t, gateway, manager, toolTurn([]chat.Message{userText("hi")}, nil))
	if len(usage) != 3 {
		t.Fatalf("expected an event per frame, got %d", len(usage))
	}
	if usage[0].Usage.CacheWriteTokens != 60954 || usage[1].Usage.CacheReadTokens != 60954 || usage[1].Usage.CacheWriteTokens != 60954+435 {
		t.Fatalf("events must carry the running sum: %+v then %+v", *usage[0].Usage, *usage[1].Usage)
	}
	last := usage[2]
	if u := *last.Usage; u.OutputTokens != 293 || u.CacheWriteTokens != 61389 || u.InputTokens != 4 ||
		u.ServedModelID != "us.anthropic.claude-sonnet-5-5" || last.UsageFrames != 3 || last.UsageRepeats != 1 || last.UsageMode != "summed" {
		t.Fatalf("last event = %+v usage %+v", last, u)
	}
}

// A staged prompt's parts are model calls of their own: their usage is
// reported before the reply streams, so a reply cut short still counts it.
// Each part's frame covers the one before it, and is still added.
func TestConversationReportsStagedUsageBeforeTheReply(t *testing.T) {
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	parts := 0
	gateway.onUserMessage = func(ws *websocket.Conn, payload map[string]any) {
		if payload["custom_prompt"] != prompts.StagingDirective {
			_ = emitInnerFrame(ws, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": "Hello."}})
			_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "Hello."}})
			return
		}
		parts++
		_ = emitInnerFrame(ws, map[string]any{"type": "turn_usage", "payload": map[string]any{
			"input_tokens": 2, "cache_read_tokens": 100 * parts, "cache_write_tokens": 40, "output_tokens": 3,
		}})
		_ = emitInnerFrame(ws, map[string]any{"type": "message_complete", "payload": map[string]any{"text": "OK"}})
	}
	req := toolTurn([]chat.Message{userText("hi")}, nil)
	req.System = strings.Repeat("Reference note line for the staging test.\n", 4000)
	usage, firstText, firstUsage := usageEvents(t, gateway, manager, req)
	if parts < 1 || len(usage) != 1 || firstUsage < 0 || firstText < firstUsage {
		t.Fatalf("staged usage must come before the reply: parts=%d usage events=%d first usage at %d, text at %d", parts, len(usage), firstUsage, firstText)
	}
	if u := *usage[0].Usage; u.InputTokens != 2*parts || u.CacheReadTokens != 100*parts*(parts+1)/2 || u.CacheWriteTokens != 40*parts || u.OutputTokens != 3*parts ||
		usage[0].UsageFrames != parts || usage[0].UsageMode != "single" {
		t.Fatalf("staged usage of %d parts = %+v (%d frames, %s)", parts, u, usage[0].UsageFrames, usage[0].UsageMode)
	}
}

// Quick sends cost_usd as a decimal. A frame carrying a message's running
// total reports the decimal sum of the calls it covers, which is not the float
// sum of the per-call frames: 0.1 and 0.2 add to 0.30000000000000004, and the
// total says 0.3. Taking the total for another call would bill the message
// twice.
func TestUsageTotalReplacesATotalWhoseCostIsADecimalSum(t *testing.T) {
	call := TurnUsage{InputTokens: 2, CacheWriteTokens: 60954, OutputTokens: 243, CostUSD: 0.1}
	second := TurnUsage{InputTokens: 4, CacheReadTokens: 60954, CacheWriteTokens: 435, OutputTokens: 50, CostUSD: 0.2}
	total := TurnUsage{InputTokens: 6, CacheReadTokens: 60954, CacheWriteTokens: 61389, OutputTokens: 293, CostUSD: 0.3}
	var usage usageTotal
	for _, frame := range []TurnUsage{call, second, total} {
		usage.add(frame)
	}
	event := usage.event()
	if !sameUsage(counts(*event.Usage), counts(total)) || event.UsageMode != "mixed" {
		t.Fatalf("billed %+v (%s), want the total frame %+v", *event.Usage, event.UsageMode, total)
	}
}

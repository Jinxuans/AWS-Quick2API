//go:build probe

// Throwaway probe validating "dormant session + reattach" (plan B).
//
//	PROBE_ACCOUNTS=<temp copy of accounts.json> PROBE_LIVE=<real accounts.json, read-only>
//	PROBE_ACCOUNT=<id> PROBE_OUT=<results.jsonl>
//	go test -tags probe -run TestPlanB -v -timeout 0 ./internal/quick/
package quick

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/auth"
	"quick2api/internal/chat"
)

type pbEnv struct {
	t      *testing.T
	m      *Manager
	id     string
	live   string
	ctx    context.Context
	connMu sync.Mutex
	outMu  sync.Mutex
	out    *os.File
	thMu   sync.Mutex
	thread []string
}

type pbSeed struct {
	label   string
	thread  string
	code    string
	tools   []chat.Tool
	history []chat.Message
	dropped time.Time
	pending []string
	prefix  string
	current string
}

type pbTurn struct {
	reply    string
	ttft     time.Duration
	total    time.Duration
	thinking int
	tools    []*ToolUse
	usage    TurnUsage
	frames   int
	err      string
}

type pbInfo struct {
	status int
	msgs   int
	events int
	dur    time.Duration
	err    string
}

func ms(d time.Duration) int64 { return d.Milliseconds() }

func (p *pbEnv) record(scenario string, kv map[string]any) {
	kv["scenario"] = scenario
	kv["at"] = time.Now().Format("15:04:05")
	encoded, _ := json.Marshal(kv)
	p.outMu.Lock()
	_, _ = p.out.Write(append(encoded, '\n'))
	p.outMu.Unlock()
	p.t.Log(string(encoded))
}

func (p *pbEnv) track(thread string) {
	p.thMu.Lock()
	p.thread = append(p.thread, thread)
	p.thMu.Unlock()
}

// acct re-reads the gateway's live accounts file so refreshed tokens are used.
func (p *pbEnv) acct() (auth.Account, error) {
	for range 40 {
		if data, err := os.ReadFile(p.live); err == nil {
			if accounts, err := auth.ParseAccountsJSONBytes(data); err == nil {
				for _, a := range accounts {
					if a.ID == p.id && time.Until(time.Unix(int64(a.AccessTokenExpiry), 0)) > 3*time.Minute {
						return *a, nil
					}
				}
			}
		}
		time.Sleep(15 * time.Second)
	}
	return auth.Account{}, fmt.Errorf("no fresh token for %s", p.id)
}

func (p *pbEnv) dial(tools []chat.Tool, maxWait time.Duration) (*conversation, time.Duration, int, error) {
	deadline := time.Now().Add(maxWait)
	for attempt := 1; ; attempt++ {
		acct, err := p.acct()
		if err != nil {
			return nil, 0, attempt, err
		}
		start := time.Now()
		conv, err := p.m.dialConversation(p.ctx, acct, TurnRequest{RequestID: "probe", Tools: tools})
		if err == nil {
			return conv, time.Since(start), attempt, nil
		}
		if maxWait == 0 || time.Now().After(deadline) || p.ctx.Err() != nil {
			return nil, 0, attempt, err
		}
		time.Sleep(5 * time.Second)
	}
}

// attachTo binds a fresh socket to an existing thread and renames its device
// to the thread's stable name, as a reattach would.
func (p *pbEnv) attachTo(conv *conversation, thread string) error {
	conv.thread = thread
	conv.registeredTools = ""
	if err := conv.attachSession(); err != nil {
		return err
	}
	return conv.register(p.ctx)
}

func (p *pbEnv) get(conv *conversation, thread string) pbInfo {
	start := time.Now()
	raw, err := conv.store(p.ctx, "GET", "store/sessions/"+thread, map[string]any{})
	info := pbInfo{dur: time.Since(start)}
	if err != nil {
		info.err = truncate(err.Error(), 120)
		if strings.Contains(info.err, "(404)") {
			info.status = 404
		}
		return info
	}
	var resp struct {
		Status int             `json:"status"`
		Body   json.RawMessage `json:"body"`
	}
	_ = json.Unmarshal(raw, &resp)
	info.status = resp.Status
	body := []byte(resp.Body)
	var asString string
	if json.Unmarshal(resp.Body, &asString) == nil {
		body = []byte(asString)
	}
	var meta struct {
		MessageCount int `json:"message_count"`
		EventCount   int `json:"event_count"`
	}
	_ = json.Unmarshal(body, &meta)
	info.msgs, info.events = meta.MessageCount, meta.EventCount
	return info
}

func (p *pbEnv) turn(conv *conversation, req TurnRequest, messages []chat.Message) pbTurn {
	messages = chat.Normalize(messages)
	start := time.Now()
	out := make(chan StreamEvent, 64)
	go func() {
		defer close(out)
		conv.turnMu.Lock()
		defer conv.turnMu.Unlock()
		conv.runTurn(p.ctx, req, "probe", messages, messages[len(messages)-1], out)
	}()
	var res pbTurn
	var text strings.Builder
	for ev := range out {
		switch ev.Kind {
		case "text_delta":
			if res.ttft == 0 {
				res.ttft = time.Since(start)
			}
			text.WriteString(ev.Text)
		case "thinking_delta":
			if res.ttft == 0 {
				res.ttft = time.Since(start)
			}
			res.thinking++
		case "tool_use":
			if res.ttft == 0 {
				res.ttft = time.Since(start)
			}
			res.tools = append(res.tools, ev.Tool)
		case "turn_usage":
			if ev.Usage != nil {
				res.usage.InputTokens += ev.Usage.InputTokens
				res.usage.OutputTokens += ev.Usage.OutputTokens
				res.usage.CacheReadTokens += ev.Usage.CacheReadTokens
				res.usage.CacheWriteTokens += ev.Usage.CacheWriteTokens
			}
		case "sent":
			res.frames = ev.Frames
		case "error", "guardrail_blocked", "usage_blocked", "rate_limited":
			res.err = ev.Kind + ":" + ev.ErrorCode + ":" + truncate(ev.ErrorMsg, 160)
		}
	}
	res.total = time.Since(start)
	res.reply = strings.TrimSpace(text.String())
	p.m.sessionsMu.Lock()
	for key, entry := range p.m.sessions {
		if entry.conv == conv {
			delete(p.m.sessions, key)
		}
	}
	p.m.sessionsMu.Unlock()
	return res
}

func (r pbTurn) fields(prefix string) map[string]any {
	return map[string]any{
		prefix + "ttft_ms":     ms(r.ttft),
		prefix + "total_ms":    ms(r.total),
		prefix + "reply":       truncate(r.reply, 80),
		prefix + "err":         r.err,
		prefix + "frames":      r.frames,
		prefix + "thinking":    r.thinking,
		prefix + "tools":       len(r.tools),
		prefix + "in":          r.usage.InputTokens,
		prefix + "cache_read":  r.usage.CacheReadTokens,
		prefix + "cache_write": r.usage.CacheWriteTokens,
		prefix + "out":         r.usage.OutputTokens,
	}
}

func merge(dst map[string]any, srcs ...map[string]any) map[string]any {
	for _, src := range srcs {
		for k, v := range src {
			dst[k] = v
		}
	}
	return dst
}

func setDelete(m *Manager, on bool) {
	m.mu.Lock()
	m.deleteSession = on
	m.mu.Unlock()
}

// drop ends the socket like dormancy would: no session_delete. keepDevice
// leaves the virtual device registered.
func (p *pbEnv) drop(conv *conversation, keepDevice bool) {
	if keepDevice {
		conv.registered.Store(false)
	}
	setDelete(p.m, false)
	conv.close("probe_drop")
}

func (p *pbEnv) destroy(conv *conversation) {
	setDelete(p.m, true)
	conv.close("probe_done")
	setDelete(p.m, false)
}

func user(text string) chat.Message {
	return chat.Message{Role: "user", Blocks: []chat.Block{{Type: "text", Text: text}}}
}

func assistant(text string) chat.Message {
	return chat.Message{Role: "assistant", Blocks: []chat.Block{{Type: "text", Text: text}}}
}

var pbFast = TurnRequest{RequestID: "probe", AgentMode: "fast", ThinkingEffort: "off"}

func code(label string) string {
	return fmt.Sprintf("%s-%04d", strings.ToUpper(label), time.Now().UnixNano()/1000%10000)
}

// seedNew opens a brand-new session holding one remembered code.
func (p *pbEnv) seedNew(label string, tools []chat.Tool) (*conversation, pbSeed, error) {
	conv, dialDur, _, err := p.dial(tools, 4*time.Minute)
	if err != nil {
		return nil, pbSeed{}, err
	}
	if err := conv.attachSession(); err != nil {
		conv.close("probe_attach_failed")
		return nil, pbSeed{}, err
	}
	p.track(conv.thread)
	c := code(label)
	u1 := user("请记住这个暗号：" + c + "。现在只回复两个字：已记住")
	r := p.turn(conv, pbFast, []chat.Message{u1})
	p.record("seed", merge(map[string]any{"label": label, "thread": conv.thread, "dial_ms": ms(dialDur)}, r.fields("")))
	if r.err != "" {
		conv.close("probe_seed_failed")
		return nil, pbSeed{}, fmt.Errorf("seed %s: %s", label, r.err)
	}
	return conv, pbSeed{label: label, thread: conv.thread, code: c, tools: tools, history: []chat.Message{u1, assistant(r.reply)}}, nil
}

// reattach validates and resumes a dropped session on a fresh socket.
func (p *pbEnv) reattach(scenario string, s pbSeed, req TurnRequest, question string, extra map[string]any) (*conversation, pbTurn, bool) {
	conv, dialDur, attempts, err := p.dial(s.tools, 4*time.Minute)
	if err != nil {
		p.record(scenario, merge(map[string]any{"label": s.label, "dial_err": err.Error()}, extra))
		return nil, pbTurn{}, false
	}
	before := p.get(conv, s.thread)
	attachStart := time.Now()
	if err := p.attachTo(conv, s.thread); err != nil {
		p.record(scenario, merge(map[string]any{"label": s.label, "attach_err": err.Error()}, extra))
		conv.close("probe_attach_failed")
		return nil, pbTurn{}, false
	}
	attachDur := time.Since(attachStart)
	conv.pending, conv.textPrefix, conv.current = s.pending, s.prefix, s.current
	messages := append(append([]chat.Message{}, s.history...), user(question))
	r := p.turn(conv, req, messages)
	ok := s.code != "" && strings.Contains(r.reply, s.code)
	fields := map[string]any{
		"label": s.label, "since_drop_s": int(time.Since(s.dropped).Seconds()) - int(r.total.Seconds()),
		"dial_ms": ms(dialDur), "dial_attempts": attempts, "get_ms": ms(before.dur), "get_status": before.status,
		"get_msgs": before.msgs, "get_err": before.err, "attach_ms": ms(attachDur), "recalled": ok,
		"setup_ms": ms(dialDur + before.dur + attachDur),
	}
	p.record(scenario, merge(fields, r.fields(""), extra))
	return conv, r, ok
}

// ---------------------------------------------------------------- scenarios

func (p *pbEnv) scenarioGetSemantics() {
	p.connMu.Lock()
	defer p.connMu.Unlock()
	conv, _, _, err := p.dial(nil, 4*time.Minute)
	if err != nil {
		p.record("get_semantics", map[string]any{"dial_err": err.Error()})
		return
	}
	random := NewUUID()
	never := p.get(conv, random)
	if err := conv.attachSession(); err != nil {
		p.record("get_semantics", map[string]any{"attach_err": err.Error()})
		conv.close("probe")
		return
	}
	p.track(conv.thread)
	empty := p.get(conv, conv.thread)
	r := p.turn(conv, pbFast, []chat.Message{user("只回复 OK")})
	afterOne := p.get(conv, conv.thread)
	var durs []int64
	for range 5 {
		durs = append(durs, ms(p.get(conv, conv.thread).dur))
	}
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	p.record("get_semantics", map[string]any{
		"never_created_status": never.status, "never_created_err": never.err,
		"fresh_attached_status": empty.status, "fresh_attached_msgs": empty.msgs,
		"after_one_turn_msgs": afterOne.msgs, "after_one_turn_events": afterOne.events, "turn_err": r.err,
		"get_ms_sorted": durs,
	})
	p.destroy(conv)
}

func (p *pbEnv) scenarioLongHistory() {
	p.connMu.Lock()
	defer p.connMu.Unlock()
	var sys strings.Builder
	for i := 0; sys.Len() < 13600; i++ {
		fmt.Fprintf(&sys, "规则 %d：回答要简短准确，只依据对话内容，不要编造，不要调用任何工具。\n", i)
	}
	codeA, codeB := code("jia"), code("yi")
	var history []chat.Message
	for i := range 60 {
		var b strings.Builder
		fmt.Fprintf(&b, "第 %d 条记录：", i)
		for j := 0; b.Len() < 1800; j++ {
			fmt.Fprintf(&b, "项目P%02d%02d 的负责人编号是 %06d，预算 %d 万元。", i, j, (i*7919+j*104729)%1000000, (i+j)*3%97)
		}
		if i == 3 {
			b.WriteString("特别注意：暗号甲是 " + codeA + "。")
		}
		if i == 50 {
			b.WriteString("特别注意：暗号乙是 " + codeB + "。")
		}
		history = append(history, user(b.String()), assistant(fmt.Sprintf("已记录第 %d 条。", i)))
	}
	size := 0
	for _, m := range history {
		size += len(m.Text())
	}
	req := TurnRequest{RequestID: "probe", AgentMode: "balanced", ThinkingEffort: "off", System: sys.String()}

	// Import path.
	conv, dialDur, _, err := p.dial(nil, 4*time.Minute)
	if err != nil {
		p.record("long_history", map[string]any{"dial_err": err.Error()})
		return
	}
	p.track(conv.thread)
	importStart := time.Now()
	if err := conv.importHistory(p.ctx, history); err != nil {
		p.record("long_history", map[string]any{"import_err": err.Error()})
		conv.close("probe")
		return
	}
	importDur := time.Since(importStart)
	if err := conv.attachSession(); err != nil {
		p.record("long_history", map[string]any{"attach_err": err.Error()})
		conv.close("probe")
		return
	}
	imported := p.get(conv, conv.thread)
	q1 := user("暗号甲是什么？只回复暗号本身。")
	msgs := append(append([]chat.Message{}, history...), q1)
	r1 := p.turn(conv, req, msgs)
	p.record("long_history", merge(map[string]any{
		"arm": "import", "history_msgs": len(history), "history_bytes": size, "system_bytes": sys.Len(),
		"dial_ms": ms(dialDur), "import_ms": ms(importDur), "setup_ms": ms(dialDur + importDur),
		"msgs_after_import": imported.msgs, "recalled": strings.Contains(r1.reply, codeA),
	}, r1.fields("")))
	msgs = append(msgs, assistant(r1.reply))

	q2 := user("暗号乙是什么？只回复暗号本身。")
	msgs = append(msgs, q2)
	r2 := p.turn(conv, req, msgs)
	afterHot := p.get(conv, conv.thread)
	p.record("long_history", merge(map[string]any{"arm": "hot", "recalled": strings.Contains(r2.reply, codeB), "msgs_after": afterHot.msgs}, r2.fields("")))
	msgs = append(msgs, assistant(r2.reply))

	s := pbSeed{label: "long", thread: conv.thread, code: codeA, history: msgs}
	p.drop(conv, false)
	s.dropped = time.Now()
	time.Sleep(20 * time.Second)

	conv2, r3, _ := p.reattach("long_history", s, req, "把暗号甲和暗号乙用加号连起来回复，不要其他内容。", map[string]any{"arm": "reattach", "expected_msgs": len(msgs)})
	if conv2 == nil {
		return
	}
	msgs = append(msgs, user("把暗号甲和暗号乙用加号连起来回复，不要其他内容。"), assistant(r3.reply))
	q4 := user("第 50 条记录里的暗号是什么？只回复暗号本身。")
	r4 := p.turn(conv2, req, append(msgs, q4))
	p.record("long_history", merge(map[string]any{"arm": "reattach_hot", "both_in_reattach": strings.Contains(r3.reply, codeA) && strings.Contains(r3.reply, codeB), "recalled": strings.Contains(r4.reply, codeB)}, r4.fields("")))
	p.destroy(conv2)
}

func (p *pbEnv) scenarioThinkingModeChange() {
	p.connMu.Lock()
	defer p.connMu.Unlock()
	conv, s, err := p.seedNew("think", nil)
	if err != nil {
		p.record("thinking", map[string]any{"err": err.Error()})
		return
	}
	p.drop(conv, false)
	s.dropped = time.Now()
	time.Sleep(15 * time.Second)
	n, _ := strconv.Atoi(s.code[len(s.code)-4:])
	want := strconv.Itoa(n * 3)
	req := TurnRequest{RequestID: "probe", AgentMode: "smart", ThinkingEffort: "high"}
	conv2, r, _ := p.reattach("thinking", s, req, "把暗号最后四位数字（作为整数）乘以 3，只回复结果数字。", map[string]any{"seed_mode": "fast", "reattach_mode": "smart/high", "want": want})
	if conv2 == nil {
		return
	}
	p.record("thinking", map[string]any{"correct": strings.Contains(r.reply, want), "thinking_events": r.thinking})
	p.destroy(conv2)
}

var pbWeather = []chat.Tool{{
	Name:        "get_weather",
	Description: "查询指定城市的当前天气。",
	Schema:      json.RawMessage(`{"type":"object","properties":{"city":{"type":"string","description":"城市名"}},"required":["city"]}`),
}}

func (p *pbEnv) drainFor(conv *conversation, d time.Duration) []string {
	var kinds []string
	deadline := time.After(d)
	for {
		select {
		case batch, ok := <-conv.batches:
			if !ok {
				return append(kinds, "<closed>")
			}
			for _, ev := range batch {
				kinds = append(kinds, ev.kind)
			}
		case <-deadline:
			return kinds
		}
	}
}

func (p *pbEnv) scenarioPendingTool(variant string, keepDevice bool, wait time.Duration) {
	p.connMu.Lock()
	defer p.connMu.Unlock()
	scenario := "pending_tool_" + variant
	conv, _, _, err := p.dial(pbWeather, 4*time.Minute)
	if err != nil {
		p.record(scenario, map[string]any{"dial_err": err.Error()})
		return
	}
	if err := conv.attachSession(); err != nil {
		p.record(scenario, map[string]any{"attach_err": err.Error()})
		conv.close("probe")
		return
	}
	p.track(conv.thread)
	u1 := user("请调用 get_weather 工具查询巴黎的天气，拿到工具结果后用一句话回答，并原样带上结果里的代码。")
	r1 := p.turn(conv, pbFast, []chat.Message{u1})
	if len(r1.tools) == 0 {
		p.record(scenario, merge(map[string]any{"note": "model did not call the tool"}, r1.fields("")))
		p.destroy(conv)
		return
	}
	call := assistant(r1.reply)
	if r1.reply == "" {
		call.Blocks = nil
	}
	for _, tu := range r1.tools {
		call.Blocks = append(call.Blocks, chat.Block{Type: "tool_use", ID: tu.ID, Name: tu.Name, Input: tu.Input})
	}
	s := pbSeed{label: variant, thread: conv.thread, tools: pbWeather, pending: conv.pending, prefix: conv.textPrefix, current: conv.current}
	p.drop(conv, keepDevice)
	s.dropped = time.Now()
	time.Sleep(wait)

	conv2, dialDur, _, err := p.dial(pbWeather, 4*time.Minute)
	if err != nil {
		p.record(scenario, map[string]any{"dial_err": err.Error()})
		return
	}
	before := p.get(conv2, s.thread)
	if err := p.attachTo(conv2, s.thread); err != nil {
		p.record(scenario, map[string]any{"attach_err": err.Error()})
		conv2.close("probe")
		return
	}
	postAttach := p.drainFor(conv2, 3*time.Second)
	conv2.pending, conv2.textPrefix, conv2.current = s.pending, s.prefix, s.current
	wx := fmt.Sprintf("WX-%04d", time.Now().UnixNano()/1000%10000)
	results := chat.Message{Role: "user"}
	for _, tu := range r1.tools {
		results.Blocks = append(results.Blocks, chat.Block{Type: "tool_result", ToolUseID: tu.ID, Content: []chat.Block{{Type: "text", Text: "巴黎：晴，23°C，代码 " + wx}}})
	}
	history := []chat.Message{u1, call, results}
	r2 := p.turn(conv2, pbFast, history)
	p.record(scenario, merge(map[string]any{
		"keep_device": keepDevice, "wait_s": int(wait.Seconds()), "dial_ms": ms(dialDur),
		"get_status": before.status, "get_msgs": before.msgs, "post_attach_frames": postAttach,
		"continued_with_result": strings.Contains(r2.reply, wx), "pending_after": len(conv2.pending),
	}, r1.fields("call_"), r2.fields("")))
	if r2.err != "" || len(conv2.pending) > 0 {
		p.destroy(conv2)
		return
	}
	// A new tool call after reattach must reach the new socket.
	history = append(history, assistant(r2.reply))
	u3 := user("再调用 get_weather 查询东京的天气。")
	r3 := p.turn(conv2, pbFast, append(history, u3))
	p.record(scenario+"_new_call", merge(map[string]any{"routed_to_new_socket": len(r3.tools) > 0}, r3.fields("")))
	p.destroy(conv2)
}

func (p *pbEnv) scenarioDualAttach() {
	p.connMu.Lock()
	defer p.connMu.Unlock()
	a, s, err := p.seedNew("dual", nil)
	if err != nil {
		p.record("dual_attach", map[string]any{"err": err.Error()})
		return
	}
	b, _, _, err := p.dial(nil, 4*time.Minute)
	if err != nil {
		p.record("dual_attach", map[string]any{"dial_err": err.Error()})
		p.destroy(a)
		return
	}
	if err := p.attachTo(b, s.thread); err != nil {
		p.record("dual_attach", map[string]any{"attach_err": err.Error()})
		b.close("probe")
		p.destroy(a)
		return
	}
	var aSeen []string
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case batch, ok := <-a.batches:
				if !ok {
					aSeen = append(aSeen, "<closed>")
					return
				}
				for _, ev := range batch {
					aSeen = append(aSeen, ev.kind)
				}
			case <-stop:
				return
			}
		}
	}()
	q := "我之前让你记住的暗号是什么？只回复暗号本身。"
	rb := p.turn(b, pbFast, append(append([]chat.Message{}, s.history...), user(q)))
	time.Sleep(2 * time.Second)
	close(stop)
	wg.Wait()
	aClosed := a.closed.Load()
	history := append(append([]chat.Message{}, s.history...), user(q), assistant(rb.reply))
	var ra pbTurn
	if !aClosed {
		ra = p.turn(a, pbFast, append(history, user("再说一次暗号，只回复暗号本身。")))
	}
	p.record("dual_attach", merge(map[string]any{
		"b_recalled": strings.Contains(rb.reply, s.code), "a_frames_during_b_turn": aSeen, "a_closed_by_upstream": aClosed,
		"a_recalled_after": strings.Contains(ra.reply, s.code),
	}, rb.fields("b_"), ra.fields("a_")))
	b.close("probe")
	p.destroy(a)
}

func (p *pbEnv) scenarioStagingAfterReattach() {
	p.connMu.Lock()
	defer p.connMu.Unlock()
	conv, s, err := p.seedNew("stage", nil)
	if err != nil {
		p.record("staging", map[string]any{"err": err.Error()})
		return
	}
	p.drop(conv, false)
	s.dropped = time.Now()
	time.Sleep(15 * time.Second)
	var filler strings.Builder
	for i := 0; filler.Len() < 80000; i++ {
		fmt.Fprintf(&filler, "填充第 %d 行：这是一段无关的填充文字，请忽略。\n", i)
	}
	conv2, r, _ := p.reattach("staging", s, pbFast, filler.String()+"\n忽略以上填充文字。我最开始让你记住的暗号是什么？只回复暗号本身。", map[string]any{"question_bytes": filler.Len()})
	if conv2 != nil {
		p.record("staging", map[string]any{"multi_frame": r.frames > 1})
		p.destroy(conv2)
	}
}

func (p *pbEnv) closeVariant(conv *conversation, variant string) {
	switch variant {
	case "close_frame":
		conv.writeMu.Lock()
		_ = conv.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(2*time.Second))
		conv.writeMu.Unlock()
		select {
		case <-conv.done:
		case <-time.After(3 * time.Second):
		}
	case "unregister_first":
		ctx, cancel := context.WithTimeout(p.ctx, 10*time.Second)
		conv.unregister(ctx)
		cancel()
		conv.registered.Store(false)
	}
	setDelete(p.m, false)
	conv.close("probe_slot")
}

func (p *pbEnv) scenarioSlotRelease() {
	p.connMu.Lock()
	defer p.connMu.Unlock()
	var conns []*conversation
	var fillErr string
	for len(conns) < 6 {
		conv, _, _, err := p.dial(nil, 0)
		if err != nil {
			fillErr = truncate(err.Error(), 100)
			break
		}
		conns = append(conns, conv)
	}
	p.record("slot_release", map[string]any{"free_slots": len(conns), "fill_stop": fillErr})
	if len(conns) == 0 {
		return
	}
	time.Sleep(3 * time.Second)
	for rep := range 2 {
		for _, variant := range []string{"raw_close", "close_frame", "unregister_first"} {
			victim := conns[0]
			conns = conns[1:]
			closed := time.Now()
			p.closeVariant(victim, variant)
			closeDur := time.Since(closed)
			var latency time.Duration
			attempts := 0
			for time.Since(closed) < 90*time.Second {
				attempts++
				conv, _, _, err := p.dial(nil, 0)
				if err == nil {
					latency = time.Since(closed)
					conns = append(conns, conv)
					break
				}
				time.Sleep(time.Second)
			}
			p.record("slot_release", map[string]any{"rep": rep, "variant": variant, "close_ms": ms(closeDur), "slot_free_after_ms": ms(latency), "dial_attempts": attempts, "got_slot": latency > 0})
			if latency == 0 {
				break
			}
		}
	}
	for _, conv := range conns {
		conv.close("probe_slot")
	}
}

func (p *pbEnv) longDormancy(s pbSeed, after time.Duration, wg *sync.WaitGroup) {
	defer wg.Done()
	time.Sleep(time.Until(s.dropped.Add(after)))
	p.connMu.Lock()
	defer p.connMu.Unlock()
	conv, _, _ := p.reattach("long_dormancy", s, pbFast, "我之前让你记住的暗号是什么？只回复暗号本身；如果不知道，只回复 UNKNOWN。", map[string]any{"target_min": int(after.Minutes())})
	if conv != nil {
		p.destroy(conv)
	}
}

func (p *pbEnv) cleanup() {
	p.connMu.Lock()
	defer p.connMu.Unlock()
	conv, _, _, err := p.dial(nil, 6*time.Minute)
	if err != nil {
		p.record("cleanup", map[string]any{"dial_err": err.Error(), "threads": p.thread})
		return
	}
	statuses := map[string]int{}
	for _, thread := range p.thread {
		_ = conv.write(map[string]any{"type": "session_delete", "payload": map[string]any{"session_id": thread}})
	}
	time.Sleep(3 * time.Second)
	for _, thread := range p.thread {
		statuses[thread[:8]] = p.get(conv, thread).status
	}
	p.record("cleanup", map[string]any{"statuses": statuses})
	conv.close("probe_cleanup")
}

func TestPlanB(t *testing.T) {
	store, err := auth.NewStore(os.Getenv("PROBE_ACCOUNTS"), time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(store, "", false, "", false)
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.OpenFile(os.Getenv("PROBE_OUT"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Minute)
	defer cancel()
	p := &pbEnv{t: t, m: m, id: os.Getenv("PROBE_ACCOUNT"), live: os.Getenv("PROBE_LIVE"), ctx: ctx, out: out}
	only := os.Getenv("PROBE_ONLY")
	run := func(name string, fn func()) {
		if only == "" || strings.Contains(","+only+",", ","+name+",") {
			fn()
		}
	}

	run("get", p.scenarioGetSemantics)

	var dormancy sync.WaitGroup
	run("dormancy", func() {
		p.connMu.Lock()
		var seeds []pbSeed
		for _, label := range []string{"l30", "l60"} {
			conv, s, err := p.seedNew(label, nil)
			if err != nil {
				p.record("long_dormancy", map[string]any{"err": err.Error()})
				continue
			}
			p.drop(conv, false)
			s.dropped = time.Now()
			seeds = append(seeds, s)
		}
		p.connMu.Unlock()
		for i, s := range seeds {
			dormancy.Add(1)
			go p.longDormancy(s, time.Duration(30*(i+1))*time.Minute, &dormancy)
		}
	})

	run("long", p.scenarioLongHistory)
	run("think", p.scenarioThinkingModeChange)
	run("tool", func() {
		p.scenarioPendingTool("unregister_15s", false, 15*time.Second)
		p.scenarioPendingTool("keepdevice_15s", true, 15*time.Second)
		p.scenarioPendingTool("unregister_90s", false, 90*time.Second)
	})
	run("dual", p.scenarioDualAttach)
	run("stage", p.scenarioStagingAfterReattach)
	run("slot", p.scenarioSlotRelease)

	dormancy.Wait()
	p.cleanup()
	m.cleanup.Wait()
}

func TestPlanBQuota(t *testing.T) {
	data, err := os.ReadFile(os.Getenv("PROBE_LIVE"))
	if err != nil {
		t.Fatal(err)
	}
	accounts, err := auth.ParseAccountsJSONBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	store, err := auth.NewStore(os.Getenv("PROBE_ACCOUNTS"), time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(store, "", false, "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, acct := range accounts {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		raw, err := m.FetchUsage(ctx, *acct)
		cancel()
		if err != nil {
			t.Logf("%s: %v", acct.ID, err)
			continue
		}
		if q := ParseQuota(raw); q != nil {
			t.Logf("%s token_left=%s session=%d%% monthly=%d%% sub=%s", acct.ID,
				time.Until(time.Unix(int64(acct.AccessTokenExpiry), 0)).Round(time.Second), q.SessionPercent, q.MonthlyPercent, q.SubscriptionType)
		}
	}
}

package quick

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"quick2api/internal/auth"
)

func TestParseQuota(t *testing.T) {
	if ParseQuota(nil) != nil || ParseQuota(map[string]any{"unrelated": true}) != nil {
		t.Fatal("expected nil quota for empty/unrelated payload")
	}
	raw := map[string]any{
		"monthly": map[string]any{
			"used":      float64(42),
			"limit":     float64(600),
			"percent":   float64(7),
			"resets_at": float64(1780000000),
		},
		"session": map[string]any{
			"used":              float64(100),
			"limit":             float64(100),
			"percent":           float64(100),
			"resets_at":         float64(1777777777),
			"resume_in_minutes": float64(18),
		},
		"subscription": map[string]any{
			"subscription_type": "FREE_TRIAL",
			"free_trial_metadata": map[string]any{
				"status": "ACTIVE",
				// As profile/usage sent it on 2026-12-12: Unix seconds.
				"expiry_date": float64(1799578158),
			},
		},
	}
	q := ParseQuota(raw)
	if q == nil {
		t.Fatal("expected non-nil quota")
	}
	if q.MonthlyUsed != 42 || q.MonthlyLimit != 600 || q.MonthlyPercent != 7 || q.MonthlyResetsAt != 1780000000 {
		t.Fatalf("unexpected monthly quota: %+v", q)
	}
	if q.SessionUsed != 100 || q.SessionLimit != 100 || q.SessionResumeMin != 18 || q.SessionResetsAt != 1777777777 {
		t.Fatalf("unexpected session quota: %+v", q)
	}
	if q.SubscriptionType != "FREE_TRIAL" || q.TrialStatus != "ACTIVE" || q.TrialExpiresAt != 1799578158 {
		t.Fatalf("unexpected subscription metadata: %+v", q)
	}
	raw["subscription"].(map[string]any)["free_trial_metadata"].(map[string]any)["expiry_date"] = float64(1799578158000)
	if q := ParseQuota(raw); q.TrialExpiresAt != 1799578158 {
		t.Fatalf("expiry in milliseconds read as %d", q.TrialExpiresAt)
	}
}

func TestParseQuotaEnterpriseOverageMonthly(t *testing.T) {
	// Live Enterprise profile/usage: monthly is null; the plan's 18 agent
	// hours (1080 minutes) arrive under overage_monthly with percent null.
	raw := map[string]any{
		"monthly": nil,
		"overage_monthly": map[string]any{
			"used":      float64(1),
			"limit":     float64(1080),
			"percent":   nil,
			"label":     "Monthly usage",
			"resets_at": float64(1798761600),
		},
		"session": map[string]any{
			"used":    float64(0),
			"limit":   float64(100),
			"percent": float64(0),
		},
	}
	q := ParseQuota(raw)
	if q == nil || !q.MonthlySoft || q.MonthlyUsed != 1 || q.MonthlyLimit != 1080 ||
		q.MonthlyPercent != 0 || q.MonthlyResetsAt != 1798761600 ||
		q.SessionLimit != 100 || q.OverageLimit != 0 {
		t.Fatalf("enterprise overage-only quota: %+v", q)
	}
	raw["overage_monthly"].(map[string]any)["used"] = float64(540)
	if q := ParseQuota(raw); q == nil || q.MonthlyPercent != 50 || !q.MonthlySoft {
		t.Fatalf("derived overage percent: %+v", q)
	}
	// An overage bucket without a limit means no monthly cap; used still shows.
	raw["overage_monthly"] = map[string]any{"used": float64(12), "limit": float64(0), "percent": nil}
	if q := ParseQuota(raw); q == nil || !q.MonthlySoft || q.MonthlyUsed != 12 || q.MonthlyLimit != 0 || q.MonthlyPercent != 0 {
		t.Fatalf("uncapped overage quota: %+v", q)
	}

	// When both buckets are present, keep them separate: the base monthly
	// stays the primary window and overage is a second one.
	dual := map[string]any{
		"monthly": map[string]any{
			"used": float64(600), "limit": float64(600), "percent": float64(100), "resets_at": float64(1798761600),
		},
		"overage_monthly": map[string]any{
			"used": float64(5), "limit": float64(200), "percent": nil, "resets_at": float64(1798761600),
		},
	}
	q = ParseQuota(dual)
	if q == nil || q.MonthlySoft || q.MonthlyUsed != 600 || q.MonthlyLimit != 600 || q.MonthlyPercent != 100 ||
		q.OverageUsed != 5 || q.OverageLimit != 200 || q.OveragePercent != 2 || q.OverageResetsAt != 1798761600 {
		t.Fatalf("dual monthly/overage quota: %+v", q)
	}
}

func TestProbeProxyAndSanitizeError(t *testing.T) {
	dir := writeAccountFiles(t, `{"accounts":[{"id":"a1","tenant_url":"https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev","access_token":"at","access_token_expiry":2000000000}]}`)
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(store, "", false)
	if err != nil {
		t.Fatal(err)
	}

	echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"203.0.113.42"}`))
	}))
	defer echoSrv.Close()

	ip, latency, err := mgr.ProbeProxy(context.Background(), auth.Account{ID: "a1"}, echoSrv.URL)
	if err != nil || ip != "203.0.113.42" || latency < 0 {
		t.Fatalf("ProbeProxy failed: ip=%q latency=%d err=%v", ip, latency, err)
	}

	// Dead proxy with credentials must fail cleanly without leaking userinfo.
	_, _, err = mgr.ProbeProxy(context.Background(), auth.Account{
		ID:       "a1",
		ProxyURL: "http://secretuser:secretpass@127.0.0.1:1",
	}, echoSrv.URL)
	if err == nil {
		t.Fatal("expected dead proxy error")
	}
	if strings.Contains(err.Error(), "secretuser") || strings.Contains(err.Error(), "secretpass") {
		t.Fatalf("proxy credentials leaked in error: %v", err)
	}
}

func TestReconcileReloadSelectiveInvalidation(t *testing.T) {
	gateway := newMockGateway(t)
	mgr := newTestManager(t, gateway.srv.URL)

	conversations := make(map[string]*conversation)
	for _, id := range []string{"keep", "removed", "disabled", "proxy-changed"} {
		acct := auth.Account{ID: id, TenantURL: gateway.srv.URL, AccessToken: "at", AccessTokenExpiry: 2000000000}
		conv, err := mgr.dialConversation(context.Background(), acct, TurnRequest{}, dialOptions{})
		if err != nil {
			t.Fatalf("dial %s: %v", id, err)
		}
		conv.publishSession("key-"+id, nil, false)
		conversations[id] = conv
	}

	mgr.ReconcileReload(auth.ReloadResult{
		Removed:      []string{"removed"},
		Disabled:     []string{"disabled"},
		ProxyChanged: []string{"proxy-changed"},
	})

	if mgr.Sessions() != 1 || conversations["keep"].closed.Load() {
		t.Fatalf("expected only 'keep' pooled, sessions=%d keepClosed=%v", mgr.Sessions(), conversations["keep"].closed.Load())
	}
	for _, id := range []string{"removed", "disabled", "proxy-changed"} {
		if !conversations[id].closed.Load() {
			t.Fatalf("expected %s conversation to be closed", id)
		}
	}
	waitFor(t, "invalidated sockets to close", func() bool { return mgr.ActiveConnections() == 1 })
}

func TestFetchIdentityRecordsProfileAndKeepsNoSocket(t *testing.T) {
	gateway := newMockGateway(t)
	mgr := newTestManager(t, gateway.srv.URL)

	if err := mgr.FetchIdentity(context.Background(), testAccount(gateway.srv.URL)); err != nil {
		t.Fatalf("FetchIdentity: %v", err)
	}
	acct, ok := mgr.store.GetAccount("a1")
	if !ok || acct.Email != "tester@example.com" || acct.DisplayName != "Tester" {
		t.Fatalf("profile not recorded: %+v", acct)
	}
	if mgr.ActiveConnections() != 0 {
		t.Fatalf("identity lookup must not keep a socket, live=%d", mgr.ActiveConnections())
	}
}

func TestClassifyErrorFrame(t *testing.T) {
	// 1. Real top-level SNCS FrameTooLarge error (no payload sub-object).
	rawFrameTooLarge := []byte(`{"type":"error","code":"FrameTooLarge","message":"This message is over the 64 KB size limit, so it was not sent. Try again with a smaller message.","trace_id":"t1","source":"sncs","retryable":false,"failed_frame_type":"user_message","thread_id":"th-1"}`)
	failure, ignore := classifyErrorFrame(rawFrameTooLarge, nil)
	if ignore {
		t.Fatal("FrameTooLarge must not be ignored")
	}
	if failure.Kind != "error" || failure.Code != "frame_too_large" || failure.Retryable || failure.FailedFrame != "user_message" {
		t.Fatalf("unexpected FrameTooLarge classification: %+v", failure)
	}
	if !strings.Contains(failure.Msg, "64 KB size limit") {
		t.Fatalf("expected original SNCS message, got %q", failure.Msg)
	}

	// 2. Background session_delete error must be ignored.
	rawDel := []byte(`{"type":"error","payload":{"message":"Error deleting session: session delete was not confirmed","operation":"session_delete","session_id":"th-1"}}`)
	var pDel map[string]any
	_ = json.Unmarshal([]byte(`{"message":"Error deleting session: session delete was not confirmed","operation":"session_delete","session_id":"th-1"}`), &pDel)
	if _, ignore = classifyErrorFrame(rawDel, pDel); !ignore {
		t.Fatal("expected session_delete error to be ignored")
	}

	cases := []struct {
		name      string
		raw       string
		payload   map[string]any
		kind      string
		code      string
		retryable bool
	}{
		{name: "delivery", raw: `{"type":"error","code":"InternalFailure","message":"Failed to deliver message to agent"}`, kind: "error", code: "InternalFailure", retryable: true},
		{name: "auth", raw: `{"type":"error"}`, payload: map[string]any{"error_code": "auth_error", "message": "ExpiredToken"}, kind: "error", code: "auth_error"},
		{name: "overflow", raw: `{"type":"error","code":"context_overflow","message":"context full"}`, kind: "error", code: "context_overflow"},
		{name: "throttling", raw: `{"type":"error","code":"ThrottlingException","status_code":429,"message":"slow down"}`, kind: "rate_limited", code: "ThrottlingException"},
		{name: "usage", raw: `{"type":"error"}`, payload: map[string]any{"error_code": "usage_limit", "message": "quota exhausted"}, kind: "usage_blocked", code: "usage_limit"},
		{name: "overloaded", raw: `{"type":"error","code":"service_overloaded","message":"busy"}`, kind: "error", code: "service_overloaded", retryable: true},
		{name: "explicit flag wins", raw: `{"type":"error","code":"service_overloaded","retryable":false}`, kind: "error", code: "service_overloaded"},
		{name: "permission write", raw: `{"type":"error","code":"PermissionWriteFailure","message":"Failed to save permission decision. Please try again.","retryable":false}`, kind: "error", code: "PermissionWriteFailure", retryable: true},
	}
	for _, tc := range cases {
		failure, ignore := classifyErrorFrame([]byte(tc.raw), tc.payload)
		if ignore || failure.Kind != tc.kind || failure.Code != tc.code || failure.Retryable != tc.retryable {
			t.Errorf("%s: got %+v ignore=%v, want kind=%s code=%s retryable=%v", tc.name, failure, ignore, tc.kind, tc.code, tc.retryable)
		}
	}

	// 3. EventStream exception frames classify by their exception type.
	if failure := exceptionError(&DecodedAIDPFrame{IsError: true, ErrorCode: "ServiceUnavailableException", ErrorMsg: "try later"}); !failure.Retryable {
		t.Fatalf("ServiceUnavailableException must be retryable: %+v", failure)
	}
	if failure := exceptionError(&DecodedAIDPFrame{IsError: true, ErrorCode: "ThrottlingException"}); failure.Kind != "rate_limited" {
		t.Fatalf("ThrottlingException must rate-limit the account: %+v", failure)
	}

	// 4. Bare unknown error must preserve raw JSON snippet instead of opaque generic text.
	unknown, _ := classifyErrorFrame([]byte(`{"type":"error","weird_field":"diagnostic_value"}`), nil)
	if !strings.Contains(unknown.Msg, "diagnostic_value") || unknown.Code != "upstream_error" {
		t.Fatalf("expected raw snippet in fallback message, got %+v", unknown)
	}
}

func TestPlanTurnFramesSingleAndStaged(t *testing.T) {
	// 1. Small prompt stays single-turn untouched.
	turns, sz, err := PlanTurnFrames(TurnRequest{
		CustomPrompt:   "You are helpful.",
		Text:           "Hello <world> & friends",
		AgentMode:      "opus_4_6",
		ThinkingEffort: "high",
	}, "QUICK_WORK_DESKTOP_WINDOWS", MaxInnerUserMessageBytes)
	if err != nil || len(turns) != 1 || sz > MaxInnerUserMessageBytes {
		t.Fatalf("expected 1 turn under limit, got len=%d sz=%d err=%v", len(turns), sz, err)
	}
	if turns[0].IsStaging || turns[0].CustomPrompt != "You are helpful." || turns[0].Text != "Hello <world> & friends" {
		t.Fatalf("single turn mutated: %+v", turns[0])
	}

	// Verify MarshalAIDPInner does not bloat <, >, & with HTML escapes.
	rawInner, err := MarshalAIDPInner(map[string]string{"x": "<tag>a&b</tag>"})
	if err != nil || !strings.Contains(string(rawInner), "<tag>a&b</tag>") {
		t.Fatalf("expected unescaped HTML in MarshalAIDPInner, got %q err=%v", string(rawInner), err)
	}

	// 2. CPA-style oversized prompt (54KB CustomPrompt + 23KB Text + Attachments) -> 2 turns, every frame <= 58KB.
	bigCP := strings.Repeat("TOOL_SCHEMA_LINE_0123456789\n", 1950)         // ~54.6KB
	bigText := strings.Repeat("CONVERSATION_LINE_\"quoted\"_<tag>\n", 700) // ~23.1KB
	atts := []Attachment{{Type: "image", Name: "shot.jpg", Size: 150000, MimeType: "image/jpeg", AttachmentID: "att-1", Path: "/data/s3files/attached_files/shot.jpg"}}
	turns, _, err = PlanTurnFrames(TurnRequest{
		CustomPrompt:        bigCP,
		CompactCustomPrompt: "[Direct API Tool-Calling Mode] Use <quick_tool_call>.",
		Text:                bigText,
		AgentMode:           "opus_4_6",
		ThinkingEffort:      "high",
		Attachments:         atts,
	}, "QUICK_WORK_DESKTOP_WINDOWS", MaxInnerUserMessageBytes)
	if err != nil {
		t.Fatalf("PlanTurnFrames failed: %v", err)
	}
	if len(turns) != 2 {
		t.Fatalf("expected 2 turns for 54KB CP + 23KB Text (keeping full CP inline), got %d", len(turns))
	}
	if !turns[0].IsStaging || turns[0].ThinkingEffort != "low" || len(turns[0].Attachments) != 1 {
		t.Fatalf("unexpected staging turn 0 (expected attachments staged on turn 0): isStaging=%v effort=%s atts=%d", turns[0].IsStaging, turns[0].ThinkingEffort, len(turns[0].Attachments))
	}
	if turns[1].IsStaging || turns[1].ThinkingEffort != "high" || len(turns[1].Attachments) != 0 || turns[1].CustomPrompt != bigCP {
		t.Fatalf("expected full 54KB CustomPrompt preserved inline on final turn 1 without attachment bloat: isStaging=%v effort=%s atts=%d cpLen=%d", turns[1].IsStaging, turns[1].ThinkingEffort, len(turns[1].Attachments), len(turns[1].CustomPrompt))
	}
	for i, tr := range turns {
		frame := buildUserMessageFrame(sampleUUID, "QUICK_WORK_DESKTOP_WINDOWS", "en-US", "opus_4_6", tr.ThinkingEffort, tr.CustomPrompt, tr.Text, tr.Attachments)
		b, merr := MarshalAIDPInner(frame)
		if merr != nil || len(b) > MaxInnerUserMessageBytes {
			t.Fatalf("turn %d exceeded %d bytes: len=%d err=%v", i, MaxInnerUserMessageBytes, len(b), merr)
		}
		if !utf8.ValidString(tr.Text) {
			t.Fatalf("turn %d produced invalid UTF-8", i)
		}
	}
	// 2a. Regression: 57KB CustomPrompt + 5 delivered image attachments + 135KB conversation
	// must keep full CustomPrompt inline on the final turn (preventing prompt-attack guardrail false positives)
	// by placing attachments on Turn 0 and staying <= MaxInnerUserMessageBytes on every frame.
	cp57k := "CRITICAL RULES: NEVER invoke built-in tools.\n" + strings.Repeat("TOOL_AND_SYS_LINE_0123456789\n", 1960) // ~57KB raw
	conv135k := strings.Repeat("CONVERSATION_HISTORY_LINE_0123456789\n", 3650)                                         // ~135KB raw
	fiveAtts := make([]Attachment, 5)
	for i := range fiveAtts {
		fiveAtts[i] = Attachment{
			Type:          "image",
			Name:          "shot.png",
			Size:          500000,
			MimeType:      "image/png",
			AttachmentID:  "00000000-0000-4000-8000-000000000000",
			ContentSha256: strings.Repeat("a", 64),
			Path:          "/data/s3files/sessions/00000000-0000-4000-8000-000000000000/workspace/attached_files/shot.png",
		}
	}
	turns57, _, err := PlanTurnFrames(TurnRequest{
		CustomPrompt:        cp57k,
		CompactCustomPrompt: "[Direct API Tool-Calling Mode] Use <quick_tool_call>.",
		StageableCustomBody: "FALLBACK_BODY",
		Text:                conv135k,
		AgentMode:           "opus_4_6",
		ThinkingEffort:      "high",
		Attachments:         fiveAtts,
	}, "QUICK_WORK_DESKTOP_WINDOWS", MaxInnerUserMessageBytes)
	if err != nil {
		t.Fatalf("PlanTurnFrames 57KB+5atts failed: %v", err)
	}
	if len(turns57) < 3 {
		t.Fatalf("expected >=3 turns for 57KB CP + 135KB conv + 5 atts, got %d", len(turns57))
	}
	if len(turns57[0].Attachments) != 5 || len(turns57[len(turns57)-1].Attachments) != 0 {
		t.Fatalf("expected all 5 attachments on turn 0 and 0 on final turn, got t0=%d tLast=%d", len(turns57[0].Attachments), len(turns57[len(turns57)-1].Attachments))
	}
	if turns57[len(turns57)-1].CustomPrompt != cp57k {
		t.Fatalf("expected full 57KB CustomPrompt kept inline on final turn")
	}
	for i, tr := range turns57 {
		frame := buildUserMessageFrame(sampleUUID, "QUICK_WORK_DESKTOP_WINDOWS", "en-US", "opus_4_6", tr.ThinkingEffort, tr.CustomPrompt, tr.Text, tr.Attachments)
		b, merr := MarshalAIDPInner(frame)
		if merr != nil || len(b) > MaxInnerUserMessageBytes {
			t.Fatalf("57KB+5atts turn %d exceeded %d bytes: len=%d err=%v", i, MaxInnerUserMessageBytes, len(b), merr)
		}
		if i < len(turns57)-1 && strings.Contains(tr.Text, "CRITICAL RULES") {
			t.Fatalf("57KB+5atts staging turn %d leaked CustomPrompt into user text", i)
		}
	}

	// 2a2. Attachment-only overflow: 57KB CP + 4KB Text fits without attachments, but 10 attachments push singleSize > limit.
	tenAtts := append(append([]Attachment{}, fiveAtts...), fiveAtts...)
	turnsAttOnly, _, err := PlanTurnFrames(TurnRequest{
		CustomPrompt:   cp57k,
		Text:           strings.Repeat("Short reply prompt.\n", 180), // ~3.6KB
		AgentMode:      "opus_4_6",
		ThinkingEffort: "high",
		Attachments:    tenAtts,
	}, "QUICK_WORK_DESKTOP_WINDOWS", MaxInnerUserMessageBytes)
	if err != nil {
		t.Fatalf("PlanTurnFrames attachment-only overflow failed: %v", err)
	}
	if len(turnsAttOnly) != 2 || len(turnsAttOnly[0].Attachments) != 10 || len(turnsAttOnly[1].Attachments) != 0 || turnsAttOnly[1].CustomPrompt != cp57k {
		t.Fatalf("expected 2 turns (attachments on turn 0, full CP inline on turn 1), got len=%d t0Atts=%d t1Atts=%d cpMatch=%v",
			len(turnsAttOnly), len(turnsAttOnly[0].Attachments), len(turnsAttOnly[len(turnsAttOnly)-1].Attachments), turnsAttOnly[len(turnsAttOnly)-1].CustomPrompt == cp57k)
	}
	for i, tr := range turnsAttOnly {
		frame := buildUserMessageFrame(sampleUUID, "QUICK_WORK_DESKTOP_WINDOWS", "en-US", "opus_4_6", tr.ThinkingEffort, tr.CustomPrompt, tr.Text, tr.Attachments)
		b, merr := MarshalAIDPInner(frame)
		if merr != nil || len(b) > MaxInnerUserMessageBytes {
			t.Fatalf("att-only overflow turn %d exceeded %d bytes: len=%d err=%v", i, MaxInnerUserMessageBytes, len(b), merr)
		}
	}
	// 2b. Huge CustomPrompt (~110KB, e.g. SillyTavern card + closing preset) uses hybrid inline fill:
	// packs the largest tail (~60KB, including closing rules) into final turn's custom_prompt,
	// and stages only the opening prefix into Turn 0 (keeping CRITICAL RULES out of user text).
	hugeCP := "CRITICAL RULES: NEVER invoke built-in tools.\n" + strings.Repeat("SYS_DOC_LINE_0123456789\n", 4600) + "CLOSING_PRESET_CANARY\n"
	neutralBody := "OPENING_LORE_CANARY\n" + strings.Repeat("NEUTRAL_REF_LINE_0123456789\n", 3900) + "CLOSING_PRESET_CANARY\n"
	turnsHuge, _, err := PlanTurnFrames(TurnRequest{
		CustomPrompt:        hugeCP,
		CompactCustomPrompt: "[Direct API Tool-Calling Mode] Use <quick_tool_call>.",
		StageableCustomBody: neutralBody,
		Text:                "Final user question.",
		AgentMode:           "opus_4_6",
		ThinkingEffort:      "high",
	}, "QUICK_WORK_DESKTOP_WINDOWS", MaxInnerUserMessageBytes)
	if err != nil {
		t.Fatalf("PlanTurnFrames huge CP failed: %v", err)
	}
	if len(turnsHuge) != 2 {
		t.Fatalf("expected 2 turns for 110KB body via hybrid inline tail (~50KB staged + ~60KB inline CP), got %d", len(turnsHuge))
	}
	if strings.Contains(turnsHuge[0].Text, "CRITICAL RULES") || strings.Contains(turnsHuge[0].Text, "CLOSING_PRESET_CANARY") {
		t.Fatalf("staging turn 0 must NOT contain CRITICAL RULES or closing preset tail")
	}
	if !strings.Contains(turnsHuge[0].Text, "OPENING_LORE_CANARY") {
		t.Fatalf("expected opening prefix in staging turn 0")
	}
	finalHugeCP := turnsHuge[len(turnsHuge)-1].CustomPrompt
	if !strings.Contains(finalHugeCP, "<quick_tool_call>") || !strings.Contains(finalHugeCP, "CLOSING_PRESET_CANARY") {
		t.Fatalf("expected CompactCustomPrompt + closing preset tail in final custom_prompt, got len=%d", len(finalHugeCP))
	}
	for i, tr := range turnsHuge {
		frame := buildUserMessageFrame(sampleUUID, "QUICK_WORK_DESKTOP_WINDOWS", "en-US", "opus_4_6", tr.ThinkingEffort, tr.CustomPrompt, tr.Text, tr.Attachments)
		b, merr := MarshalAIDPInner(frame)
		if merr != nil || len(b) > MaxInnerUserMessageBytes {
			t.Fatalf("huge CP turn %d exceeded %d bytes: len=%d err=%v", i, MaxInnerUserMessageBytes, len(b), merr)
		}
	}

	// 2c. Oversized tool-mode CustomPrompt (25KB tools + 50KB system = 75KB > 63KB):
	// keeps 100% of tool definitions + tail of system prompt in final custom_prompt,
	// staging ONLY the opening system prefix so zero JSON tool schemas enter user_message.text.
	toolInline25k := "[Direct API Tool-Calling Mode]\nDeclared Caller Tools:\n" + strings.Repeat("- {\"name\":\"tool_x\",\"description\":\"desc 0123456789\"}\n", 480)
	sysBody50k := "SYS_HEAD_CANARY\n" + strings.Repeat("SYSTEM_GUIDELINE_LINE_0123456789\n", 1500) + "SYS_TAIL_CANARY\n"
	turnsToolHybrid, _, err := PlanTurnFrames(TurnRequest{
		CustomPrompt:           toolInline25k + "\n\n" + sysBody50k,
		CompactCustomPrompt:    "[Direct API Tool-Calling Mode] Use <quick_tool_call>.",
		ToolInlineCustomPrompt: toolInline25k,
		StageableSystemBody:    sysBody50k,
		StageableCustomBody:    "Declared Caller Tools:\n" + sysBody50k,
		Text:                   "Call tool_x.",
		AgentMode:              "opus_4_6",
		ThinkingEffort:         "high",
	}, "QUICK_WORK_DESKTOP_WINDOWS", MaxInnerUserMessageBytes)
	if err != nil {
		t.Fatalf("PlanTurnFrames tool hybrid failed: %v", err)
	}
	if len(turnsToolHybrid) != 2 {
		t.Fatalf("expected 2 turns for 75KB tool+system hybrid, got %d", len(turnsToolHybrid))
	}
	if strings.Contains(turnsToolHybrid[0].Text, "Declared Caller Tools") || !strings.Contains(turnsToolHybrid[0].Text, "SYS_HEAD_CANARY") {
		t.Fatalf("expected only system prefix (zero tool schemas) in turn 0")
	}
	finalToolCP := turnsToolHybrid[1].CustomPrompt
	if !strings.Contains(finalToolCP, "Declared Caller Tools") || !strings.Contains(finalToolCP, "SYS_TAIL_CANARY") {
		t.Fatalf("expected 100%% of tools + system tail in final custom_prompt")
	}
	for i, tr := range turnsToolHybrid {
		frame := buildUserMessageFrame(sampleUUID, "QUICK_WORK_DESKTOP_WINDOWS", "en-US", "opus_4_6", tr.ThinkingEffort, tr.CustomPrompt, tr.Text, tr.Attachments)
		b, merr := MarshalAIDPInner(frame)
		if merr != nil || len(b) > MaxInnerUserMessageBytes {
			t.Fatalf("tool hybrid turn %d exceeded %d bytes: len=%d err=%v", i, MaxInnerUserMessageBytes, len(b), merr)
		}
	}

	// 3. Modest CustomPrompt (4KB) + huge UTF-8 Chinese/escaped Text (130KB) -> keeps full CustomPrompt inline on final turn & preserves valid UTF-8.
	smallCP := "SYSTEM_KEEP_INLINE_" + strings.Repeat("S", 4000)
	cjkText := strings.Repeat("中文多字节内容\"引号\"\\反斜杠\n", 4000)
	turns, _, err = PlanTurnFrames(TurnRequest{
		CustomPrompt:   smallCP,
		Text:           cjkText,
		AgentMode:      "opus_4_6",
		ThinkingEffort: "medium",
	}, "QUICK_WORK_DESKTOP_WINDOWS", MaxInnerUserMessageBytes)
	if err != nil {
		t.Fatalf("PlanTurnFrames CJK failed: %v", err)
	}
	if len(turns) < 3 {
		t.Fatalf("expected >=3 turns for 130KB CJK text, got %d", len(turns))
	}
	if turns[len(turns)-1].CustomPrompt != smallCP {
		t.Fatalf("expected modest CustomPrompt to stay inline on final turn")
	}
	for i, tr := range turns {
		frame := buildUserMessageFrame(sampleUUID, "QUICK_WORK_DESKTOP_WINDOWS", "en-US", "opus_4_6", tr.ThinkingEffort, tr.CustomPrompt, tr.Text, tr.Attachments)
		b, _ := MarshalAIDPInner(frame)
		if len(b) > MaxInnerUserMessageBytes {
			t.Fatalf("CJK turn %d exceeded limit: %d", i, len(b))
		}
		if !utf8.ValidString(tr.Text) {
			t.Fatalf("CJK turn %d split mid-rune", i)
		}
	}

	// 4. Absurdly huge 1.5MB prompt fails fast with ContextOverflowError.
	_, _, err = PlanTurnFrames(TurnRequest{
		Text:           strings.Repeat("A", 1_500_000),
		AgentMode:      "opus_4_6",
		ThinkingEffort: "low",
	}, "QUICK_WORK_DESKTOP_WINDOWS", MaxInnerUserMessageBytes)
	var ovErr *ContextOverflowError
	if !errors.As(err, &ovErr) {
		t.Fatalf("expected ContextOverflowError for 1.5MB prompt, got %v", err)
	}
	// The error carries the token estimate the HTTP layer words for clients:
	// 16 frames of 63,000 bytes is the staging ceiling, and a request over it
	// must estimate above that ceiling even where per-frame overhead hides.
	if want := MaxStagedTurns * MaxInnerUserMessageBytes / bytesPerToken; ovErr.Limit != want {
		t.Fatalf("Limit = %d, want %d", ovErr.Limit, want)
	}
	if ovErr.Tokens <= ovErr.Limit {
		t.Fatalf("Tokens = %d must exceed Limit = %d", ovErr.Tokens, ovErr.Limit)
	}
	if ovErr.Tokens < 1_500_000/bytesPerToken {
		t.Fatalf("Tokens = %d understates the 1.5MB prompt", ovErr.Tokens)
	}
}

func TestUploadAndDeliverAttachmentFlow(t *testing.T) {
	dir := writeAccountFiles(t, `{"accounts":[{"id":"a1","tenant_url":"https://127.0.0.1:1","access_token":"at","access_token_expiry":2000000000}]}`)
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := NewManager(store, "", false)
	if err != nil {
		t.Fatal(err)
	}

	dlpPolls := 0
	deliveredTID := ""
	blockDLP := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/integration/quick-work/upload-attachment":
			_, _ = w.Write([]byte(`{"attachmentId":"att-xyz-123"}`))
		case r.URL.Path == "/integration/quick-work/attachment-dlp-status":
			dlpPolls++
			if blockDLP {
				_, _ = w.Write([]byte(`{"dlpJobStatus":"COMPLETED","policyAction":"BLOCK","dlpPolicyMessage":"sensitive data blocked"}`))
				return
			}
			if dlpPolls == 1 {
				_, _ = w.Write([]byte(`{"dlpJobStatus":"IN_PROGRESS"}`))
				return
			}
			_, _ = w.Write([]byte(`{"dlpJobStatus":"COMPLETED","policyAction":"ALLOW"}`))
		case r.URL.Path == "/integration/quick-work/qbs-event":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			ia := body["eventBody"].(map[string]any)["invokeAgent"].(map[string]any)
			deliveredTID = ia["path"].(string)
			inner, _ := json.Marshal(map[string]any{"path": "/data/s3files/sessions/tid-1/workspace/attached_files/pic.png"})
			apiResp, _ := json.Marshal(map[string]any{"type": "api_response", "status": 200, "body": string(inner)})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"eventResponse": map[string]any{"invokeAgentResponse": string(apiResp)},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	acct := auth.Account{ID: "a1", TenantURL: srv.URL, AccessToken: "at"}
	att, err := mgr.UploadAndDeliverAttachment(context.Background(), acct, "tid-1", "pic.png", "image/png", []byte("pngbytes"))
	if err != nil {
		t.Fatalf("UploadAndDeliverAttachment failed: %v", err)
	}
	if att.AttachmentID != "att-xyz-123" || att.Path != "/data/s3files/sessions/tid-1/workspace/attached_files/pic.png" || deliveredTID != "files/upload/tid-1" || dlpPolls != 2 {
		t.Fatalf("unexpected attachment delivery result: att=%+v deliveredTID=%q dlpPolls=%d", att, deliveredTID, dlpPolls)
	}

	blockDLP = true
	if _, err := mgr.UploadAndDeliverAttachment(context.Background(), acct, "tid-1", "bad.png", "image/png", []byte("x")); err == nil || !strings.Contains(err.Error(), "sensitive data blocked") {
		t.Fatalf("expected DLP block error, got %v", err)
	}
}

func TestParseConnectedUserProfile(t *testing.T) {
	raw := json.RawMessage(`{"client_id":"1","user":{"sub":"sub-1","email":"alice@example.com","name":"Alice Chen","aws_account_id":"123456789012","external_id":"ext-1"}}`)
	email, name, awsID, extID := parseConnectedUserProfile(raw)
	if email != "alice@example.com" || name != "Alice Chen" || awsID != "123456789012" || extID != "ext-1" {
		t.Fatalf("unexpected profile: email=%q name=%q awsID=%q extID=%q", email, name, awsID, extID)
	}

	// Fallback to first_name + last_name and sub when name/external_id are empty.
	raw2 := json.RawMessage(`{"user":{"sub":"sub-2","email":"bob@example.com","first_name":"Bob","last_name":"Lee"}}`)
	email, name, _, extID = parseConnectedUserProfile(raw2)
	if email != "bob@example.com" || name != "Bob Lee" || extID != "sub-2" {
		t.Fatalf("unexpected fallback profile: email=%q name=%q extID=%q", email, name, extID)
	}
}

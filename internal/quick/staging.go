package quick

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"quick2api/internal/prompts"
)

const (
	// MaxInnerUserMessageBytes is the conservative byte ceiling for one AIDP inner
	// user_message JSON frame. AWS Quick SNCS accepts frames up to ~64,992 bytes and
	// rejects frames above ~65,392 bytes with FrameTooLarge, so 63,000 leaves ~2 KB headroom.
	MaxInnerUserMessageBytes = 63000

	// MinFinalTextHeadroom is the minimum byte budget reserved for the final turn's
	// text when keeping CustomPrompt intact in the final turn's custom_prompt slot.
	// Keeping CustomPrompt in custom_prompt avoids moving tool/system directives into
	// user-role messages (which AWS Quick's built-in prompt-attack guardrail inspects).
	MinFinalTextHeadroom = 128

	// MaxStagedTurns caps automatic multi-turn context staging (~1 MB of frames).
	// Every part is a model call reading all parts before it, so a session
	// that already holds history stages no more than this; a fresh session
	// imports most of an oversized message as history instead (splitTurnText).
	MaxStagedTurns = 16

	// HistoryPartBytes bounds one part of an oversized user message imported
	// as history (splitTurnText). Quick's history store took a 2.1 MB message
	// in one event (production, 2026-12-17); parts of half that stay inside it.
	HistoryPartBytes = 1 << 20
)

// ContextOverflowError indicates a prompt exceeds the gateway's safe multi-turn staging cap.
type ContextOverflowError struct {
	Msg string
	// Tokens is the estimated token count of the request and Limit the
	// staging ceiling it exceeded, in the same unit. The HTTP layer words
	// each protocol's error from these, so it never parses Msg.
	Tokens int
	Limit  int
}

func (e *ContextOverflowError) Error() string {
	return e.Msg
}

// bytesPerToken estimates tokens from the UTF-8 byte counts staging measures
// its frames in. A frame is JSON carrying English instructions, tool schemas
// and the conversation; about four bytes per token is the usual estimate for
// that mix (Anthropic's tokenizer averages a little over three). Using one
// rate for the request and for the limit keeps the two comparable.
const bytesPerToken = 4

// contextOverflow builds the error for a request staging cannot carry. request
// and limit are byte counts from the same measurement: the request's inner
// frame size against the frame budget it overflowed.
func contextOverflow(msg string, request, limit int) *ContextOverflowError {
	maxTokens := (limit + bytesPerToken - 1) / bytesPerToken
	tokens := (request + bytesPerToken - 1) / bytesPerToken
	if tokens <= maxTokens {
		// The request overflowed staging, so it is over the limit even when
		// the one-frame byte estimate lands just under the raw frame budget:
		// every staged frame spends part of its budget on its own header and
		// directive, which the single-frame measurement cannot see.
		tokens = maxTokens + 1
	}
	return &ContextOverflowError{Msg: msg, Tokens: tokens, Limit: maxTokens}
}

type stagedTurn struct {
	Text           string
	CustomPrompt   string
	ThinkingEffort string
	Attachments    []Attachment
	IsStaging      bool
	// Kind is what the part carries: "conversation" (the user's text),
	// "reference" (system prompt) or "attachments".
	Kind string
}

func buildUserMessageFrame(threadID, surface, locale, agentMode, thinkingEffort, customPrompt, text string, attachments []Attachment) map[string]any {
	payload := map[string]any{
		"traceId":            NewUUID(),
		"text":               text,
		"message_id":         NewUUID(),
		"thread_id":          threadID,
		"agent_mode":         agentMode,
		"thinking_effort":    thinkingEffort,
		"auto_routing":       false,
		"web_search_enabled": false,
		"chat_agent_id":      nil,
		// Sizing only: the real zone name is at most ~30 bytes longer, well
		// inside the headroom under Quick's frame limit.
		"user_timezone": "UTC",
		"user_locale":   locale,
		"surfaceType":   surface,
	}
	if customPrompt != "" {
		payload["custom_prompt"] = customPrompt
	} else {
		payload["custom_prompt"] = nil
	}
	if len(attachments) > 0 {
		payload["attachments"] = attachments
	}
	return map[string]any{
		"type":    "user_message",
		"payload": payload,
	}
}

const sampleUUID = "00000000-0000-4000-8000-000000000000"

func measureUserMessageInnerBytes(surface, locale, agentMode, thinkingEffort, customPrompt, text string, attachments []Attachment) (int, error) {
	frame := buildUserMessageFrame(sampleUUID, surface, locale, agentMode, thinkingEffort, customPrompt, text, attachments)
	b, err := MarshalAIDPInner(frame)
	if err != nil {
		return 0, err
	}
	return len(b), nil
}

// jsonEscapes is how many bytes each kind of character takes inside a JSON
// string MarshalAIDPInner writes. It is read off the encoder rather than
// written down: Go's JSON rewrite changed it (a byte that is not UTF-8 became
// a raw U+FFFD instead of \ufffd), and frames must be sized as they are sent.
var jsonEscapes = measureJSONEscapes()

type jsonEscapeSizes struct {
	ascii [utf8.RuneSelf]int
	// invalid is a byte that is not part of a UTF-8 character, which the
	// encoder replaces with U+FFFD; separator is U+2028 or U+2029, which it
	// escapes. Every other character is written as it is.
	invalid, separator int
}

func measureJSONEscapes() jsonEscapeSizes {
	var sizes jsonEscapeSizes
	quoted := func(s string) int {
		b, _ := MarshalAIDPInner(s)
		return len(b) - len(`""`)
	}
	for c := range sizes.ascii {
		sizes.ascii[c] = quoted(string(rune(c)))
	}
	sizes.invalid = quoted("\x80")
	sizes.separator = quoted("\u2028")
	return sizes
}

// jsonEscapedLen is len(MarshalAIDPInner(s)) without the quotes. It is the
// sum of the lengths of s's characters, so a text cut where a character starts
// measures as the sum of its parts.
func jsonEscapedLen(s string) int {
	n := 0
	for i := 0; i < len(s); {
		if c := s[i]; c < utf8.RuneSelf {
			n += jsonEscapes.ascii[c]
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1:
			n += jsonEscapes.invalid
		case r == '\u2028' || r == '\u2029':
			n += jsonEscapes.separator
		default:
			n += size
		}
		i += size
	}
	return n
}

// frameSizer sizes the user_message frames PlanTurnFrames tries as
// measureUserMessageInnerBytes does, without encoding them: a frame is the
// same fields around its custom prompt and text, so it measures as the frame
// without them plus their escaped lengths. The planner's searches try dozens
// of cuts of a prompt or a text of up to a megabyte, and encoding every
// candidate frame whole was 5% of the gateway's CPU (production, 2026-12-14).
type frameSizer struct {
	surface, locale, agentMode string
	attachments                []Attachment
	bare                       map[bareFrame]int
}

// bareFrame is a frame without custom prompt and text. Those differ only in
// their effort and in whether they carry the request's attachments.
type bareFrame struct {
	effort      string
	attachments bool
}

// noPrompt is the prompt length of a frame without custom prompt, whose
// custom_prompt is null.
const noPrompt = -1

func newFrameSizer(surface string, req TurnRequest) *frameSizer {
	return &frameSizer{surface: surface, locale: req.UserLocale, agentMode: req.AgentMode, attachments: req.Attachments, bare: make(map[bareFrame]int)}
}

// size is the size of the frame with effort, the request's attachments when
// withAttachments, a custom prompt of escaped length prompt (promptLen) and a
// text of escaped length text (jsonEscapedLen).
func (s *frameSizer) size(effort string, withAttachments bool, prompt, text int) (int, error) {
	key := bareFrame{effort: effort, attachments: withAttachments && len(s.attachments) > 0}
	size, ok := s.bare[key]
	if !ok {
		var attachments []Attachment
		if key.attachments {
			attachments = s.attachments
		}
		var err error
		if size, err = measureUserMessageInnerBytes(s.surface, s.locale, s.agentMode, effort, "", "", attachments); err != nil {
			return 0, err
		}
		s.bare[key] = size
	}
	if prompt != noPrompt {
		size += len(`""`) - len("null") + prompt
	}
	return size + text, nil
}

// promptLen is the escaped length of a custom prompt, noPrompt for none.
func promptLen(prompt string) int {
	if prompt == "" {
		return noPrompt
	}
	return jsonEscapedLen(prompt)
}

// PlanTurnFrames decides whether req fits inside a single Quick user_message frame
// (<= maxInnerBytes) or must be staged across multiple sequential turns on the same
// thread_id so SNCS never rejects it with FrameTooLarge.
func PlanTurnFrames(req TurnRequest, surface string, maxInnerBytes int) ([]stagedTurn, int, error) {
	if maxInnerBytes <= 0 {
		maxInnerBytes = MaxInnerUserMessageBytes
	}
	active := prompts.Current()
	// stagedByteLimit is the frame budget a request may fill across every
	// staging turn; overflowing it is the context-length failure clients see.
	stagedByteLimit := maxInnerBytes * MaxStagedTurns
	sizer := newFrameSizer(surface, req)
	customPrompt := promptLen(req.CustomPrompt)
	singleSize, err := sizer.size(req.ThinkingEffort, true, customPrompt, jsonEscapedLen(req.Text))
	if err != nil {
		return nil, 0, err
	}
	if singleSize <= maxInnerBytes {
		return []stagedTurn{{
			Text:           req.Text,
			CustomPrompt:   req.CustomPrompt,
			ThinkingEffort: req.ThinkingEffort,
			Attachments:    req.Attachments,
			IsStaging:      false,
			Kind:           "conversation",
		}}, singleSize, nil
	}
	if singleSize > stagedByteLimit {
		// Every part holds at most one frame of it: more parts than staging
		// allows, known without planning them.
		return nil, singleSize, contextOverflow(fmt.Sprintf("prompt is too large (%d bytes; exceeds maximum %d staged context parts)", singleSize, MaxStagedTurns), singleSize, stagedByteLimit)
	}

	// Prefer keeping full CustomPrompt intact in the final turn's custom_prompt slot
	// whenever it leaves at least MinFinalTextHeadroom bytes for the final user text.
	// This keeps all system/tool rules in Quick's system slot (immune to user-message
	// prompt-attack false positives) and preserves 100% tool-calling accuracy.
	// A header's length depends on its label and the digits of its numbers, so
	// "99 of 99" is as long as any real part (there are at most MaxStagedTurns).
	finalPrefixSample := prompts.FinalPartHeader(99, 99)
	refPrefixSample := prompts.StagedPartHeader(99, 99, prompts.PartLabel("reference"))
	convPrefixSample := prompts.StagedPartHeader(99, 99, prompts.PartLabel("conversation"))
	attPrefixSample := prompts.StagedPartHeader(99, 99, prompts.PartLabel("attachments"))
	// headroomText is the final part's text at its smallest.
	headroomText := jsonEscapedLen(finalPrefixSample + strings.Repeat("a", MinFinalTextHeadroom))

	// When staging across multiple turns, place Attachments on the first staging turn
	// (which uses the tiny staging directive) instead of the final turn. Quick retains
	// Turn 0 attachments across the thread, so images never steal bytes from the final turn's
	// custom_prompt budget.
	stageAttachmentsOnFirst := len(req.Attachments) > 0
	if stageAttachmentsOnFirst {
		attOverhead, aerr := sizer.size("low", true, promptLen(active.StagingDirective), jsonEscapedLen(attPrefixSample+prompts.AttachmentsPartBody))
		if aerr != nil {
			return nil, singleSize, aerr
		}
		if attOverhead > maxInnerBytes {
			return nil, singleSize, contextOverflow(fmt.Sprintf("request attachments exceed Amazon Quick's %d-byte frame limit (%d bytes)", maxInnerBytes, attOverhead), attOverhead, maxInnerBytes)
		}
	}
	keepCustomPromptInline := false
	finalCP := strings.TrimSpace(req.CompactCustomPrompt)
	if finalCP == "" {
		finalCP = active.StagingFallback
	}
	stageBody := ""
	if req.CustomPrompt == "" {
		keepCustomPromptInline = true
		finalCP = ""
	} else {
		probeSize, perr := sizer.size(req.ThinkingEffort, false, customPrompt, headroomText)
		if perr == nil && probeSize <= maxInnerBytes {
			keepCustomPromptInline = true
			finalCP = req.CustomPrompt
		} else {
			// Hybrid fill: never leave the final turn's ~62 KB guardrail-exempt custom_prompt slot empty.
			// 1) If tool definitions alone fit in custom_prompt, keep 100% of tools inline (avoiding
			//    Bedrock's user-message prompt-attack false positives on JSON tool schemas) and pack the
			//    largest fitting tail of the leading system prompt right beside them.
			// 2) Otherwise pack CompactCustomPrompt + the largest fitting tail of StageableCustomBody
			//    into finalCP (keeping closing presets/CoT/rules in custom_prompt) and stage only the prefix.
			baseCP := finalCP
			candidateBody := strings.TrimSpace(req.StageableCustomBody)
			if candidateBody == "" {
				candidateBody = req.CustomPrompt
			}
			if toolCP := strings.TrimSpace(req.ToolInlineCustomPrompt); toolCP != "" {
				if tsz, terr := sizer.size(req.ThinkingEffort, false, promptLen(toolCP), headroomText); terr == nil && tsz <= maxInnerBytes {
					baseCP = toolCP
					candidateBody = strings.TrimSpace(req.StageableSystemBody)
				}
			}
			stageBody, finalCP = splitSuffixForInlineCP(sizer, baseCP, candidateBody, req.ThinkingEffort, headroomText, maxInnerBytes)
		}
	}

	// Ensure finalCustomPrompt itself isn't oversized.
	finalHead := jsonEscapedLen(finalPrefixSample)
	finalOverhead, err := sizer.size(req.ThinkingEffort, false, promptLen(finalCP), finalHead)
	if err != nil {
		return nil, singleSize, err
	}
	if finalOverhead+MinFinalTextHeadroom > maxInnerBytes {
		keepCustomPromptInline = false
		finalCP = active.StagingFallback
		stageBody = strings.TrimSpace(req.StageableCustomBody)
		if stageBody == "" {
			stageBody = req.CustomPrompt
		}
		finalOverhead, err = sizer.size(req.ThinkingEffort, false, promptLen(finalCP), finalHead)
		if err != nil {
			return nil, singleSize, err
		}
		if finalOverhead+MinFinalTextHeadroom > maxInnerBytes {
			return nil, singleSize, contextOverflow(fmt.Sprintf("request metadata exceed Amazon Quick's %d-byte frame limit (%d bytes)", maxInnerBytes, finalOverhead), finalOverhead, maxInnerBytes)
		}
	}

	finalPrompt := promptLen(finalCP)

	type rawPart struct {
		kind string // "attachments", "reference", or "conversation"
		body string
	}
	var parts []rawPart

	attsForNextPart := func() []Attachment {
		if stageAttachmentsOnFirst && len(parts) == 0 {
			return req.Attachments
		}
		return nil
	}

	// Helper to slice a string into JSON-size-verified chunks for staging frames.
	sliceForFrame := func(src, kind, cp, effort, prefixTpl string, limit int) error {
		prompt, head := promptLen(cp), jsonEscapedLen(prefixTpl)
		rem := src
		for len(rem) > 0 {
			curAtts := attsForNextPart()
			fit := func(n int) bool {
				sz, merr := sizer.size(effort, len(curAtts) > 0, prompt, head+jsonEscapedLen(rem[:n]))
				return merr == nil && sz <= limit
			}
			if fit(len(rem)) {
				parts = append(parts, rawPart{kind: kind, body: rem})
				break
			}
			lo, hi, best := 1, len(rem), 0
			for lo <= hi {
				mid := lo + (hi-lo)/2
				cut := alignUTF8Floor(rem, mid)
				if cut == 0 {
					lo = mid + 1
					continue
				}
				if fit(cut) {
					best = cut
					lo = mid + 1
				} else {
					hi = mid - 1
				}
			}
			if best == 0 {
				if len(curAtts) > 0 {
					// Attachments nearly filled Turn 0 on their own; give them a dedicated first part.
					parts = append(parts, rawPart{kind: "attachments", body: prompts.AttachmentsPartBody})
					if len(parts) >= MaxStagedTurns {
						return contextOverflow(fmt.Sprintf("prompt is too large (%d bytes; exceeds maximum %d staged context parts)", singleSize, MaxStagedTurns), singleSize, stagedByteLimit)
					}
					continue
				}
				return contextOverflow("unable to fit prompt chunk within Amazon Quick frame size limit", singleSize, stagedByteLimit)
			}
			cut := preferNewlineCut(rem, best)
			if cut <= 0 {
				return contextOverflow("unable to advance prompt chunk split within frame size limit", singleSize, stagedByteLimit)
			}
			parts = append(parts, rawPart{kind: kind, body: rem[:cut]})
			rem = rem[cut:]
			if len(parts) >= MaxStagedTurns {
				return contextOverflow(fmt.Sprintf("prompt is too large (%d bytes; exceeds maximum %d staged context parts)", singleSize, MaxStagedTurns), singleSize, stagedByteLimit)
			}
		}
		return nil
	}

	// Stage only the overflow prefix when full CustomPrompt exceeds final-turn capacity.
	if !keepCustomPromptInline && stageBody != "" {
		if cerr := sliceForFrame(stageBody, "reference", active.StagingDirective, "low", refPrefixSample, maxInnerBytes); cerr != nil {
			return nil, singleSize, cerr
		}
	}

	// Slice Text so every staging turn and the final turn (with finalCP) fit strictly <= maxInnerBytes.
	if req.Text == "" {
		if stageAttachmentsOnFirst && len(parts) == 0 {
			parts = append(parts, rawPart{kind: "attachments", body: prompts.AttachmentsPartBody})
		}
		parts = append(parts, rawPart{kind: "conversation", body: prompts.Continue})
	} else if sz, merr := sizer.size(req.ThinkingEffort, false, finalPrompt, finalHead+jsonEscapedLen(req.Text)); merr == nil && sz <= maxInnerBytes {
		// If singleSize exceeded maxInnerBytes only because of attachments (while Text+finalCP fits alone),
		// put attachments on a dedicated Part 1 so the final turn stays strictly <= maxInnerBytes.
		if stageAttachmentsOnFirst && len(parts) == 0 {
			parts = append(parts, rawPart{kind: "attachments", body: prompts.AttachmentsPartBody})
		}
		parts = append(parts, rawPart{kind: "conversation", body: req.Text})
	} else {
		stagingPrompt, convHead := promptLen(active.StagingDirective), jsonEscapedLen(convPrefixSample)
		rem := req.Text
		for len(rem) > 0 {
			if len(parts) > 0 || !stageAttachmentsOnFirst {
				if sz, merr := sizer.size(req.ThinkingEffort, false, finalPrompt, finalHead+jsonEscapedLen(rem)); merr == nil && sz <= maxInnerBytes {
					parts = append(parts, rawPart{kind: "conversation", body: rem})
					break
				}
			}
			curAtts := attsForNextPart()
			fit := func(n int) bool {
				sz, merr := sizer.size("low", len(curAtts) > 0, stagingPrompt, convHead+jsonEscapedLen(rem[:n]))
				return merr == nil && sz <= maxInnerBytes
			}
			lo, hi, best := 1, len(rem), 0
			for lo <= hi {
				mid := lo + (hi-lo)/2
				cut := alignUTF8Floor(rem, mid)
				if cut == 0 {
					lo = mid + 1
					continue
				}
				if fit(cut) {
					best = cut
					lo = mid + 1
				} else {
					hi = mid - 1
				}
			}
			if best == 0 {
				if len(curAtts) > 0 {
					parts = append(parts, rawPart{kind: "attachments", body: prompts.AttachmentsPartBody})
					if len(parts) >= MaxStagedTurns {
						return nil, singleSize, contextOverflow(fmt.Sprintf("prompt is too large (%d bytes; exceeds maximum %d staged context parts)", singleSize, MaxStagedTurns), singleSize, stagedByteLimit)
					}
					continue
				}
				return nil, singleSize, contextOverflow("unable to fit conversation chunk within Amazon Quick frame size limit", singleSize, stagedByteLimit)
			}
			var cut int
			if best == len(rem) {
				// All of rem fits inside a staging turn, so cut right before the largest suffix
				// that fits in the final turn -> completes in exactly 1 more turn!
				tailLo, tailHi, bestStart := 1, len(rem), len(rem)
				for tailLo <= tailHi {
					mid := tailLo + (tailHi-tailLo)/2
					start := alignUTF8Ceil(rem, len(rem)-mid)
					if start >= len(rem) {
						tailHi = mid - 1
						continue
					}
					sz, merr := sizer.size(req.ThinkingEffort, false, finalPrompt, finalHead+jsonEscapedLen(rem[start:]))
					if merr == nil && sz <= maxInnerBytes {
						bestStart = start
						tailLo = mid + 1
					} else {
						tailHi = mid - 1
					}
				}
				if bestStart >= len(rem) {
					// Even a tiny suffix won't fit with finalCP (edge case); split halfway as fallback.
					bestStart = alignUTF8Floor(rem, len(rem)/2)
				} else {
					// Prefer breaking right after a newline inside the fitting suffix so the tail still fits!
					if nl := strings.IndexByte(rem[bestStart:], '\n'); nl >= 0 && bestStart+nl+1 < len(rem) && nl <= 512 {
						bestStart = bestStart + nl + 1
					}
				}
				cut = bestStart
			} else {
				cut = preferNewlineCut(rem, best)
			}
			if cut <= 0 {
				return nil, singleSize, contextOverflow("unable to advance staged conversation split within frame size limit", singleSize, stagedByteLimit)
			}
			parts = append(parts, rawPart{kind: "conversation", body: rem[:cut]})
			rem = rem[cut:]
			if len(parts) >= MaxStagedTurns {
				return nil, singleSize, contextOverflow(fmt.Sprintf("prompt is too large (%d bytes; exceeds maximum %d staged context parts)", singleSize, MaxStagedTurns), singleSize, stagedByteLimit)
			}
		}
	}

	if len(parts) > MaxStagedTurns {
		return nil, singleSize, contextOverflow(fmt.Sprintf("prompt is too large (%d bytes; requires %d staged parts, limit is %d)", singleSize, len(parts), MaxStagedTurns), singleSize, stagedByteLimit)
	}

	total := len(parts)
	turns := make([]stagedTurn, 0, total)
	for i, p := range parts {
		partNum := i + 1
		isFinal := i == total-1
		var turnAtts []Attachment
		if i == 0 && stageAttachmentsOnFirst {
			turnAtts = req.Attachments
		}
		if !isFinal {
			txt := prompts.StagedPartHeader(partNum, total, prompts.PartLabel(p.kind)) + p.body
			turns = append(turns, stagedTurn{
				Text:           txt,
				CustomPrompt:   active.StagingDirective,
				ThinkingEffort: "low",
				Attachments:    turnAtts,
				IsStaging:      true,
				Kind:           p.kind,
			})
		} else {
			txt := prompts.FinalPartHeader(partNum, total) + p.body
			turns = append(turns, stagedTurn{
				Text:           txt,
				CustomPrompt:   finalCP,
				ThinkingEffort: req.ThinkingEffort,
				Attachments:    turnAtts,
				IsStaging:      false,
				Kind:           p.kind,
			})
		}
	}
	return turns, singleSize, nil
}

// stagesText reports a plan that stages part of the user's text.
func stagesText(turns []stagedTurn) bool {
	for _, turn := range turns {
		if turn.IsStaging && turn.Kind == "conversation" {
			return true
		}
	}
	return false
}

// splitTurnText divides the new user message of a fresh session that
// PlanTurnFrames would stage into the leading parts imported as history
// before the turn and the tail the turn sends, the largest that leaves the
// plan staging none of the text. Staged, every part is a model call reading
// all parts before it (a 900 KB message billed 2.6M prompt tokens over 15
// parts), and the content filter may stop any of them; imported, the parts
// cost nothing until the reply reads them once (production, 2026-12-17).
// A message the plan does not stage is not split: parts is nil.
func splitTurnText(req TurnRequest, surface string, maxInnerBytes int) (parts []string, tail string, err error) {
	if maxInnerBytes <= 0 {
		maxInnerBytes = MaxInnerUserMessageBytes
	}
	text := req.Text
	var overflow *ContextOverflowError
	if jsonEscapedLen(text) <= maxInnerBytes {
		turns, _, err := PlanTurnFrames(req, surface, maxInnerBytes)
		if err != nil && !errors.As(err, &overflow) {
			return nil, "", err
		}
		if err == nil && !stagesText(turns) {
			return nil, text, nil
		}
	}
	// The tail is sent under the final part's header; "99 of 99" is as long
	// as any real one.
	header := prompts.FinalPartHeader(99, 99)
	fits := func(start int) (bool, error) {
		probe := req
		probe.Text = header + text[start:]
		turns, _, err := PlanTurnFrames(probe, surface, maxInnerBytes)
		if errors.As(err, &overflow) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return !stagesText(turns), nil
	}
	start := len(text)
	lo, hi := 1, min(len(text), maxInnerBytes)
	for lo <= hi {
		mid := lo + (hi-lo)/2
		cut := alignUTF8Ceil(text, len(text)-mid)
		ok, err := fits(cut)
		if err != nil {
			return nil, "", err
		}
		if ok {
			start = cut
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	// A tail that starts on a line of its own reads as one.
	if nl := strings.IndexByte(text[start:], '\n'); nl >= 0 && nl <= 512 && start+nl+1 < len(text) {
		start += nl + 1
	}
	head := text[:start]
	for len(head) > HistoryPartBytes {
		cut := preferNewlineCut(head, alignUTF8Floor(head, HistoryPartBytes))
		parts = append(parts, head[:cut])
		head = head[cut:]
	}
	if head != "" {
		parts = append(parts, head)
	}
	return parts, text[start:], nil
}

// splitSuffixForInlineCP packs the largest UTF-8/newline-aligned suffix of body into
// baseCP + "\n\n" + suffix so the combined final turn (with a text of escaped length
// text and nil attachments) stays strictly <= maxInnerBytes.
// It returns (remainingPrefixToStage, combinedFinalCP).
func splitSuffixForInlineCP(sizer *frameSizer, baseCP, body, thinkingEffort string, text, maxInnerBytes int) (string, string) {
	body = strings.TrimSpace(body)
	if body == "" {
		return "", baseCP
	}
	joinCP := func(suf string) string {
		if baseCP == "" {
			return suf
		}
		return baseCP + "\n\n" + suf
	}
	// Only the suffix changes from one try to the next.
	head := 0
	if baseCP != "" {
		head = jsonEscapedLen(baseCP + "\n\n")
	}
	fits := func(start int) bool {
		sz, err := sizer.size(thinkingEffort, false, head+jsonEscapedLen(body[start:]), text)
		return err == nil && sz <= maxInnerBytes
	}
	if fits(0) {
		return "", joinCP(body)
	}
	lo, hi, bestStart := 1, len(body), len(body)
	for lo <= hi {
		mid := lo + (hi-lo)/2
		start := alignUTF8Ceil(body, len(body)-mid)
		if start >= len(body) {
			hi = mid - 1
			continue
		}
		if fits(start) {
			bestStart = start
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if bestStart >= len(body) {
		return body, baseCP
	}
	if nl := strings.IndexByte(body[bestStart:], '\n'); nl >= 0 && bestStart+nl+1 < len(body) && nl <= 1024 {
		bestStart = bestStart + nl + 1
	}
	prefix := strings.TrimSpace(body[:bestStart])
	suffix := strings.TrimSpace(body[bestStart:])
	if suffix == "" {
		return body, baseCP
	}
	return prefix, joinCP(suffix)
}
func alignUTF8Ceil(s string, idx int) int {
	if idx <= 0 {
		return 0
	}
	if idx >= len(s) {
		return len(s)
	}
	for idx < len(s) && !utf8.RuneStart(s[idx]) {
		idx++
	}
	return idx
}

func alignUTF8Floor(s string, idx int) int {
	if idx >= len(s) {
		return len(s)
	}
	for idx > 0 && !utf8.RuneStart(s[idx]) {
		idx--
	}
	return idx
}

func preferNewlineCut(s string, maxCut int) int {
	if maxCut <= 0 || maxCut >= len(s) {
		return maxCut
	}
	window := maxCut / 6
	if window > 4096 {
		window = 4096
	}
	minCut := maxCut - window
	if minCut < 1 {
		minCut = 1
	}
	if nl := strings.LastIndexByte(s[minCut:maxCut], '\n'); nl >= 0 {
		return minCut + nl + 1
	}
	return maxCut
}

// ---------------------------------------------------------------------------
// Upstream Quick error frame normalization (handles both nested payload & top-level SNCS frames)
// ---------------------------------------------------------------------------

func strField(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		v, ok := m[k]
		if !ok || v == nil {
			continue
		}
		switch s := v.(type) {
		case string:
			if strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		case map[string]any:
			if inner := strField(s, "message", "error", "detail", "reason"); inner != "" {
				return inner
			}
		}
	}
	return ""
}

func boolField(m map[string]any, key string) (val bool, present bool) {
	if m == nil {
		return false, false
	}
	if v, ok := m[key]; ok {
		if b, ok := v.(bool); ok {
			return b, true
		}
	}
	return false, false
}

func intField(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	return toInt(m[key])
}

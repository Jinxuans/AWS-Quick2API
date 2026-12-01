package server

import (
	"strings"

	"quick2api/internal/chat"
	"quick2api/internal/prompts"
	"quick2api/internal/quick"
)

// noPrediction is the reply omp's composer-prediction prompt allows when there
// is no confident guess; omp then shows no prediction.
const noPrediction = "NO_PREDICTION"

// localReplyUsage is the usage shown to the client for a reply answered here.
// No model ran, but it must not be zero: a gateway in front of this one
// (new-api and similar) that receives no or zero usage counts the whole
// request with its own tokenizer instead, billing a long conversation's full
// history for a reply that cost nothing. One input token keeps that from
// happening; the output is the reply's estimated size, at least one token
// (an empty reply is how "no suggestion" is answered). It goes to the client
// only: the request log keeps Quick's own report, and nothing here was one.
func localReplyUsage(reply string) *quick.TurnUsage {
	out := max(1, estimateOutputTokens(len(reply)))
	return &quick.TurnUsage{InputTokens: 1, OutputTokens: out, TotalTokens: 1 + out}
}

// composerPrediction reports omp's composer-prediction side-channel turn: the
// conversation so far plus a user message asking the model to guess the
// user's next message. Sent upstream, it runs on the conversation's pooled
// Quick session and advances it, so the user's real next turn no longer
// matches the session and re-imports the whole history (minutes for a long
// conversation, a new session's prompt-cache write against the quota). omp
// also gives up on it after about 15 seconds, which closes the session.
func composerPrediction(request chat.Request) bool {
	body, ok := lastUserText(request)
	return ok && strings.HasPrefix(body, prompts.ReminderOpen) &&
		strings.Contains(body, "Ephemeral side-channel turn") &&
		strings.Contains(body, "<composer-prediction>")
}

// localSideReply is the reply to a side-channel request answered without
// Quick, with a short name for the request log. The reply may be empty.
func localSideReply(request chat.Request) (reply, note string, ok bool) {
	switch {
	case composerPrediction(request):
		return noPrediction, "composer prediction", true
	case suggestionMode(request):
		return "", "suggestion mode", true
	}
	return "", "", false
}

// suggestionMode reports Claude Code's prompt-suggestion request: it is sent
// after a reply with the conversation's own system prompt and tools plus a
// last user message opening "[SUGGESTION MODE: ...]" that asks the model to
// guess what the user types next, or to say nothing. Sent upstream it runs on
// the conversation's pooled session like composerPrediction, and a model that
// stays silent, as the prompt allows, ends in an empty-reply failure that
// closes the session. It is answered here with no text, which the client reads
// as "no suggestion".
func suggestionMode(request chat.Request) bool {
	body, ok := lastUserText(request)
	if !ok {
		return false
	}
	rest, _ := stripReminders(body)
	return len(rest) >= len(suggestionModePrefix) && strings.EqualFold(rest[:len(suggestionModePrefix)], suggestionModePrefix)
}

const suggestionModePrefix = "[SUGGESTION MODE:"

// awaySummaryPrompt opens Claude Code's away summary, its recap for a user
// returning after a break.
const awaySummaryPrompt = "The user stepped away and is coming back. Recap in under 40 words"

// sessionRecap reports a client's recap request: the conversation so far plus
// a user message asking for a short summary of it (omp's <recap> side-channel
// turn, Claude Code's away summary). Quick's native recap answers it without
// touching the conversation's session.
func sessionRecap(request chat.Request) bool {
	body, ok := lastUserText(request)
	if !ok {
		return false
	}
	rest, reminders := stripReminders(body)
	if strings.HasPrefix(rest, "<recap>") {
		return strings.Contains(reminders, "Ephemeral side-channel turn")
	}
	return strings.HasPrefix(rest, awaySummaryPrompt)
}

// lastUserText is the trimmed text of the last message when it is a user
// message.
func lastUserText(request chat.Request) (string, bool) {
	if len(request.Messages) == 0 {
		return "", false
	}
	last := request.Messages[len(request.Messages)-1]
	if last.Role != "user" {
		return "", false
	}
	var text strings.Builder
	for _, block := range last.Blocks {
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	return strings.TrimSpace(text.String()), true
}

// stripReminders splits the <system-reminder> blocks that open body, which
// clients prepend to a user message, from the text after them.
func stripReminders(body string) (rest, reminders string) {
	const open, closing = prompts.ReminderOpen, prompts.ReminderClose
	var stripped strings.Builder
	for strings.HasPrefix(body, open) {
		end := strings.Index(body, closing)
		if end < 0 {
			break
		}
		stripped.WriteString(body[:end+len(closing)])
		body = strings.TrimSpace(body[end+len(closing):])
	}
	return body, stripped.String()
}

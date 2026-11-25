package server

import (
	"strings"

	"quick2api/internal/chat"
)

// noPrediction is the reply omp's composer-prediction prompt allows when there
// is no confident guess; omp then shows no prediction.
const noPrediction = "NO_PREDICTION"

// composerPrediction reports omp's composer-prediction side-channel turn: the
// conversation so far plus a user message asking the model to guess the
// user's next message. Sent upstream, it runs on the conversation's pooled
// Quick session and advances it, so the user's real next turn no longer
// matches the session and re-imports the whole history (minutes for a long
// conversation, a new session's prompt-cache write against the quota). omp
// also gives up on it after about 15 seconds, which closes the session.
func composerPrediction(request chat.Request) bool {
	if len(request.Messages) == 0 {
		return false
	}
	last := request.Messages[len(request.Messages)-1]
	if last.Role != "user" {
		return false
	}
	var text strings.Builder
	for _, block := range last.Blocks {
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	body := strings.TrimSpace(text.String())
	return strings.HasPrefix(body, "<system-reminder>") &&
		strings.Contains(body, "Ephemeral side-channel turn") &&
		strings.Contains(body, "<composer-prediction>")
}

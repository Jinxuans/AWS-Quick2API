package server

import (
	"net/http"
	"strings"
	"testing"

	"quick2api/internal/config"
)

// The output a locally answered reply reports follows the reply's size, at
// least one token, and the input is one token: a gateway in front counts a
// response with no usage with its own tokenizer over the whole conversation.
func TestLocalReplyUsageFollowsTheReply(t *testing.T) {
	for _, c := range []struct {
		name  string
		reply string
		out   int
	}{
		{"no reply at all, the answer to \"no suggestion\"", "", 1},
		{"NO_PREDICTION", noPrediction, 4},
		{"one byte", "a", 1},
		{"four hundred bytes", strings.Repeat("a", 400), 100},
	} {
		u := localReplyUsage(c.reply)
		if u.InputTokens != 1 || u.OutputTokens != c.out || u.TotalTokens != 1+c.out || u.CacheReadTokens != 0 || u.CacheWriteTokens != 0 {
			t.Errorf("%s: %+v, want input 1 and output %d", c.name, u, c.out)
		}
	}
}

// What the client is shown for a prediction and for a suggestion request, and
// what the request log holds: the log keeps what Quick reported, and no model
// ran, so it records no usage, only the status and the note.
func TestLocalReplyUsageReachesTheClientButNotTheLog(t *testing.T) {
	_, srv, requestLog, _ := newContentServer(t, config.ContentOff)

	const history = `{"role":"user","content":"question"},{"role":"assistant","content":"Answer."}`
	const suggestion = `<system-reminder>\nreminder\n</system-reminder>\n[SUGGESTION MODE: Suggest what the user might naturally type next into Claude Code.]\nReply with ONLY the suggestion.`
	for _, tc := range []struct {
		name, turn string
		out        float64
	}{
		{"prediction", predictionTurn, 4},
		{"suggestion", suggestion, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"quick-opus-5.5","max_tokens":64,"messages":[` + history + `,{"role":"user","content":"` + tc.turn + `"}]}`
			response := postAPI(srv, "/v1/messages", body)
			if response.Code != http.StatusOK {
				t.Fatalf("request failed: %d %s", response.Code, response.Body.String())
			}
			usage := jsonField("usage")(t, response.Body.String())
			if usage["input_tokens"] != float64(1) || usage["output_tokens"] != tc.out {
				t.Fatalf("the client must see input 1 and output %v, got %v", tc.out, usage)
			}

			requestLog.Flush()
			_, detail, _ := getDetail(t, srv, response.Header().Get("X-Request-Id"))
			ends := eventsOfType(detail.Events, "turn_end")
			if len(ends) != 1 || ends[0]["status"] != "side_channel" || ends[0]["http"] != float64(200) {
				t.Fatalf("turn_end = %v", ends)
			}
			if ends[0]["usage"] != nil {
				t.Fatalf("the log must not record a usage no model reported, got %v", ends[0]["usage"])
			}
			if msg, _ := ends[0]["error"].(map[string]any)["msg"].(string); !strings.Contains(msg, "answered locally") {
				t.Fatalf("the log must say why there is no usage: %v", ends[0]["error"])
			}
		})
	}
}

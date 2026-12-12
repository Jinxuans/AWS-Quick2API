package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/websocket"

	"quick2api/internal/config"
	"quick2api/internal/quick"
)

// Every attempt in the request log names the cohort of its account, as does
// the account's admin view, so an experiment's effect can be split by cohort:
// a1, whose bucket is 60, is in the experiment cohort at the default 100 and
// in the control at experiment_percent 60.
func TestAttemptsAndAccountsNameTheirCohort(t *testing.T) {
	stub, srv, requestLog, _ := newContentServer(t, config.ContentOff)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "ok") }
	for percent, want := range map[int]string{100: quick.CohortExperiment, 60: quick.CohortControl} {
		srv.manager.SetExperimentPercent(percent)
		response := postAPI(srv, "/v1/chat/completions", chatBody("hi", ""))
		if response.Code != http.StatusOK {
			t.Fatalf("request: %d %s", response.Code, response.Body.String())
		}
		requestLog.Flush()
		_, detail, _ := getDetail(t, srv, response.Header().Get("X-Request-Id"))
		attempts := eventsOfType(detail.Events, "attempt")
		if len(attempts) != 1 || attempts[0]["cohort"] != want {
			t.Fatalf("experiment_percent %d: attempts %v, want one in cohort %q", percent, attempts, want)
		}

		req := httptest.NewRequest(http.MethodGet, "/admin/accounts/detail?id=a1", nil)
		req.Header.Set("Authorization", "Bearer sk-test-admin")
		recorder := httptest.NewRecorder()
		srv.ServeHTTP(recorder, req)
		var out struct {
			Account accountRow `json:"account"`
		}
		if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &out) != nil || out.Account.Cohort != want {
			t.Fatalf("experiment_percent %d: account detail %d %s, want cohort %q", percent, recorder.Code, recorder.Body.String(), want)
		}
	}
}

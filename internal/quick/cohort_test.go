package quick

import (
	"testing"
	"time"

	"quick2api/internal/chat"
)

// a1Bucket is accountBucket("a1"): int(sha256(b"a1").hexdigest(), 16) % 100.
const a1Bucket = 60

// cohortPercent is an experiment_percent that puts a1, the test account, in
// the experiment cohort or out of it.
func cohortPercent(experiment bool) int {
	if experiment {
		return a1Bucket + 1
	}
	return a1Bucket
}

// An account's bucket is sha256 of its id, read as a number, mod 100, as an
// operator computes it offline, and never changes; experiment_percent moves
// the accounts below it into the experiment cohort and only those.
func TestAccountBucketIsStable(t *testing.T) {
	for id, want := range map[string]int{"a1": a1Bucket, "a2": 15, "a3": 83, "p1": 46} {
		if got := accountBucket(id); got != want {
			t.Errorf("bucket of %q = %d, want %d", id, got, want)
		}
	}
	gateway := newMockGateway(t)
	manager := newTestManager(t, gateway.srv.URL)
	for percent, want := range map[int]string{0: CohortControl, a1Bucket: CohortControl, a1Bucket + 1: CohortExperiment, 100: CohortExperiment} {
		manager.SetExperimentPercent(percent)
		if got := manager.Cohort("a1"); got != want {
			t.Errorf("experiment_percent %d: a1 is in %q, want %q", percent, got, want)
		}
	}
}

// Every experiment applies to the conversations of an account in the
// experiment cohort, and to no conversation of an account in the control.
func TestExperimentsApplyOnlyToTheCohort(t *testing.T) {
	for _, experiment := range []bool{true, false} {
		name := map[bool]string{true: "exp", false: "ctl"}[experiment]
		t.Run("device_pool/"+name, func(t *testing.T) {
			manager := newTestManager(t, newMockGateway(t).srv.URL)
			manager.SetDevicePool(true)
			manager.SetExperimentPercent(cohortPercent(experiment))
			if leased := manager.leaseDevice("a1", "tools"); (leased != nil) != experiment {
				t.Fatalf("leased %v, want a pool device only in the cohort", leased)
			}
		})
		t.Run("staging_mode/"+name, func(t *testing.T) {
			route, parts, sent, _ := stagedTurnRun(t, true, cohortPercent(experiment), stagedRequest(userText("hi")))
			if imported := route.Staging == "import" && len(sent) == 1; imported != experiment || parts < 2 {
				t.Fatalf("route %+v, %d parts, %d user messages: the parts must be imported only in the cohort", route, parts, len(sent))
			}
		})
		t.Run("quick_system_prompt/"+name, func(t *testing.T) {
			gateway := newMockGateway(t)
			manager := newTestManager(t, gateway.srv.URL)
			manager.SetExperimentPercent(cohortPercent(experiment))
			gateway.onUserMessage = replyOK
			req := toolTurn([]chat.Message{userText("hi")}, nil)
			req.SystemPrompt = "Follow the application instructions supplied for this turn."
			runTextTurn(t, manager, gateway.srv.URL, req)
			gateway.mu.Lock()
			_, sent := gateway.userMessages[0]["system_prompt"]
			gateway.mu.Unlock()
			if sent != experiment {
				t.Fatalf("system_prompt sent = %v, want it only in the cohort", sent)
			}
		})
		t.Run("prompt_affinity/"+name, func(t *testing.T) {
			manager := newTestManager(t, newMockGateway(t).srv.URL)
			manager.SetPromptAffinity(time.Minute)
			manager.SetExperimentPercent(cohortPercent(experiment))
			manager.notePromptServed("quick-fast", "system", "a1")
			preferred := manager.PromptAccount("quick-fast", "system") == "a1"
			if spares := len(manager.affinityAccounts()) == 1; preferred != experiment || spares != experiment {
				t.Fatalf("a1 preferred %v, for spares %v: want it only in the cohort", preferred, spares)
			}
		})
	}
}

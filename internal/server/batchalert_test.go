package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/config"
	"quick2api/internal/quick"
)

// newBatchTestServer builds a server over the accounts in envelope (which
// may set "auth_state" and "runtime":{"imported_at":...} directly, the way
// an account file on disk holds them) with the alert webhook pointed at
// receiverURL, without starting the periodic pool/error-rate monitor: the
// tests drive alertAuthLost directly and only need the webhook delivery
// loop running.
func newBatchTestServer(t *testing.T, receiverURL, envelope string) *Server {
	t.Helper()
	dir := newAccountsDir(t, envelope)
	store, err := auth.NewStore(dir, 5*time.Minute, "")
	if err != nil {
		t.Fatal(err)
	}
	manager, err := quick.NewManager(store, "", false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Close)
	cfg := config.Default()
	cfg.APIKeys = []string{"sk-test"}
	cfg.AdminAPIKeys = []string{"sk-test-admin"}
	cfg.AccountsDir = dir
	cfg.AlertWebhookURL = receiverURL
	cfg.BatchSuspendAlertCount = 3
	cfg.BatchSuspendAlertWindowSec = 3600
	cfg.ImportBatchBucketSec = 300
	srv := New(cfg, store, manager)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go srv.alerts.Run(ctx)
	return srv
}

// drainNoEvent fails the test if event arrives on received within the next
// 200ms of silence; it discards every other alert it sees meanwhile.
func drainNoEvent(t *testing.T, received <-chan map[string]any, event string) {
	t.Helper()
	for {
		select {
		case body := <-received:
			if body["event"] == event {
				t.Fatalf("unexpected %s alert: %v", event, body)
			}
		case <-time.After(200 * time.Millisecond):
			return
		}
	}
}

func newReceiver(t *testing.T) (*httptest.Server, chan map[string]any) {
	t.Helper()
	received := make(chan map[string]any, 64)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		received <- body
	}))
	t.Cleanup(receiver.Close)
	return receiver, received
}

// Three distinct accounts of the same automatically recorded import batch
// newly turning suspended raise one aggregated account_auth_lost_batch
// alert, naming the batch's current suspended/total counts and a sample of
// suspended account IDs; fewer than the threshold raises nothing, and a
// further suspension inside the window does not repeat it.
func TestBatchSuspendAlertFiresOnceAtThreshold(t *testing.T) {
	receiver, received := newReceiver(t)

	tenant := "https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev"
	envelope := fmt.Sprintf(`{"accounts":[
		{"id":"b1","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000000200}},
		{"id":"b2","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000000260}},
		{"id":"b3","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000000299}},
		{"id":"b4","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"runtime":{"saved_at":1,"imported_at":1000000250}}
	]}`, tenant)
	srv := newBatchTestServer(t, receiver.URL, envelope)
	acct := func(id string) auth.Account {
		a, ok := srv.store.GetAccount(id)
		if !ok {
			t.Fatalf("no account %q", id)
		}
		return a
	}

	// Below the threshold (2 of 3): no aggregated alert yet.
	srv.alertAuthLost(acct("b1"), auth.AuthSuspended)
	srv.alertAuthLost(acct("b2"), auth.AuthSuspended)
	drainNoEvent(t, received, "account_auth_lost_batch")

	// The third suspension reaches the threshold: one aggregated alert,
	// counting the batch's 3 currently-suspended accounts out of its 4, and
	// naming the batch's time range and sample account IDs in the message
	// text (the only field a Feishu/Dingtalk/Wecom/Slack webhook sends).
	srv.alertAuthLost(acct("b3"), auth.AuthSuspended)
	batch := waitAlert(t, received, "account_auth_lost_batch")
	if batch["severity"] != "critical" {
		t.Fatalf("batch alert severity = %v", batch["severity"])
	}
	message, _ := batch["message"].(string)
	if !strings.Contains(message, "2001-09-09T01:50:00Z") || !strings.Contains(message, "2001-09-09T01:55:00Z") {
		t.Fatalf("batch alert message lacks the batch's UTC time range: %q", message)
	}
	if strings.Count(message, "UTC") > 0 {
		t.Fatalf("batch alert message redundantly says UTC next to an RFC3339 Z timestamp: %q", message)
	}
	for _, id := range []string{"b1", "b2", "b3"} {
		if !strings.Contains(message, id) {
			t.Errorf("batch alert message lacks sample account id %q: %q", id, message)
		}
	}
	if !strings.Contains(message, "3 of 4") {
		t.Fatalf("batch alert message lacks the suspended/total counts: %q", message)
	}
	details, _ := batch["details"].(map[string]any)
	if details == nil {
		t.Fatalf("batch alert has no details: %v", batch)
	}
	if fmt.Sprint(details["suspended"]) != "3" || fmt.Sprint(details["total"]) != "4" {
		t.Fatalf("batch alert details = %v, want suspended=3 total=4", details)
	}
	// JSON round-trips int64 through float64; compare numerically rather
	// than as a string so this does not depend on fmt's float formatting.
	bs, _ := details["batch_bucket_start"].(float64)
	be, _ := details["batch_bucket_end"].(float64)
	if int64(bs) != 1000000200 || int64(be) != 1000000500 {
		t.Fatalf("batch alert details bucket range = %v", details)
	}
	samples, _ := details["sample_account_ids"].([]any)
	if len(samples) != 3 {
		t.Fatalf("batch alert details sample_account_ids = %v, want 3 ids", details["sample_account_ids"])
	}

	// Another suspension report in the same batch, still inside the window,
	// must not repeat the aggregated alert.
	srv.alertAuthLost(acct("b3"), auth.AuthSuspended)
	drainNoEvent(t, received, "account_auth_lost_batch")
}

// A repeat notification of the same account (re-login, re-import, a
// flapping suspend/re-enable) folds into its one entry instead of counting
// as a second account, so two distinct accounts never reach a threshold of
// three no matter how many times one of them is renotified.
func TestBatchSuspendAlertDedupesRepeatNotificationsOfTheSameAccount(t *testing.T) {
	receiver, received := newReceiver(t)

	tenant := "https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev"
	envelope := fmt.Sprintf(`{"accounts":[
		{"id":"b1","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000000200}},
		{"id":"b2","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000000260}}
	]}`, tenant)
	srv := newBatchTestServer(t, receiver.URL, envelope)
	acct := func(id string) auth.Account {
		a, ok := srv.store.GetAccount(id)
		if !ok {
			t.Fatalf("no account %q", id)
		}
		return a
	}

	// b1 renotified 3 times (its suspend transition observed again after a
	// re-login or a flapping re-enable), b2 only once: still just 2 distinct
	// accounts, below the threshold of 3.
	srv.alertAuthLost(acct("b1"), auth.AuthSuspended)
	srv.alertAuthLost(acct("b1"), auth.AuthSuspended)
	srv.alertAuthLost(acct("b1"), auth.AuthSuspended)
	srv.alertAuthLost(acct("b2"), auth.AuthSuspended)
	drainNoEvent(t, received, "account_auth_lost_batch")
}

// AuthRevoked (a different auth_state than AuthSuspended) never contributes
// to the aggregated alert, however many accounts report it.
func TestBatchSuspendAlertIgnoresNonSuspendedAuthLoss(t *testing.T) {
	receiver, received := newReceiver(t)

	tenant := "https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev"
	envelope := fmt.Sprintf(`{"accounts":[
		{"id":"r1","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"revoked","runtime":{"saved_at":1,"imported_at":1000000200}},
		{"id":"r2","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"revoked","runtime":{"saved_at":1,"imported_at":1000000260}},
		{"id":"r3","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"revoked","runtime":{"saved_at":1,"imported_at":1000000299}}
	]}`, tenant)
	srv := newBatchTestServer(t, receiver.URL, envelope)
	acct := func(id string) auth.Account {
		a, ok := srv.store.GetAccount(id)
		if !ok {
			t.Fatalf("no account %q", id)
		}
		return a
	}

	srv.alertAuthLost(acct("r1"), auth.AuthRevoked)
	srv.alertAuthLost(acct("r2"), auth.AuthRevoked)
	srv.alertAuthLost(acct("r3"), auth.AuthRevoked)
	drainNoEvent(t, received, "account_auth_lost_batch")
}

// An account whose import time is unknown never joins a batch, so no number
// of its suspensions raises the aggregated alert.
func TestBatchSuspendAlertIgnoresUnknownImportTime(t *testing.T) {
	receiver, received := newReceiver(t)

	tenant := "https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev"
	envelope := fmt.Sprintf(`{"accounts":[
		{"id":"u1","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended"},
		{"id":"u2","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended"},
		{"id":"u3","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended"}
	]}`, tenant)
	srv := newBatchTestServer(t, receiver.URL, envelope)
	acct := func(id string) auth.Account {
		a, ok := srv.store.GetAccount(id)
		if !ok {
			t.Fatalf("no account %q", id)
		}
		return a
	}

	srv.alertAuthLost(acct("u1"), auth.AuthSuspended)
	srv.alertAuthLost(acct("u2"), auth.AuthSuspended)
	srv.alertAuthLost(acct("u3"), auth.AuthSuspended)
	drainNoEvent(t, received, "account_auth_lost_batch")
}

// Two different import batches, each with 2 suspended accounts (4 in
// total), never merge into one: neither individually reaches the threshold
// of 3, so neither raises the aggregated alert.
func TestBatchSuspendAlertNeverMergesAcrossBatches(t *testing.T) {
	receiver, received := newReceiver(t)

	tenant := "https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev"
	envelope := fmt.Sprintf(`{"accounts":[
		{"id":"x1","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000000200}},
		{"id":"x2","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000000260}},
		{"id":"y1","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000003200}},
		{"id":"y2","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000003260}}
	]}`, tenant)
	srv := newBatchTestServer(t, receiver.URL, envelope)
	acct := func(id string) auth.Account {
		a, ok := srv.store.GetAccount(id)
		if !ok {
			t.Fatalf("no account %q", id)
		}
		return a
	}

	srv.alertAuthLost(acct("x1"), auth.AuthSuspended)
	srv.alertAuthLost(acct("x2"), auth.AuthSuspended)
	srv.alertAuthLost(acct("y1"), auth.AuthSuspended)
	srv.alertAuthLost(acct("y2"), auth.AuthSuspended)
	drainNoEvent(t, received, "account_auth_lost_batch")
}

// Once a batch has raised the aggregated alert, a further suspend
// notification in it (even a repeat of an already-counted account — a
// re-login, a re-import, a flapping suspend/re-enable) after
// batch_suspend_alert_window_sec has passed since that alert raises an
// updated one; within the throttle window it does not repeat. The test
// backdates the batch's own lastAlertAt AND its tracked events directly
// instead of sleeping, so it is not timing-sensitive, and so the sweep
// that runs on the next call drops those stale events exactly as it would
// after a real two hours — proving the re-alert comes from the throttle
// window on lastAlertAt, not from a leftover event count that real time
// would never leave behind.
func TestBatchSuspendAlertRepeatsOnlyAfterThrottleWindow(t *testing.T) {
	receiver, received := newReceiver(t)

	tenant := "https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev"
	envelope := fmt.Sprintf(`{"accounts":[
		{"id":"b1","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000000200}},
		{"id":"b2","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000000260}},
		{"id":"b3","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000000299}}
	]}`, tenant)
	srv := newBatchTestServer(t, receiver.URL, envelope)
	acct := func(id string) auth.Account {
		a, ok := srv.store.GetAccount(id)
		if !ok {
			t.Fatalf("no account %q", id)
		}
		return a
	}

	srv.alertAuthLost(acct("b1"), auth.AuthSuspended)
	srv.alertAuthLost(acct("b2"), auth.AuthSuspended)
	srv.alertAuthLost(acct("b3"), auth.AuthSuspended)
	first := waitAlert(t, received, "account_auth_lost_batch")
	if d, _ := first["details"].(map[string]any); fmt.Sprint(d["suspended"]) != "3" || fmt.Sprint(d["total"]) != "3" {
		t.Fatalf("first batch alert details = %v, want suspended=3 total=3", d)
	}

	// Still inside the window: a repeat notification of an already-counted
	// account must not repeat the alert.
	srv.alertAuthLost(acct("b3"), auth.AuthSuspended)
	drainNoEvent(t, received, "account_auth_lost_batch")

	// Move the batch's lastAlertAt AND every tracked event back beyond the
	// throttle window, as real time advancing two hours would leave them
	// (the next sweep drops events that old), then report one more
	// suspend notification: it must still raise an updated alert from that
	// single fresh event, not from the three stale ones (which get swept
	// away before it is even counted).
	const bucketSec = 300
	bucketStart := auth.ImportBucket(1000000200, bucketSec)
	backdated := time.Now().Add(-2 * time.Hour)
	srv.batchMu.Lock()
	st := srv.batchSuspends[bucketStart]
	if st == nil {
		t.Fatal("no tracked batch state for the bucket")
	}
	st.lastAlertAt = backdated
	for id := range st.events {
		st.events[id] = backdated
	}
	srv.batchMu.Unlock()

	srv.alertAuthLost(acct("b3"), auth.AuthSuspended)
	second := waitAlert(t, received, "account_auth_lost_batch")
	details, _ := second["details"].(map[string]any)
	if fmt.Sprint(details["suspended"]) != "3" || fmt.Sprint(details["total"]) != "3" {
		t.Fatalf("repeat batch alert details = %v, want suspended=3 total=3", details)
	}

	// The backdated b1/b2 entries must have been swept away as stale,
	// leaving only the one fresh event (b3) from the call above: that is
	// what proves the re-alert came from the throttle window on
	// lastAlertAt rather than from a stale count that real time would
	// never actually leave in place.
	srv.batchMu.Lock()
	gotEvents := len(srv.batchSuspends[bucketStart].events)
	srv.batchMu.Unlock()
	if gotEvents != 1 {
		t.Fatalf("batch state after re-alert has %d tracked events, want 1 (stale ones swept)", gotEvents)
	}
}

// batch_suspend_alert_count = 0 turns the aggregated alert off entirely,
// leaving the existing per-account account_auth_lost alert untouched.
func TestBatchSuspendAlertCanBeDisabled(t *testing.T) {
	receiver, received := newReceiver(t)

	tenant := "https://cell.dp.appintegrations.us-east-1.prod.plato.ai.aws.dev"
	envelope := fmt.Sprintf(`{"accounts":[
		{"id":"b1","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000000200}},
		{"id":"b2","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000000260}},
		{"id":"b3","tenant_url":%[1]q,"access_token":"t","access_token_expiry":2000000000,"auth_state":"suspended","runtime":{"saved_at":1,"imported_at":1000000299}}
	]}`, tenant)
	srv := newBatchTestServer(t, receiver.URL, envelope)
	srv.cfg.Store(func() *config.Config { c := *srv.conf(); c.BatchSuspendAlertCount = 0; return &c }())
	acct := func(id string) auth.Account {
		a, ok := srv.store.GetAccount(id)
		if !ok {
			t.Fatalf("no account %q", id)
		}
		return a
	}

	srv.alertAuthLost(acct("b1"), auth.AuthSuspended)
	srv.alertAuthLost(acct("b2"), auth.AuthSuspended)
	waitAlert(t, received, "account_auth_lost") // the per-account alert still fires
	srv.alertAuthLost(acct("b3"), auth.AuthSuspended)
	drainNoEvent(t, received, "account_auth_lost_batch")
}

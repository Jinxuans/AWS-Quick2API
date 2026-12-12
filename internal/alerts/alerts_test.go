package alerts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The bot platforms are told apart by their webhook hosts; anything else,
// a relay of the owner's own included, gets the generic JSON.
func TestKindForFollowsTheWebhookHost(t *testing.T) {
	for url, want := range map[string]Kind{
		"https://open.feishu.cn/open-apis/bot/v2/hook/abc":         Feishu,
		"https://open.larksuite.com/open-apis/bot/v2/hook/abc":     Feishu,
		"https://oapi.dingtalk.com/robot/send?access_token=abc":    Dingtalk,
		"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc": Wecom,
		"https://HOOKS.slack.com/services/T0/B0/x":                 Slack,
		"https://alerts.example.com/hook":                          Generic,
		"https://open.feishu.cn.example.com/hook":                  Generic,
		"not a url\x7f": Generic,
	} {
		if got := KindFor(url); got != want {
			t.Errorf("KindFor(%q) = %q, want %q", url, got, want)
		}
	}
}

// Each format carries the alert in the shape its platform expects.
func TestNotifierFormats(t *testing.T) {
	cases := []struct {
		kind Kind
		want func(t *testing.T, body map[string]any)
	}{
		{Generic, func(t *testing.T, body map[string]any) {
			t.Helper()
			if body["event"] != "pool_low" || body["severity"] != "warning" || body["message"] != "2 accounts usable" || body["time"] == "" {
				t.Fatalf("generic body = %v", body)
			}
		}},
		{Feishu, func(t *testing.T, body map[string]any) {
			t.Helper()
			if body["msg_type"] != "text" {
				t.Fatalf("feishu body = %v", body)
			}
			content, _ := body["content"].(map[string]any)
			if text, _ := content["text"].(string); text == "" {
				t.Fatalf("feishu body = %v", body)
			}
		}},
		{Dingtalk, func(t *testing.T, body map[string]any) {
			t.Helper()
			if body["msgtype"] != "text" {
				t.Fatalf("dingtalk body = %v", body)
			}
			content, _ := body["text"].(map[string]any)
			if text, _ := content["content"].(string); text == "" {
				t.Fatalf("dingtalk body = %v", body)
			}
		}},
		{Wecom, func(t *testing.T, body map[string]any) {
			t.Helper()
			if body["msgtype"] != "text" {
				t.Fatalf("wecom body = %v", body)
			}
		}},
		{Slack, func(t *testing.T, body map[string]any) {
			t.Helper()
			if text, _ := body["text"].(string); text == "" {
				t.Fatalf("slack body = %v", body)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(string(tc.kind), func(t *testing.T) {
			received := make(chan map[string]any, 1)
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode: %v", err)
				}
				received <- body
				w.WriteHeader(http.StatusOK)
			}))
			defer receiver.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			n := New(Config{URL: receiver.URL, Kind: tc.kind})
			go n.Run(ctx)
			n.Notify("pool_low", "warning", "2 accounts usable", map[string]any{"usable": 2})
			select {
			case body := <-received:
				tc.want(t, body)
			case <-time.After(5 * time.Second):
				t.Fatal("no webhook arrived")
			}
		})
	}
}

// The same event inside the dedupe window is sent once.
func TestNotifierDedupesPerKey(t *testing.T) {
	received := make(chan struct{}, 4)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- struct{}{}
	}))
	defer receiver.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := New(Config{URL: receiver.URL, MinInterval: time.Hour})
	go n.Run(ctx)
	n.Notify("pool_low", "warning", "one", nil)
	n.Notify("pool_low", "warning", "two", nil)
	n.NotifyKeyed("account:a1", "account_auth_lost", "critical", "a1", nil)
	n.NotifyKeyed("account:a2", "account_auth_lost", "critical", "a2", nil)
	var count int
	for count < 3 {
		select {
		case <-received:
			count++
		case <-time.After(5 * time.Second):
			t.Fatalf("received %d alerts, want 3 (one pool_low, two keyed)", count)
		}
	}
	select {
	case <-received:
		t.Fatal("a deduped alert was sent")
	case <-time.After(200 * time.Millisecond):
	}
}

// A full queue drops alerts instead of blocking the caller.
func TestNotifierFullQueueDoesNotBlock(t *testing.T) {
	block := make(chan struct{})
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
	}))
	defer receiver.Close()
	defer close(block)
	n := New(Config{URL: receiver.URL})
	go n.Run(context.Background())
	done := make(chan struct{})
	go func() {
		for i := 0; i < queueSize*2; i++ {
			n.NotifyKeyed(string(rune('a'+i)), "error_rate", "warning", "x", nil)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Notify blocked on a full queue")
	}
}

// No URL means no notifier and no traffic.
func TestUnsetNotifierSendsNothing(t *testing.T) {
	var calls int
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }))
	defer receiver.Close()
	if n := New(Config{}); n != nil {
		t.Fatal("an empty URL must not create a notifier")
	}
	var n *Notifier
	n.Notify("pool_low", "warning", "x", nil)
	time.Sleep(100 * time.Millisecond)
	if calls != 0 {
		t.Fatalf("%d webhook calls without a URL", calls)
	}
}

// An event with its own cadence repeats after its interval even when
// the notifier's MinInterval is much longer, and not before.
func TestNotifyKeyedEveryUsesItsOwnInterval(t *testing.T) {
	received := make(chan string, 4)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		message, _ := body["message"].(string)
		received <- message
	}))
	defer receiver.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n := New(Config{URL: receiver.URL, MinInterval: 24 * time.Hour})
	go n.Run(ctx)

	n.NotifyKeyedEvery("pool_runway_low", "pool_runway_low", "warning", "first", nil, 6*time.Hour)
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("the first runway alert never arrived")
	}
	n.NotifyKeyedEvery("pool_runway_low", "pool_runway_low", "warning", "second", nil, 6*time.Hour)
	select {
	case msg := <-received:
		t.Fatalf("a repeat inside the six hours was sent: %s", msg)
	case <-time.After(300 * time.Millisecond):
	}
	// Age the dedupe entry past the event's own interval.
	n.mu.Lock()
	n.last["pool_runway_low"] = time.Now().Add(-7 * time.Hour)
	n.mu.Unlock()
	n.NotifyKeyedEvery("pool_runway_low", "pool_runway_low", "warning", "third", nil, 6*time.Hour)
	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("the runway alert did not fire again after six hours")
	}
}

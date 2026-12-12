// Package alerts delivers the owner's operational alerts to a webhook. It
// never runs on a request's critical path: Notify only puts an event on a
// bounded queue, and one goroutine sends them in order.
package alerts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Kind is the webhook's JSON shape.
type Kind string

const (
	Generic  Kind = "generic"
	Feishu   Kind = "feishu"
	Dingtalk Kind = "dingtalk"
	Wecom    Kind = "wecom"
	Slack    Kind = "slack"
)

// kindHosts are the hosts of the chat bots whose message shapes Kind names.
var kindHosts = map[string]Kind{
	"open.feishu.cn":      Feishu,
	"open.larksuite.com":  Feishu,
	"oapi.dingtalk.com":   Dingtalk,
	"qyapi.weixin.qq.com": Wecom,
	"hooks.slack.com":     Slack,
}

// KindFor is the message shape a webhook URL takes: the chat bot its host
// belongs to, else Generic.
func KindFor(webhook string) Kind {
	if u, err := url.Parse(webhook); err == nil {
		if kind, ok := kindHosts[strings.ToLower(u.Hostname())]; ok {
			return kind
		}
	}
	return Generic
}

// Config configures the notifier.
type Config struct {
	URL string
	// Kind is the message shape; "" takes KindFor(URL).
	Kind Kind
	// MinInterval suppresses a repeat of the same dedupe key; <= 0 sends
	// every event.
	MinInterval time.Duration
	// OnSent, when set, runs after a webhook delivery; the gateway counts
	// alerts_sent_total with it.
	OnSent func(event string)
}

// Event is one alert.
type Event struct {
	Event    string         `json:"event"`
	Severity string         `json:"severity"`
	Message  string         `json:"message"`
	Time     string         `json:"time"`
	Details  map[string]any `json:"details,omitempty"`
}

// queueSize bounds what an outage can pile up before new alerts are dropped.
const queueSize = 64

// Notifier queues alerts for one webhook. The zero value is not usable; use
// New. A nil *Notifier is safe and drops everything, which is how an unset
// alert_webhook_url behaves.
type Notifier struct {
	url         string
	kind        Kind
	minInterval time.Duration
	onSent      func(event string)
	client      *http.Client
	queue       chan Event

	mu   sync.Mutex
	last map[string]time.Time
}

// New returns a notifier for cfg.URL, or nil when the URL is empty.
func New(cfg Config) *Notifier {
	if cfg.URL == "" {
		return nil
	}
	kind := cfg.Kind
	if kind == "" {
		kind = KindFor(cfg.URL)
	}
	return &Notifier{
		url:         cfg.URL,
		kind:        kind,
		minInterval: cfg.MinInterval,
		onSent:      cfg.OnSent,
		client:      &http.Client{Timeout: 10 * time.Second},
		queue:       make(chan Event, queueSize),
		last:        make(map[string]time.Time),
	}
}

// Notify queues one alert. A repeat with the same event name inside the
// dedupe window, or an alert while the queue is full, is dropped. It never
// blocks and never fails a request.
func (n *Notifier) Notify(event, severity, message string, details map[string]any) {
	n.NotifyKeyed(event, event, severity, message, details)
}

// NotifyKeyed is Notify with its own dedupe key, for events that must fire
// once per subject (an account or an agent mode) rather than once globally.
func (n *Notifier) NotifyKeyed(key, event, severity, message string, details map[string]any) {
	if n == nil {
		return
	}
	n.notifyKeyed(key, event, severity, message, details, n.minInterval)
}

// NotifyKeyedEvery is NotifyKeyed with an explicit repeat interval, for an
// event whose own slow cadence must not depend on Config.MinInterval.
func (n *Notifier) NotifyKeyedEvery(key, event, severity, message string, details map[string]any, every time.Duration) {
	if n == nil {
		return
	}
	n.notifyKeyed(key, event, severity, message, details, every)
}

func (n *Notifier) notifyKeyed(key, event, severity, message string, details map[string]any, interval time.Duration) {
	now := time.Now()
	n.mu.Lock()
	if interval > 0 {
		if last, ok := n.last[key]; ok && now.Sub(last) < interval {
			n.mu.Unlock()
			return
		}
	}
	n.last[key] = now
	n.mu.Unlock()

	alert := Event{
		Event:    event,
		Severity: severity,
		Message:  message,
		Time:     now.UTC().Format(time.RFC3339),
		Details:  details,
	}
	select {
	case n.queue <- alert:
	default:
		log.Printf("[alerts] queue full; dropped %s: %s", event, message)
	}
}

// Run delivers queued alerts until ctx ends. One goroutine; a failed send is
// retried once, then logged.
func (n *Notifier) Run(ctx context.Context) {
	if n == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case alert := <-n.queue:
			if err := n.deliver(ctx, alert); err != nil {
				log.Printf("[alerts] %s: %v", alert.Event, err)
			} else if n.onSent != nil {
				n.onSent(alert.Event)
			}
		}
	}
}

// deliver sends one alert, retrying once.
func (n *Notifier) deliver(ctx context.Context, alert Event) error {
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(2 * time.Second):
			}
		}
		if err = n.post(ctx, alert); err == nil {
			return nil
		}
	}
	return err
}

func (n *Notifier) post(ctx context.Context, alert Event) error {
	body, err := n.encode(alert)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("webhook answered %d", resp.StatusCode)
	}
	return nil
}

// encode renders the alert in the webhook's shape.
func (n *Notifier) encode(alert Event) ([]byte, error) {
	text := fmt.Sprintf("[%s] %s: %s", alert.Severity, alert.Event, alert.Message)
	switch n.kind {
	case Feishu:
		return json.Marshal(map[string]any{"msg_type": "text", "content": map[string]any{"text": text}})
	case Dingtalk, Wecom:
		return json.Marshal(map[string]any{"msgtype": "text", "text": map[string]any{"content": text}})
	case Slack:
		return json.Marshal(map[string]any{"text": text})
	default:
		return json.Marshal(alert)
	}
}

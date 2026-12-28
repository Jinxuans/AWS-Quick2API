package quick

import (
	"encoding/json"
	"testing"
)

// The raw Quick codes that classifyErrorFrame only marks Retryable keep their
// own code: transient connection/session/tool-write codes and system-level
// codes alike, which the server separates in sameErrorExempt.
func TestClassifyErrorFrameRawRetryableCodes(t *testing.T) {
	for _, code := range []string{
		"timeout", "stream_interrupted", "buffered_stream_exhausted", "permissionwritefailure",
		"service_error", "service_overloaded", "internalserverexception", "serviceunavailableexception",
	} {
		raw, _ := json.Marshal(map[string]any{"type": "error", "code": code, "message": "failed"})
		failure, ignore := classifyErrorFrame(raw, nil)
		if ignore || failure == nil {
			t.Fatalf("%s: failure=%v ignore=%v", code, failure, ignore)
		}
		if !failure.Retryable || failure.Code != code {
			t.Fatalf("%s: code=%q retryable=%v, want code preserved and retryable", code, failure.Code, failure.Retryable)
		}
	}
	raw, _ := json.Marshal(map[string]any{"type": "error", "message": "unavailable", "status_code": 503})
	failure, ignore := classifyErrorFrame(raw, nil)
	if ignore || failure == nil || !failure.Retryable || failure.Code != "upstream_error" {
		t.Fatalf("status 503: failure=%+v ignore=%v, want retryable upstream_error", failure, ignore)
	}
}

// A turn_fatal error frame carries no code or retryable flag, only Quick's
// generic message. It is classified as a non-retryable upstream_error and
// keeps the turn_fatal flag so the server can tell the output ceiling apart.
func TestClassifyErrorFrameTurnFatal(t *testing.T) {
	payload := map[string]any{"error": "Something went wrong — please try again.", "turn_fatal": true}
	failure, ignore := classifyErrorFrame(nil, payload)
	if ignore || failure == nil || !failure.TurnFatal || failure.Code != "upstream_error" || failure.Retryable || failure.FailedFrame != "" {
		t.Fatalf("turn_fatal: failure=%+v ignore=%v", failure, ignore)
	}
	if event := errorEvent(failure); !event.TurnFatal || event.ErrorCode != "upstream_error" {
		t.Fatalf("errorEvent: %+v, want turn_fatal upstream_error", event)
	}
}

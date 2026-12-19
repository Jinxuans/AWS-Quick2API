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

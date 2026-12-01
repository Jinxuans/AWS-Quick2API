package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSanitizeRefreshBody(t *testing.T) {
	masked := sanitizeRefreshBody([]byte(`{"error":"invalid_grant","accessToken": "aoa_secret","refresh_token":"aor_secret","clientSecret" : "csec"}`))
	for _, leaked := range []string{"aoa_secret", "aor_secret", "csec"} {
		if strings.Contains(masked, leaked) {
			t.Errorf("body keeps %q: %s", leaked, masked)
		}
	}
	if !strings.Contains(masked, `"error":"invalid_grant"`) {
		t.Errorf("body lost the error code: %s", masked)
	}

	if got := sanitizeRefreshBody([]byte("line one\r\nline\ttwo\x00\n")); got != "line one  line two" {
		t.Errorf("control characters = %q, want them replaced by spaces and the ends trimmed", got)
	}

	long := sanitizeRefreshBody([]byte(strings.Repeat("é", maxRefreshBody)))
	if len(long) > maxRefreshBody+len("…") || !utf8.ValidString(long) || !strings.HasSuffix(long, "…") {
		t.Errorf("long body = %d bytes, valid %v; want it cut inside the bound on a character edge", len(long), utf8.ValidString(long))
	}
}

// A refusal keeps the service's answer for the log; a refresh that succeeds,
// or fails before an answer, carries none.
func TestRefreshErrorCarriesTheServiceAnswer(t *testing.T) {
	store, _ := newRefreshStore(t, func(w http.ResponseWriter, r *http.Request) {
		oidcRefusal(w, http.StatusBadRequest, `{"error":"invalid_grant","error_description":"Invalid refresh token provided","refreshToken":"aor_echoed"}`)
	})
	_, err := store.RefreshRejected(context.Background(), "acc-1", "aoa_old")
	var refusal *RefreshError
	if !errors.As(err, &refusal) {
		t.Fatalf("err = %v, want a *RefreshError", err)
	}
	if refusal.Status != http.StatusBadRequest || refusal.Code != "invalid_grant" {
		t.Errorf("refusal = %+v, want status 400 and code invalid_grant", refusal)
	}
	if !strings.Contains(refusal.Body, "Invalid refresh token provided") || strings.Contains(refusal.Body, "aor_echoed") {
		t.Errorf("body = %q, want the answer with the token masked", refusal.Body)
	}
}

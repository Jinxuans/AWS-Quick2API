package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serveWith(srv *Server, method, path string, setup func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if setup != nil {
		setup(req)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

func bearer(key string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+key) }
}

// Inference keys go to every API client, so they must not manage the gateway;
// admin keys are a separate set that does not open /v1 either.
func TestAdminAuthKeepsInferenceAndAdminKeysApart(t *testing.T) {
	srv := newTestServer(t)
	inference, admin := srv.conf().APIKeys[0], srv.conf().AdminAPIKeys[0]

	cases := []struct {
		name  string
		path  string
		setup func(*http.Request)
		want  int
	}{
		{"inference bearer on admin", "/admin/status", bearer(inference), http.StatusUnauthorized},
		{"inference x-api-key on admin", "/admin/status", func(r *http.Request) { r.Header.Set("x-api-key", inference) }, http.StatusUnauthorized},
		{"inference key on admin me", "/admin/auth/me", bearer(inference), http.StatusUnauthorized},
		{"admin bearer on admin", "/admin/status", bearer(admin), http.StatusOK},
		{"admin x-api-key on admin", "/admin/status", func(r *http.Request) { r.Header.Set("x-api-key", admin) }, http.StatusOK},
		{"admin key on admin me", "/admin/auth/me", bearer(admin), http.StatusOK},
		{"admin key on v1", "/v1/models", bearer(admin), http.StatusUnauthorized},
		{"inference key on v1", "/v1/models", bearer(inference), http.StatusOK},
	}
	for _, tc := range cases {
		if w := serveWith(srv, http.MethodGet, tc.path, tc.setup); w.Code != tc.want {
			t.Errorf("%s: got %d, want %d: %s", tc.name, w.Code, tc.want, w.Body.String())
		}
	}

	cookie := adminCookie(t, srv)
	if w := serveWith(srv, http.MethodGet, "/admin/status", func(r *http.Request) { r.AddCookie(cookie) }); w.Code != http.StatusOK {
		t.Fatalf("session cookie on /admin/status: %d %s", w.Code, w.Body.String())
	}

	// Without admin_api_keys only the console session manages the gateway.
	srv.conf().AdminAPIKeys = nil
	if w := serveWith(srv, http.MethodGet, "/admin/status", bearer(admin)); w.Code != http.StatusUnauthorized {
		t.Fatalf("a removed admin key must stop working: %d", w.Code)
	}
	if w := serveWith(srv, http.MethodGet, "/admin/status", bearer(inference)); w.Code != http.StatusUnauthorized {
		t.Fatalf("inference key with no admin keys configured: %d", w.Code)
	}
}

// Startup always installs an inference key; a Server built without one must
// fail closed instead of serving /v1 to anyone.
func TestV1RejectsEverythingWithoutAPIKeys(t *testing.T) {
	srv := newTestServer(t)
	srv.conf().APIKeys = nil
	for name, setup := range map[string]func(*http.Request){
		"no key":       nil,
		"empty bearer": func(r *http.Request) { r.Header.Set("Authorization", "Bearer ") },
		"any key":      bearer("sk-anything"),
		"admin key":    bearer(srv.conf().AdminAPIKeys[0]),
	} {
		w := serveWith(srv, http.MethodGet, "/v1/models", setup)
		if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "invalid_api_key") {
			t.Errorf("%s: /v1/models without configured keys must be 401, got %d %s", name, w.Code, w.Body.String())
		}
	}
}

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"quick2api/internal/config"
)

// keyCopySession signs an administrator in: copying a key is deliberately out
// of reach for an admin API key.
func keyCopySession(t *testing.T, srv *Server) *http.Cookie {
	t.Helper()
	const password = "KeyCopyPass!42"
	srv.adminAuth = newAdminAuthManager(config.AdminUsername, password)
	req := httptest.NewRequest(http.MethodPost, "/admin/auth/login", strings.NewReader(`{"username":"root","password":"`+password+`"}`))
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("admin login = %d %s", recorder.Code, recorder.Body.String())
	}
	cookies := recorder.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("session cookies = %v", cookies)
	}
	return cookies[0]
}

func postKeyCopy(srv *Server, method string, cookie *http.Cookie, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/admin/keys/copy", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(adminCSRFHeader, adminCSRFValue)
	req.Header.Set("Origin", "http://example.com")
	req.AddCookie(cookie)
	recorder := httptest.NewRecorder()
	srv.ServeHTTP(recorder, req)
	return recorder
}

// A signed-in administrator gets the full key for the id the list shows, and
// the answer is not cacheable.
func TestKeyCopyReturnsFullKey(t *testing.T) {
	srv := newTestServer(t)
	cookie := keyCopySession(t, srv)
	w := postKeyCopy(srv, http.MethodPost, cookie, `{"id":"`+keyID("sk-test-secret")+`"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("copy = %d %s", w.Code, w.Body.String())
	}
	var got struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Key != "sk-test-secret" {
		t.Fatalf("copy body = %s (%v)", w.Body.String(), err)
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
}

// Only a console session reads a key, only for a key that exists, and only by POST.
func TestKeyCopyErrors(t *testing.T) {
	srv := newTestServer(t)
	id := keyID("sk-test-secret")
	// An admin API key is refused: it is made to be pasted into scripts, not to read keys.
	if w := serve(t, srv, http.MethodPost, "/admin/keys/copy", "sk-test-admin", `{"id":"`+id+`"}`, nil); w.Code != http.StatusForbidden ||
		!strings.Contains(w.Body.String(), "admin_session_required") {
		t.Fatalf("admin key copy = %d %s", w.Code, w.Body.String())
	}
	if w := serve(t, srv, http.MethodPost, "/admin/keys/copy", "", `{"id":"`+id+`"}`, nil); w.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated copy = %d %s", w.Code, w.Body.String())
	}
	cookie := keyCopySession(t, srv)
	if w := postKeyCopy(srv, http.MethodPost, cookie, `{"id":"deadbeef"}`); w.Code != http.StatusNotFound {
		t.Fatalf("unknown id = %d %s", w.Code, w.Body.String())
	}
	if w := postKeyCopy(srv, http.MethodPost, cookie, `{"id":""}`); w.Code != http.StatusNotFound {
		t.Fatalf("empty id = %d %s", w.Code, w.Body.String())
	}
	if w := postKeyCopy(srv, http.MethodPut, cookie, ""); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT = %d %s", w.Code, w.Body.String())
	}
}

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quick2api/internal/prompts"
	"quick2api/internal/promptstore"
)

func promptItemsFrom(t *testing.T, w *httptest.ResponseRecorder) map[string]map[string]any {
	t.Helper()
	var resp struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response is not a prompts view: %v", err)
	}
	out := make(map[string]map[string]any, len(resp.Items))
	for _, item := range resp.Items {
		out[item["id"].(string)] = item
	}
	return out
}

// The console reads every injected prompt group and saves overrides of the
// editable ones; the save applies to the next turn and persists to the data
// directory's prompts.json.
func TestAdminPromptsListsAndSavesOverrides(t *testing.T) {
	t.Cleanup(func() { prompts.SetOverrides(nil) })
	srv := newEmptyPoolServer(t)
	path := filepath.Join(t.TempDir(), "prompts.json")
	if err := srv.EnablePromptStore(path); err != nil {
		t.Fatal(err)
	}

	w := serve(t, srv, http.MethodGet, "/admin/prompts", "sk-test-admin", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /admin/prompts = %d %s", w.Code, w.Body.String())
	}
	items := promptItemsFrom(t, w)
	if len(items) != 12 {
		t.Fatalf("GET returned %d prompt groups, want 12", len(items))
	}
	if _, ok := items["claude_identity"]; ok {
		t.Fatal("the removed identity override is still listed")
	}
	presentation := items[prompts.IDClientPresentation]
	if presentation["category"] != prompts.CategoryEditable || presentation["customized"] != false || presentation["has_default_update"] != false {
		t.Fatalf("default presentation item = %v", presentation)
	}
	if presentation["default"] != strings.TrimSpace(prompts.ClientPresentation) {
		t.Fatalf("default presentation text = %v", presentation["default"])
	}
	if items["tool_routing"]["category"] != prompts.CategoryProtocol || items["tool_routing"]["text"] == "" {
		t.Fatalf("protocol item = %v", items["tool_routing"])
	}

	// Saving an override applies at once and writes the file.
	body, _ := json.Marshal(map[string]any{
		"overrides": map[string]string{
			prompts.IDClientPresentation: "Console override presentation.",
			prompts.IDExtraNote:          "Keep replies short.",
		},
	})
	w = serve(t, srv, http.MethodPut, "/admin/prompts", "sk-test-admin", string(body), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT /admin/prompts = %d %s", w.Code, w.Body.String())
	}
	items = promptItemsFrom(t, w)
	if got := items[prompts.IDClientPresentation]; got["customized"] != true || !strings.Contains(got["text"].(string), "Console override presentation.") || got["has_default_update"] != false {
		t.Fatalf("saved presentation item = %v", got)
	}
	if got := prompts.Current().ClientPresentation; got != "\n\nConsole override presentation.\n" {
		t.Fatalf("active presentation = %q", got)
	}
	if got := prompts.Current().ExtraNote; got != "Keep replies short." {
		t.Fatalf("active extra note = %q", got)
	}
	if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), "Console override presentation.") {
		t.Fatalf("prompts.json = %v, %s", err, data)
	}

	// Invalid updates are refused without changing what runs.
	bad, _ := json.Marshal(map[string]any{"overrides": map[string]string{"tool_routing": "changed"}})
	if w := serve(t, srv, http.MethodPut, "/admin/prompts", "sk-test-admin", string(bad), nil); w.Code != http.StatusBadRequest {
		t.Fatalf("PUT protocol override = %d %s", w.Code, w.Body.String())
	}
	if got := prompts.Current().ClientPresentation; got != "\n\nConsole override presentation.\n" {
		t.Fatalf("refused update changed the prompt: %q", got)
	}

	// Resetting with the built-in default removes the override.
	reset, _ := json.Marshal(map[string]any{"overrides": map[string]string{prompts.IDClientPresentation: prompts.ClientPresentation}})
	w = serve(t, srv, http.MethodPut, "/admin/prompts", "sk-test-admin", string(reset), nil)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT reset = %d %s", w.Code, w.Body.String())
	}
	if got := prompts.Current().ClientPresentation; got != prompts.ClientPresentation {
		t.Fatalf("reset presentation = %q", got)
	}

	// A restart reads the saved override back.
	restarted, err := promptstore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := restarted.Snapshot()[prompts.IDExtraNote].Text; got != "Keep replies short." {
		t.Fatalf("reloaded extra note = %q", got)
	}
}

// Saving an override closes pooled sessions so the next turn does not
// continue one built under the old wording.
func TestAdminPromptsSaveInvalidatesPooledSessions(t *testing.T) {
	t.Cleanup(func() { prompts.SetOverrides(nil) })
	stub := newGatewayStub(t)
	stub.onUser = func(ws *websocket.Conn, payload map[string]any) { complete(ws, "pong") }
	srv := newAccountsServer(t, stub.srv.URL, "a1")
	// Serve one turn so the account holds a pooled conversation.
	if w := postAPI(srv, "/v1/chat/completions", `{"model":"quick-fast","messages":[{"role":"user","content":"hi"}]}`); w.Code != http.StatusOK {
		t.Fatalf("first turn = %d %s", w.Code, w.Body.String())
	}
	if got := srv.manager.ActiveConnections(); got != 1 {
		t.Fatalf("pooled connections = %d, want 1", got)
	}
	body, _ := json.Marshal(map[string]any{"overrides": map[string]string{prompts.IDExtraNote: "Be brief."}})
	if w := serve(t, srv, http.MethodPut, "/admin/prompts", "sk-test-admin", string(body), nil); w.Code != http.StatusOK {
		t.Fatalf("PUT /admin/prompts = %d %s", w.Code, w.Body.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for srv.manager.ActiveConnections() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("pooled conversation stayed open: %d connection(s)", srv.manager.ActiveConnections())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"quick2api/internal/apikeys"
	"quick2api/internal/models"
)

// anthropicModelList decodes GET /v1/models in Anthropic's shape.
type anthropicModelList struct {
	Data []struct {
		Type        string `json:"type"`
		ID          string `json:"id"`
		DisplayName string `json:"display_name"`
		CreatedAt   string `json:"created_at"`
	} `json:"data"`
	HasMore bool    `json:"has_more"`
	FirstID *string `json:"first_id"`
	LastID  *string `json:"last_id"`
}

// A request that names anthropic-version gets Anthropic's list object: models
// carry type, display_name and an RFC 3339 created_at, and the page names its
// first and last IDs. Without the header the OpenAI object is unchanged.
func TestModelListShapes(t *testing.T) {
	srv := newTestServer(t)
	anthropic := serve(t, srv, http.MethodGet, "/v1/models", "sk-test-secret", "", map[string]string{"anthropic-version": "2023-06-01"})
	if anthropic.Code != http.StatusOK {
		t.Fatalf("anthropic listing = %d %s", anthropic.Code, anthropic.Body.String())
	}
	var list anthropicModelList
	if err := json.Unmarshal(anthropic.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	wantCount := 3 + len(models.DefaultRoutes())
	if len(list.Data) != wantCount {
		t.Fatalf("anthropic listing has %d models, want %d: %s", len(list.Data), wantCount, anthropic.Body.String())
	}
	for _, m := range list.Data {
		if m.Type != "model" || m.ID == "" || m.DisplayName == "" {
			t.Fatalf("model entry = %+v, want type, id and display_name", m)
		}
		if _, err := time.Parse(time.RFC3339, m.CreatedAt); err != nil {
			t.Fatalf("created_at %q is not RFC 3339: %v", m.CreatedAt, err)
		}
	}
	if list.HasMore || list.FirstID == nil || list.LastID == nil ||
		*list.FirstID != list.Data[0].ID || *list.LastID != list.Data[len(list.Data)-1].ID {
		t.Fatalf("page = has_more %v first %v last %v", list.HasMore, list.FirstID, list.LastID)
	}
	if list.Data[0].DisplayName != "Quick Fast" {
		t.Fatalf("display_name = %q, want Quick Fast", list.Data[0].DisplayName)
	}

	openai := serve(t, srv, http.MethodGet, "/v1/models", "sk-test-secret", "", nil)
	var legacy struct {
		Object  string           `json:"object"`
		Data    []map[string]any `json:"data"`
		HasMore *bool            `json:"has_more"`
	}
	if err := json.Unmarshal(openai.Body.Bytes(), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Object != "list" || len(legacy.Data) != 3+len(models.DefaultRoutes()) || legacy.Data[0]["object"] != "model" || legacy.HasMore != nil {
		t.Fatalf("openai listing = %s", openai.Body.String())
	}
	if _, ok := legacy.Data[0]["display_name"]; ok {
		t.Fatalf("openai listing carries Anthropic fields: %s", openai.Body.String())
	}
}

// The key's model allowlist filters the Anthropic listing too, and a single
// model answers in the same shape; a missing one is Anthropic's not_found_error.
func TestModelGetAnthropicShape(t *testing.T) {
	srv := newTestServer(t)
	if err := srv.keys.SetPolicy("sk-test-secret", &apikeys.Policy{Models: []string{"quick-balanced"}}); err != nil {
		t.Fatal(err)
	}
	header := map[string]string{"anthropic-version": "2023-06-01"}
	w := serve(t, srv, http.MethodGet, "/v1/models", "sk-test-secret", "", header)
	var list anthropicModelList
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Data) != 1 || list.Data[0].ID != "quick-balanced" || *list.FirstID != "quick-balanced" || *list.LastID != "quick-balanced" {
		t.Fatalf("filtered listing = %s", w.Body.String())
	}

	one := serve(t, srv, http.MethodGet, "/v1/models/quick-balanced", "sk-test-secret", "", header)
	var model struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	if err := json.Unmarshal(one.Body.Bytes(), &model); err != nil || model.Type != "model" || model.ID != "quick-balanced" {
		t.Fatalf("single model = %d %s", one.Code, one.Body.String())
	}

	missing := serve(t, srv, http.MethodGet, "/v1/models/claude-nonexistent", "sk-test-secret", "", header)
	var failure struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(missing.Body.Bytes(), &failure); err != nil {
		t.Fatal(err)
	}
	if missing.Code != http.StatusNotFound || failure.Type != "error" || failure.Error.Type != "not_found_error" ||
		failure.Error.Message != "model: claude-nonexistent" {
		t.Fatalf("missing model = %d %s", missing.Code, missing.Body.String())
	}

	// A model the key may not call is hidden from it in both shapes.
	denied := serve(t, srv, http.MethodGet, "/v1/models/quick-smart", "sk-test-secret", "", header)
	if denied.Code != http.StatusNotFound || !strings.Contains(denied.Body.String(), "not_found_error") {
		t.Fatalf("disallowed model = %d %s", denied.Code, denied.Body.String())
	}
}

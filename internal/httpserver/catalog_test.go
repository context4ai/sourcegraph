package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/context4ai/sourcegraph/internal/config"
	"github.com/context4ai/sourcegraph/internal/sitesettings"
)

func TestCatalogAndTagListMatchTheArrayEndpoints(t *testing.T) {
	admin, alice := hexID("admin"), hexID("alice")
	s := newSiteWith(t, config.Defaults(), map[string]string{"admin": admin, "alice": alice}, admin)
	rev := s.settings.Snapshot().Access.Revision
	if _, err := s.settings.Update(context.Background(), sitesettings.AccessName, rev, []byte(`{"public_read":false,"allow_registration":true,"allow_user_repositories":true}`), "sso:admin"); err != nil {
		t.Fatal(err)
	}
	body := `{"name":"context4ai/private","policy":{"branches":["main"],"count":10},"code_provider":"github","public_read":false,"tags":["team-a"]}`
	if code, out := s.call(alice, "POST", "/sourcegraph/api/admin/v1/repos", body, "Idempotency-Key", "register-private"); code != 202 {
		t.Fatalf("register: %d %v", code, out)
	}
	get := func(path string) (int, []byte) {
		r := httptest.NewRequest("GET", path, nil)
		r.AddCookie(&http.Cookie{Name: "sourcegraph_session", Value: "cookie-" + alice})
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, r)
		return w.Code, w.Body.Bytes()
	}
	_, rows := get("/sourcegraph/v1/repos")
	code, raw := get("/sourcegraph/v1/repo/catalog")
	var page struct {
		Items     json.RawMessage `json:"items"`
		NextAfter *string         `json:"next_after"`
	}
	var want []any
	_ = json.Unmarshal(rows, &want)
	wantJSON, _ := json.Marshal(want)
	var items []any
	if code != 200 || json.Unmarshal(raw, &page) != nil || json.Unmarshal(page.Items, &items) != nil || len(items) != 1 || page.NextAfter == nil || *page.NextAfter != "" {
		t.Fatalf("catalog: %d %s", code, raw)
	}
	if got, _ := json.Marshal(items); string(got) != string(wantJSON) {
		t.Fatalf("catalog %s, repos %s", got, wantJSON)
	}
	code, raw = get("/sourcegraph/v1/tag/list")
	var tags struct {
		Items []map[string]any `json:"items"`
	}
	if code != 200 || json.Unmarshal(raw, &tags) != nil || len(tags.Items) != 1 || tags.Items[0]["tag"] != "team-a" {
		t.Fatalf("tags: %d %s", code, raw)
	}
	// An anonymous caller on a site without public reading signs in first.
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, httptest.NewRequest("GET", "/sourcegraph/v1/tag/list", nil))
	if w.Code != 401 {
		t.Fatalf("anonymous tag list: %d", w.Code)
	}
}

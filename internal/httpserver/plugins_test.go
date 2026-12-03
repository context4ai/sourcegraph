package httpserver

import (
	"context"
	"github.com/context4ai/sourcegraph/internal/config"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/service"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
)

type pluginRepoStore struct {
	service.Store
	public bool
}

func (s *pluginRepoStore) Get(context.Context, string) (control.Repository, error) {
	return control.Repository{Name: "org/repo", PublicRead: &s.public, Enabled: true, Policy: control.Policy{Branches: []string{"main"}}, Heads: map[string]string{"main": strings.Repeat("a", 40)}, Versions: []control.Version{{Commit: strings.Repeat("a", 40)}}}, nil
}
func TestPluginDiscoveryRouteAndVisibility(t *testing.T) {
	store := &pluginRepoStore{public: true}
	s, e := service.New(store, t.TempDir(), "", "")
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	h := Runtime(config.Defaults(), slog.New(slog.NewTextHandler(io.Discard, nil)), s, "")
	for _, tc := range []struct {
		query  string
		public bool
		status int
	}{{"&revision=main", true, 200}, {"&revision=main&revision=main", true, 400}, {"&revision=main", false, 401}} {
		store.public = tc.public
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/sourcegraph/v1/repo/plugins?repo=org/repo"+tc.query, nil))
		if w.Code != tc.status {
			t.Fatalf("%s: %d %s", tc.query, w.Code, w.Body.String())
		}
	}
}

func TestRefsRouteAcceptsItsFilters(t *testing.T) {
	store := &pluginRepoStore{public: true}
	s, e := service.New(store, t.TempDir(), "", "")
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	h := Runtime(config.Defaults(), slog.New(slog.NewTextHandler(io.Discard, nil)), s, "")
	for _, tc := range []struct {
		query, code string
	}{
		// Filters reach the service, which validates their values.
		{"&kind=tag&query=v1&author=a&title=b&sort=name&first=5&until=2026-01-01&since=yesterday", "INVALID_TIME"},
		{"&kind=tag&kind=branch", "INVALID_QUERY_PARAMETERS"},
		{"&unknown=1", "INVALID_QUERY_PARAMETERS"},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/sourcegraph/v1/repo/refs?repo=org/repo"+tc.query, nil))
		if w.Code != 400 || !strings.Contains(w.Body.String(), tc.code) {
			t.Fatalf("%s: %d %s", tc.query, w.Code, w.Body.String())
		}
	}
	// A filter name is accepted only on the refs route.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/sourcegraph/v1/repo/availability?repo=org/repo&kind=tag", nil))
	if w.Code != 400 || !strings.Contains(w.Body.String(), "INVALID_QUERY_PARAMETERS") {
		t.Fatalf("availability: %d %s", w.Code, w.Body.String())
	}
}

func TestReadRoutePluginFields(t *testing.T) {
	store := &pluginRepoStore{public: true}
	s, e := service.New(store, t.TempDir(), "", "")
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	h := Runtime(config.Defaults(), slog.New(slog.NewTextHandler(io.Discard, nil)), s, "")
	for _, tc := range []struct{ body, code string }{
		{`{"Path":"doc.md","StartLine":1,"EndLine":1,"PluginMode":"on"}`, "INVALID_PLUGINS"},
		{`{"Path":"doc.md","StartLine":1,"EndLine":1,"Plugins":[{"Name":"Bad_Name"}]}`, "INVALID_PLUGINS"},
		{`{"Path":"doc.md","StartLine":1,"EndLine":1,"Plugins":[{"Name":"a"},{"Name":"a"}]}`, "INVALID_PLUGINS"},
		{`{"Path":"doc.md","StartLine":1,"EndLine":1,"Plugins":null}`, "INVALID_REQUEST"},
		{`{"Path":"doc.md","StartLine":1,"EndLine":1,"Plugins":[{"Name":"a","Extra":1}]}`, "INVALID_REQUEST"},
		{`{"Path":"doc.md","StartLine":1,"EndLine":1,"Attachments":[]}`, "INVALID_REQUEST"},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/sourcegraph/v1/repo/read?repo=org/repo", strings.NewReader(tc.body)))
		if w.Code != 400 || !strings.Contains(w.Body.String(), `"Code":"`+tc.code+`"`) {
			t.Fatalf("%s: %d %s", tc.body, w.Code, w.Body.String())
		}
	}
}

package httpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/sitesettings"
	"github.com/context4ai/sourcegraph/internal/sso"
)

// scopedToken stores a personal token for user with a scope and returns it.
func (s *site) scopedToken(user, seed string, tags []string, excludePublic bool) string {
	raw := "sgk_" + hexID("scoped-" + seed + user)[:43]
	h := sha256.Sum256([]byte(raw))
	s.people.mu.Lock()
	defer s.people.mu.Unlock()
	if s.people.keys == nil {
		s.people.keys = map[string]sso.APIKey{}
	}
	s.people.keys[hex.EncodeToString(h[:])] = sso.APIKey{ID: "k-" + seed, UserID: user, Hash: hex.EncodeToString(h[:]), Created: time.Now(), Tags: tags, ExcludePublic: excludePublic}
	return raw
}

func (s *site) bearer(token, method, path, body string) (int, string) {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.handler.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func scopeFixture(t *testing.T) (*site, string, string, string) {
	admin, alice, bob := hexID("admin"), hexID("alice"), hexID("bob")
	s := newSite(t, map[string]string{"admin": admin, "alice": alice, "bob": bob}, admin)
	public, private := true, false
	for _, r := range []control.Repository{
		{Name: "org/pub-test", PublicRead: &public, Tags: []string{"test"}},
		{Name: "org/priv-test", PublicRead: &private, Tags: []string{"test"}, CreatorID: alice},
		{Name: "org/priv-live", PublicRead: &private, Tags: []string{"live"}},
		{Name: "org/pub-none", PublicRead: &public},
	} {
		r.ID, r.Enabled, r.Revision, r.Heads, r.Versions = control.ID(r.Name), true, 1, map[string]string{}, []control.Version{}
		if err := s.db.Create(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	return s, admin, alice, bob
}

func listed(body string) []string {
	out := []string{}
	for _, name := range []string{"org/pub-test", "org/priv-test", "org/priv-live", "org/pub-none"} {
		if strings.Contains(body, `"`+name+`"`) {
			out = append(out, name)
		}
	}
	return out
}

func TestSignInRequiredNamesManagers(t *testing.T) {
	s, _, _, _ := scopeFixture(t)
	rev := s.settings.Snapshot().Access.Revision
	if _, err := s.settings.Update(context.Background(), sitesettings.AccessName, rev, []byte(`{"public_read":true,"allow_registration":true,"allow_user_repositories":false}`), "sso:admin"); err != nil {
		t.Fatal(err)
	}
	code, body := s.bearer("", "GET", "/sourcegraph/v1/repo/availability?repo=org%2Fpriv-test", "")
	if code != 401 || !strings.Contains(body, "REPOSITORY_SIGN_IN_REQUIRED") || !strings.Contains(body, "org/priv-test is registered but not public") || !strings.Contains(body, "alice (alice)") || !strings.Contains(body, "/connect") {
		t.Fatalf("anonymous: %d %s", code, body)
	}
	if code, body = s.bearer("", "GET", "/sourcegraph/v1/repo/availability?repo=org%2Fmissing", ""); code != 404 || !strings.Contains(body, "REPOSITORY_NOT_FOUND") {
		t.Fatalf("unregistered: %d %s", code, body)
	}
}

func TestTokenScopeNarrowsVisibility(t *testing.T) {
	s, admin, alice, _ := scopeFixture(t)
	all := []string{"org/pub-test", "org/priv-test", "org/priv-live", "org/pub-none"}
	for _, c := range []struct {
		name  string
		token string
		want  []string
	}{
		{"unscoped", s.personalToken(alice), all},
		{"tag test", s.scopedToken(alice, "a", []string{"TEST"}, false), []string{"org/pub-test", "org/priv-test"}},
		{"no public", s.scopedToken(alice, "b", nil, true), []string{"org/priv-test", "org/priv-live"}},
		{"tag test, no public", s.scopedToken(alice, "c", []string{"test"}, true), []string{"org/priv-test"}},
		{"admin tag live", s.scopedToken(admin, "d", []string{"live"}, false), []string{"org/priv-live"}},
	} {
		code, body := s.bearer(c.token, "GET", "/sourcegraph/v1/repos", "")
		if got := listed(body); code != 200 || strings.Join(got, ",") != strings.Join(filter(all, c.want), ",") {
			t.Errorf("%s catalog: %d %v, want %v", c.name, code, got, c.want)
		}
		for _, name := range all {
			code, body := s.bearer(c.token, "GET", "/sourcegraph/v1/repo/availability?repo="+strings.ReplaceAll(name, "/", "%2F"), "")
			in := contains(c.want, name)
			if in && code != 200 {
				t.Errorf("%s %s: %d %s", c.name, name, code, body)
			}
			if !in && (code != 403 || !strings.Contains(body, "REPOSITORY_OUTSIDE_TOKEN_SCOPE")) {
				t.Errorf("%s %s: want outside scope, got %d %s", c.name, name, code, body)
			}
		}
	}
	// An administrator's scoped token cannot manage repositories outside its scope.
	adminLive := s.scopedToken(admin, "d", []string{"live"}, false)
	if code, body := s.bearer(adminLive, "POST", "/sourcegraph/api/admin/v1/repo/preview?repo=org%2Fpriv-test", `{}`); code != 403 || !strings.Contains(body, "REPOSITORY_OUTSIDE_TOKEN_SCOPE") {
		t.Fatalf("admin scoped management: %d %s", code, body)
	}
}

func filter(all, want []string) []string {
	out := []string{}
	for _, n := range all {
		if contains(want, n) {
			out = append(out, n)
		}
	}
	return out
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func TestTagsListAndRename(t *testing.T) {
	s, admin, alice, bob := scopeFixture(t)
	if err := s.db.Create(context.Background(), control.Repository{ID: control.ID("org/alice-only"), Name: "org/alice-only", Enabled: true, Revision: 1, CreatorID: alice, Tags: []string{"mine"}, Heads: map[string]string{}, Versions: []control.Version{}}); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/sourcegraph/v1/tags", nil)
	w := httptest.NewRecorder()
	r.Header.Set("Authorization", "Bearer "+s.personalToken(bob))
	s.handler.ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), `{"tag":"test","repositories":2,"manageable":0}`) || !strings.Contains(w.Body.String(), `{"tag":"live","repositories":1,"manageable":0}`) {
		t.Fatalf("tag counts: %s", w.Body.String())
	}
	for _, c := range []struct {
		name, user, body string
		code             int
		want             string
	}{
		{"manages none", bob, `{"from":"test","to":"qa"}`, 403, "TAG_MANAGEMENT_DENIED"},
		// A rename covers every repository with the tag; alice manages only one of two.
		{"manages some", alice, `{"from":"test","to":"qa"}`, 403, "TAG_MANAGEMENT_DENIED"},
		// Tags are unique: no merging into an existing tag.
		{"existing name", admin, `{"from":"test","to":"LIVE"}`, 409, "TAG_EXISTS"},
		{"unknown tag", admin, `{"from":"nope","to":"qa"}`, 404, "TAG_NOT_FOUND"},
		{"invalid name", admin, `{"from":"test","to":"bad tag"}`, 400, "INVALID_TAG"},
	} {
		if code, out := s.call(c.user, "POST", "/sourcegraph/v1/tags/rename", c.body); code != c.code || errorCode(out) != c.want {
			t.Errorf("%s: %d %v", c.name, code, out)
		}
	}
	if s.db.repos["org/priv-test"].Tags[0] != "test" {
		t.Fatal("a refused rename changed a repository")
	}
	// A manager of every repository with the tag may rename it.
	if code, out := s.call(alice, "POST", "/sourcegraph/v1/tags/rename", `{"from":"mine","to":"ours"}`); code != 200 || s.db.repos["org/alice-only"].Tags[0] != "ours" {
		t.Fatalf("alice rename: %d %v", code, out)
	}
	// A site administrator renames a tag everywhere; a change of case is the same tag.
	code, out := s.call(admin, "POST", "/sourcegraph/v1/tags/rename", `{"from":"test","to":"qa"}`)
	if code != 200 || len(out["renamed"].([]any)) != 2 || s.db.repos["org/pub-test"].Tags[0] != "qa" || s.db.repos["org/priv-test"].Tags[0] != "qa" {
		t.Fatalf("admin rename: %d %v", code, out)
	}
	if code, out = s.call(admin, "POST", "/sourcegraph/v1/tags/rename", `{"from":"qa","to":"QA"}`); code != 200 || s.db.repos["org/pub-test"].Tags[0] != "QA" {
		t.Fatalf("respell: %d %v", code, out)
	}
}

// A token with a scope cannot manage tokens, or it could widen itself.
func TestScopedTokenCannotManageTokens(t *testing.T) {
	s, _, alice, _ := scopeFixture(t)
	scoped := s.scopedToken(alice, "lock", []string{"test"}, false)
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/sourcegraph/auth/api-keys", `{"name":"wider"}`},
		{"PATCH", "/sourcegraph/auth/api-keys/k-lock", `{"tags":[],"exclude_public":false}`},
		{"DELETE", "/sourcegraph/auth/api-keys/k-lock", ""},
	} {
		if code, body := s.bearer(scoped, c.method, c.path, c.body); code != 403 || !strings.Contains(body, "TOKEN_SCOPE_LOCKED") {
			t.Errorf("%s %s: %d %s", c.method, c.path, code, body)
		}
	}
	if code, body := s.bearer(scoped, "GET", "/sourcegraph/auth/api-keys", ""); strings.Contains(body, "TOKEN_SCOPE_LOCKED") {
		t.Errorf("listing is still allowed: %d %s", code, body)
	}
	if code, body := s.bearer(s.personalToken(alice), "POST", "/sourcegraph/auth/api-keys", `{"name":"x"}`); strings.Contains(body, "TOKEN_SCOPE_LOCKED") {
		t.Errorf("an unscoped token is not locked: %d %s", code, body)
	}
}

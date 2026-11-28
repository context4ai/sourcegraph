package httpserver

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// A personal API token acts as its owner: it reaches personal settings,
// administration when the owner is an administrator, and nothing more.
func TestPersonalTokenActsAsItsOwner(t *testing.T) {
	admin, user := hexID("admin")[:24], hexID("user")[:24]
	s := newSite(t, map[string]string{"alice": admin, "bob": user}, admin)
	adminToken, userToken := s.personalToken(admin), s.personalToken(user)
	call := func(token, method, path, body string) int {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, r)
		return w.Code
	}
	for _, c := range []struct {
		name, token, method, path, body string
		want                            int
	}{
		{"me", userToken, "GET", "/sourcegraph/auth/me", "", 200},
		{"people search", userToken, "GET", "/sourcegraph/auth/users/search?q=al", "", 200},
		{"own code credentials", userToken, "GET", "/sourcegraph/auth/code-credentials", "", 200},
		{"site settings as user", userToken, "GET", "/sourcegraph/api/admin/settings", "", 403},
		{"site settings as admin", adminToken, "GET", "/sourcegraph/api/admin/settings", "", 200},
		{"users as user", userToken, "GET", "/sourcegraph/auth/admin/users", "", 403},
		{"users as admin", adminToken, "GET", "/sourcegraph/auth/admin/users", "", 200},
		{"admin write without CSRF", adminToken, "PATCH", "/sourcegraph/api/admin/settings/access", `{"revision":2,"values":{"public_read":true,"allow_registration":true,"allow_user_repositories":true}}`, 200},
		{"cluster as user", userToken, "GET", "/sourcegraph/api/admin/v1/cluster", "", 200},
		{"cluster as admin", adminToken, "GET", "/sourcegraph/api/admin/v1/cluster", "", 200},
		{"unknown token", "sgk_" + strings.Repeat("0", 43), "GET", "/sourcegraph/auth/me", "", 401},
	} {
		if got := call(c.token, c.method, c.path, c.body); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

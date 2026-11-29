package httpserver

import (
	"net/http/httptest"
	"strings"
	"testing"
)

// robots.txt is public at the host root and under the prefix.
func TestRobotsTxt(t *testing.T) {
	admin := hexID("admin")[:24]
	s := newSite(t, map[string]string{"admin": admin}, admin)
	for _, path := range []string{"/robots.txt", "/sourcegraph/robots.txt"} {
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), "Disallow: /sourcegraph/code") || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
			t.Fatalf("%s: %d %q", path, w.Code, w.Body.String())
		}
	}
}

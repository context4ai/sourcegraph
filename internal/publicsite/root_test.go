package publicsite

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRootWrapMapsPathsAndRewritesResponses(t *testing.T) {
	SetRoot(true)
	defer SetRoot(false)
	var seen string
	h := RootWrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.URL.Path
		if r.URL.Path == "/sourcegraph/auth/login" {
			http.SetCookie(w, &http.Cookie{Name: "a", Value: "1", Path: "/sourcegraph"})
			http.Redirect(w, r, "/sourcegraph/settings?setup=1", http.StatusSeeOther)
			return
		}
		w.WriteHeader(204)
	}))
	for in, want := range map[string]string{"/": "/sourcegraph/", "/repos": "/sourcegraph/repos", "/api/search": "/sourcegraph/api/search", "/mcp": "/sourcegraph/mcp", "/sourcegraph/mcp": "/sourcegraph/mcp"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", in, nil))
		if seen != want || rec.Code != 204 {
			t.Fatalf("%s -> %s (%d), want %s", in, seen, rec.Code, want)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/auth/login", nil))
	if loc := rec.Header().Get("Location"); loc != "/settings?setup=1" {
		t.Fatalf("location %q", loc)
	}
	if c := rec.Header().Get("Set-Cookie"); c != "a=1; Path=/" {
		t.Fatalf("cookie %q", c)
	}
	req := httptest.NewRequest("GET", "/sourcegraph/repos?x=1", nil)
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/repos?x=1" {
		t.Fatalf("legacy navigation %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if got := External(req, "/sourcegraph"); got != "/" {
		t.Fatalf("external root %q", got)
	}
}

func TestRootWrapDisabledByDefault(t *testing.T) {
	h := http.NotFoundHandler()
	if RootWrap(h) == nil || Mount() != "/sourcegraph" {
		t.Fatal("default mount changed")
	}
}

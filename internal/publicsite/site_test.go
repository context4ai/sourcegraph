package publicsite

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

var team = Site{Origin: "https://docs.example", Base: "/team-docs"}

func TestValidate(t *testing.T) {
	for _, sites := range [][]Site{nil, {team}, {team, {Origin: "http://127.0.0.1:5179", Base: "/a/b-c"}}} {
		if err := Validate(sites); err != nil {
			t.Errorf("Validate(%v) = %v", sites, err)
		}
	}
	for _, s := range []Site{
		{Origin: "https://docs.example/", Base: "/x"},
		{Origin: "https://docs.example/path", Base: "/x"},
		{Origin: "docs.example", Base: "/x"},
		{Origin: "http://docs.example", Base: "/x"},
		{Origin: "https://user@docs.example", Base: "/x"},
		{Origin: "https://DOCS.example", Base: "/x"},
		{Origin: "https://docs.example?q", Base: "/x"},
		{Origin: "https://docs.example", Base: ""},
		{Origin: "https://docs.example", Base: "/"},
		{Origin: "https://docs.example", Base: "x"},
		{Origin: "https://docs.example", Base: "/x/"},
		{Origin: "https://docs.example", Base: "/x//y"},
		{Origin: "https://docs.example", Base: "/x/.."},
		{Origin: "https://docs.example", Base: "/sourcegraph"},
		{Origin: "https://docs.example", Base: "/x?y"},
		{Origin: "https://docs.example", Base: "/x\"y"},
	} {
		if Validate([]Site{s}) == nil {
			t.Errorf("Validate(%v) accepted", s)
		}
	}
	if Validate([]Site{team, {Origin: "https://docs.example", Base: "/other"}}) == nil || Validate([]Site{team, {Origin: "https://other.example", Base: team.Base}}) == nil {
		t.Error("duplicate host or base accepted")
	}
}

func TestWrapMatchesConfiguredHostnames(t *testing.T) {
	var got Site
	sites := []Site{{Origin: "https://ported.example:443", Base: "/p"}, {Origin: "http://[::1]:5179", Base: "/dev"}}
	h := Wrap(sites, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = From(r.Context()) }))
	for host, want := range map[string]Site{"ported.example": sites[0], "Ported.Example.:443": sites[0], "[::1]:5179": sites[1], "[::1]": sites[1]} {
		got = Site{}
		r := httptest.NewRequest("GET", want.Base+"/sourcegraph/", nil)
		r.Host = host
		h.ServeHTTP(httptest.NewRecorder(), r)
		if got != want {
			t.Errorf("Host %q: got %+v, want %+v", host, got, want)
		}
	}
	if Validate([]Site{{Origin: "https://docs.example", Base: "/a"}, {Origin: "https://docs.example:8443", Base: "/b"}}) == nil {
		t.Error("the same hostname on two ports accepted")
	}
}

func TestWrapWithoutSitesIsTheSameHandler(t *testing.T) {
	next := http.NewServeMux()
	if h := Wrap(nil, next); h != http.Handler(next) {
		t.Fatal("no configured sites must not add a handler")
	}
}

func TestWrapRoutesConfiguredSites(t *testing.T) {
	type seen struct{ path, raw, uri, base, origin string }
	var got *seen
	h := Wrap([]Site{team}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := From(r.Context())
		got = &seen{r.URL.Path, r.URL.RawPath, r.RequestURI, s.Base, s.Origin}
	}))
	for _, tc := range []struct {
		host, target, remote, prefix string
		want                         *seen
	}{
		// Unconfigured hosts, including the default site, are untouched.
		{"context.example", "/sourcegraph/api/search?repo=a", "", "", &seen{"/sourcegraph/api/search", "", "/sourcegraph/api/search?repo=a", "", ""}},
		{"context.example", "/team-docs/sourcegraph/", "", "", &seen{"/team-docs/sourcegraph/", "", "/team-docs/sourcegraph/", "", ""}},
		{"context.example", "/context/", "", "", &seen{"/context/", "", "/context/", "", ""}},
		// A configured host serves only base+/sourcegraph, with the base removed.
		{"docs.example", "/team-docs/sourcegraph", "", "", &seen{"/sourcegraph", "", "/sourcegraph", "/team-docs", team.Origin}},
		{"docs.example", "/team-docs/sourcegraph/mcp?plugins=auto", "", "", &seen{"/sourcegraph/mcp", "", "/sourcegraph/mcp?plugins=auto", "/team-docs", team.Origin}},
		{"DOCS.example", "/team-docs/sourcegraph/repos/a%2Fb", "", "", &seen{"/sourcegraph/repos/a/b", "/sourcegraph/repos/a%2Fb", "/sourcegraph/repos/a%2Fb", "/team-docs", team.Origin}},
		{"DOCS.example:443", "/team-docs/sourcegraph/", "", "", &seen{"/sourcegraph/", "", "/sourcegraph/", "/team-docs", team.Origin}},
		{"docs.example.", "/team-docs/sourcegraph/", "", "", &seen{"/sourcegraph/", "", "/sourcegraph/", "/team-docs", team.Origin}},
		{"docs.example.:8443", "/team-docs/sourcegraph/", "", "", &seen{"/sourcegraph/", "", "/sourcegraph/", "/team-docs", team.Origin}},
		{"context.example:443", "/sourcegraph/", "", "", &seen{"/sourcegraph/", "", "/sourcegraph/", "", ""}},
		{"context.example.", "/sourcegraph/", "", "", &seen{"/sourcegraph/", "", "/sourcegraph/", "", ""}},
		{"docs.example.evil", "/sourcegraph/", "", "", &seen{"/sourcegraph/", "", "/sourcegraph/", "", ""}},
		{"docs.example:443", "/sourcegraph/", "", "", nil},
		{"docs.example", "/sourcegraph/", "", "", nil},
		{"docs.example", "/team-docs/", "", "", nil},
		{"docs.example", "/team-docs/sourcegraphx", "", "", nil},
		{"docs.example", "/team-docsx/sourcegraph/", "", "", nil},
		{"docs.example", "/other/sourcegraph/", "", "", nil},
		// context-site may strip the base itself and name it from loopback only.
		{"127.0.0.1:8081", "/sourcegraph/auth/me", "127.0.0.1:4000", "/team-docs", &seen{"/sourcegraph/auth/me", "", "/sourcegraph/auth/me", "/team-docs", team.Origin}},
		{"docs.example", "/sourcegraph/auth/me", "[::1]:4000", "/team-docs", &seen{"/sourcegraph/auth/me", "", "/sourcegraph/auth/me", "/team-docs", team.Origin}},
		{"context.example", "/sourcegraph/auth/me", "10.0.0.1:4000", "/team-docs", &seen{"/sourcegraph/auth/me", "", "/sourcegraph/auth/me", "", ""}},
		{"context.example", "/sourcegraph/auth/me", "127.0.0.1:4000", "/unknown", &seen{"/sourcegraph/auth/me", "", "/sourcegraph/auth/me", "", ""}},
		{"context.example", "/context/", "127.0.0.1:4000", "/team-docs", &seen{"/context/", "", "/context/", "", ""}},
	} {
		got = nil
		r := httptest.NewRequest("GET", tc.target, nil)
		r.Host = tc.host
		if tc.remote != "" {
			r.RemoteAddr = tc.remote
		}
		if tc.prefix != "" {
			r.Header.Set("X-Forwarded-Prefix", tc.prefix)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if tc.want == nil {
			if got != nil || w.Code != 404 {
				t.Errorf("%s%s: served %v (%d), want 404", tc.host, tc.target, got, w.Code)
			}
			continue
		}
		if got == nil || *got != *tc.want {
			t.Errorf("%s%s via %q: got %+v, want %+v", tc.host, tc.target, tc.prefix, got, tc.want)
		}
	}
}

func TestValidateLook(t *testing.T) {
	look := team
	look.Brand, look.Theme, look.Palette = "Team Docs", "system", "violet"
	if err := Validate([]Site{look}); err != nil {
		t.Fatalf("Validate(%v) = %v", look, err)
	}
	for _, change := range []func(*Site){
		func(s *Site) { s.Brand = "<b>Team</b>" },
		func(s *Site) { s.Brand = " Team" },
		func(s *Site) { s.Brand = "a\nb" },
		func(s *Site) { s.Theme = "dark" },
		func(s *Site) { s.Palette = "blue" },
	} {
		s := look
		change(&s)
		if Validate([]Site{s}) == nil {
			t.Errorf("Validate(%v) accepted", s)
		}
	}
}

func TestHTMLAttributes(t *testing.T) {
	if got := (Site{}).HTMLAttributes(); got != "" {
		t.Errorf("default site attributes = %q", got)
	}
	if got, want := team.HTMLAttributes(), ` data-site-home="/team-docs/"`; got != want {
		t.Errorf("plain site attributes = %q, want %q", got, want)
	}
	look := team
	look.Brand, look.Theme, look.Palette = "Team Docs", "system", "violet"
	want := ` data-site-home="/team-docs/" data-brand="Team Docs" data-theme-default="system" data-palette="violet"`
	if got := look.HTMLAttributes(); got != want {
		t.Errorf("attributes = %q, want %q", got, want)
	}
}

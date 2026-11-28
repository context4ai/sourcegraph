// Package publicsite maps additional public entry points onto the Sourcegraph
// routes. A site is an origin plus a path base; requests for base+"/sourcegraph"
// on that host are served with the base removed, and handlers prepend it again
// to every URL they build. Without configured sites nothing changes.
package publicsite

import (
	"context"
	"errors"
	"html"
	"net"
	"net/http"
	"net/url"
	"strings"
)

const routes = "/sourcegraph"

// Site is an additional public entry point, e.g. {"origin":
// "https://docs.example", "base": "/team"} serves /team/sourcegraph/.
// Brand, Theme and Palette optionally restyle the website on that entry.
type Site struct {
	Origin string `json:"origin"`
	Base   string `json:"base"`
	// Brand replaces "Context for AI" in the header; empty keeps it.
	Brand string `json:"brand,omitempty"`
	// Theme is the theme before the reader picks one: "light" (default) or
	// "system", which follows the operating system's color scheme.
	Theme string `json:"theme,omitempty"`
	// Palette is the accent color: "" (blue) or "violet".
	Palette string `json:"palette,omitempty"`
}

// Validate requires explicit origins and unique, normalized bases and hosts.
func Validate(sites []Site) error {
	hosts, bases := map[string]bool{}, map[string]bool{}
	for _, s := range sites {
		u, err := url.Parse(s.Origin)
		if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || u.Host != strings.ToLower(u.Host) {
			return errors.New("public site origin must be a lower-case scheme and host without path or credentials")
		}
		if u.Scheme != "https" && !(u.Scheme == "http" && loopbackHost(u.Hostname())) {
			return errors.New("public site origin must use HTTPS (except loopback development)")
		}
		if !validBase(s.Base) {
			return errors.New("public site base must start with / and contain only plain path segments without a trailing slash")
		}
		if hosts[u.Hostname()] || bases[s.Base] {
			return errors.New("public sites require unique hosts and bases")
		}
		hosts[u.Hostname()], bases[s.Base] = true, true
		if len(s.Brand) > 64 || strings.TrimSpace(s.Brand) != s.Brand || strings.ContainsAny(s.Brand, "<>\"'&\x00\r\n") {
			return errors.New("public site brand must be at most 64 characters of plain text")
		}
		if s.Theme != "" && s.Theme != "light" && s.Theme != "system" {
			return errors.New(`public site theme must be "light" or "system"`)
		}
		if s.Palette != "" && s.Palette != "violet" {
			return errors.New(`public site palette must be empty or "violet"`)
		}
	}
	return nil
}

// HTMLAttributes are the <html> attributes the website reads for the site:
// data-site-home (the header link), and data-brand, data-theme-default and
// data-palette when configured. The default site has none.
func (s Site) HTMLAttributes() string {
	if s.Base == "" {
		return ""
	}
	out := ` data-site-home="` + html.EscapeString(s.Base+"/") + `"`
	if s.Brand != "" {
		out += ` data-brand="` + html.EscapeString(s.Brand) + `"`
	}
	if s.Theme != "" {
		out += ` data-theme-default="` + s.Theme + `"`
	}
	if s.Palette != "" {
		out += ` data-palette="` + s.Palette + `"`
	}
	return out
}

func validBase(base string) bool {
	if len(base) < 2 || len(base) > 128 || base[0] != '/' || strings.HasSuffix(base, "/") {
		return false
	}
	for _, part := range strings.Split(base[1:], "/") {
		if part == "" || part == "." || part == ".." || part == "sourcegraph" {
			return false
		}
		for _, c := range part {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~') {
				return false
			}
		}
	}
	return true
}

func loopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

type contextKey struct{}

// From returns the site serving the request; the zero Site is the default
// origin with an empty base.
func From(ctx context.Context) Site {
	s, _ := ctx.Value(contextKey{}).(Site)
	return s
}

// With records the site serving a request.
func With(ctx context.Context, s Site) context.Context {
	return context.WithValue(ctx, contextKey{}, s)
}

// Base is the path base of the request's site, "" for the default site.
func Base(r *http.Request) string { return From(r.Context()).Base }

// Wrap strips a configured base before routing. Requests on a configured
// host outside base+"/sourcegraph" are not served. A loopback peer (the
// co-located context-site) may instead name a configured base with
// X-Forwarded-Prefix after removing it from the path.
func Wrap(sites []Site, next http.Handler) http.Handler {
	if len(sites) == 0 {
		return next
	}
	byHost, byBase := map[string]Site{}, map[string]Site{}
	for _, s := range sites {
		u, _ := url.Parse(s.Origin)
		byHost[u.Hostname()], byBase[s.Base] = s, s
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if prefix := r.Header.Get("X-Forwarded-Prefix"); prefix != "" && loopbackPeer(r) && owned(r.URL.Path) {
			if s, ok := byBase[prefix]; ok {
				next.ServeHTTP(w, r.WithContext(With(r.Context(), s)))
				return
			}
		}
		s, ok := byHost[hostname(r.Host)]
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		rest, found := strings.CutPrefix(r.URL.Path, s.Base)
		if !found || !owned(rest) {
			http.NotFound(w, r)
			return
		}
		u := *r.URL
		u.Path = rest
		u.RawPath = ""
		if raw, found := strings.CutPrefix(r.URL.RawPath, s.Base); found {
			u.RawPath = raw
		}
		r = r.WithContext(With(r.Context(), s))
		r.URL = &u
		r.RequestURI = u.RequestURI()
		next.ServeHTTP(w, r)
	})
}

// hostname normalizes a Host header for lookup: no port, no trailing dot,
// lower case, IPv6 without brackets (as url.URL.Hostname returns it).
func hostname(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.Trim(host, "[]"), ".")
	return strings.ToLower(host)
}

func owned(p string) bool { return p == routes || strings.HasPrefix(p, routes+"/") }

func loopbackPeer(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

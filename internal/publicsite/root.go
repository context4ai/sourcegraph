package publicsite

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"strings"
)

// mount is the external path of the application's routes on the default
// site: "/sourcegraph" (behind the site root) or "" (served at the root).
// Routes inside the process always stay under "/sourcegraph".
var mount = routes

// SetRoot serves the application at the site root (public_path empty).
// Call once at startup before serving.
func SetRoot(root bool) {
	if root {
		mount = ""
	} else {
		mount = routes
	}
}

// Mount is the external prefix replacing "/sourcegraph" on the default site.
func Mount() string { return mount }

// Routes is the external prefix of the application's routes for a request:
// base + "/sourcegraph" for an extra site, Mount() for the default site.
func Routes(r *http.Request) string {
	if b := Base(r); b != "" {
		return b + routes
	}
	return mount
}

// External turns an internal application path ("/sourcegraph/...") into the
// path a browser uses for this request.
func External(r *http.Request, internal string) string {
	rest, ok := strings.CutPrefix(internal, routes)
	if !ok || (rest != "" && !strings.HasPrefix(rest, "/") && !strings.HasPrefix(rest, "?") && !strings.HasPrefix(rest, "#")) {
		return internal
	}
	out := Routes(r) + rest
	if out == "" || strings.HasPrefix(out, "?") || strings.HasPrefix(out, "#") {
		out = "/" + out
	}
	return out
}

// Internal turns a browser path into the application's internal path (the
// inverse of External on the default site). Paths that already name the
// application ("/sourcegraph/...") are returned unchanged.
func Internal(p string) string {
	if mount != "" || p == routes || strings.HasPrefix(p, routes+"/") {
		return p
	}
	if p == "" || p == "/" {
		return routes + "/"
	}
	return routes + p
}

// RootWrap maps root paths onto the internal "/sourcegraph" routes when the
// application is served at the site root. Legacy "/sourcegraph/..." URLs keep
// working: page navigations are redirected to the new address, API and MCP
// requests are served directly (some clients do not follow redirects).
// Redirect locations and cookie paths set by the application are rewritten
// to the external form.
func RootWrap(next http.Handler) http.Handler {
	if mount != "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		legacy := p == routes || strings.HasPrefix(p, routes+"/")
		if legacy && (r.Method == "GET" || r.Method == "HEAD") && navigation(r) {
			target := External(r, p)
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusMovedPermanently)
			return
		}
		if !legacy {
			u := *r.URL
			u.Path = Internal(p)
			u.RawPath = ""
			if r.URL.RawPath != "" {
				u.RawPath = Internal(r.URL.RawPath)
			}
			r2 := *r
			r2.URL = &u
			r2.RequestURI = u.RequestURI()
			r = &r2
		}
		next.ServeHTTP(&rootWriter{ResponseWriter: w, r: r}, r)
	})
}

// navigation reports a browser page load (not fetch/XHR, not an API client).
func navigation(r *http.Request) bool {
	if mode := r.Header.Get("Sec-Fetch-Mode"); mode != "" {
		return mode == "navigate"
	}
	accept := r.Header.Get("Accept")
	return strings.Contains(accept, "text/html") && !strings.Contains(r.URL.Path, "/api/") && !strings.HasSuffix(r.URL.Path, "/mcp")
}

type rootWriter struct {
	http.ResponseWriter
	r     *http.Request
	wrote bool
}

func (w *rootWriter) rewrite() {
	if w.wrote {
		return
	}
	w.wrote = true
	h := w.ResponseWriter.Header()
	if loc := h.Get("Location"); strings.HasPrefix(loc, routes) {
		h.Set("Location", External(w.r, loc))
	}
	if cookies := h.Values("Set-Cookie"); len(cookies) > 0 {
		h.Del("Set-Cookie")
		for _, c := range cookies {
			h.Add("Set-Cookie", rootCookie(c))
		}
	}
}

// rootCookie moves cookies scoped to the application path to the root.
func rootCookie(c string) string {
	parts := strings.Split(c, ";")
	for i, p := range parts {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if ok && strings.EqualFold(k, "Path") && (v == routes || strings.HasPrefix(v, routes+"/")) {
			rest := strings.TrimPrefix(v, routes)
			if rest == "" {
				rest = "/"
			}
			parts[i] = " Path=" + rest
		}
	}
	return strings.Join(parts, ";")
}

func (w *rootWriter) WriteHeader(code int) {
	w.rewrite()
	w.ResponseWriter.WriteHeader(code)
}

func (w *rootWriter) Write(b []byte) (int, error) {
	w.rewrite()
	return w.ResponseWriter.Write(b)
}

func (w *rootWriter) Flush() {
	w.rewrite()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *rootWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, errors.New("hijacking is not supported")
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *rootWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

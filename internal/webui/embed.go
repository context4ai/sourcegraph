// Package webui serves the compiled website without exposing the repository filesystem.
package webui

import (
	"bytes"
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/publicsite"
)

//go:embed dist
var assets embed.FS

func Wrap(next http.Handler) http.Handler {
	root, _ := fs.Sub(assets, "dist")
	return withAssets(root, next)
}

func pageFile(p string) string {
	switch p {
	case "/sourcegraph/plugins/llms.txt":
		return "plugins/llms.txt"
	case "/sourcegraph/plugins.md":
		return "plugins.md"
	case "/sourcegraph", "/sourcegraph/", "/sourcegraph/index.html":
		return "index.html"
	case "/sourcegraph/code", "/sourcegraph/code.html":
		return "code.html"
	case "/sourcegraph/repos", "/sourcegraph/repos.html":
		return "repos.html"
	case "/sourcegraph/repo", "/sourcegraph/repo.html":
		return "repo.html"
	case "/sourcegraph/connect", "/sourcegraph/connect.html":
		return "connect.html"
	case "/sourcegraph/query-errors", "/sourcegraph/query-errors.html":
		return "query-errors.html"
	case "/sourcegraph/operations", "/sourcegraph/operations.html":
		return "operations.html"
	case "/sourcegraph/cli-login", "/sourcegraph/cli-login.html":
		return "cli-login.html"
	case "/sourcegraph/login", "/sourcegraph/login.html":
		return "login.html"
	case "/sourcegraph/users", "/sourcegraph/users.html":
		return "users.html"
	case "/sourcegraph/api-tokens", "/sourcegraph/api-tokens.html", "/sourcegraph/user-settings", "/sourcegraph/user-settings.html":
		return "user-settings.html"
	case "/sourcegraph/settings", "/sourcegraph/settings.html":
		return "settings.html"
	default:
		if strings.HasPrefix(p, "/sourcegraph/repos/") && gitstore.ValidateRepo(strings.TrimPrefix(p, "/sourcegraph/repos/")) == nil {
			return "repo.html"
		}
		return ""
	}
}

func withAssets(root fs.FS, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" && publicsite.Mount() != "" {
			http.Redirect(w, r, publicsite.Mount()+"/", http.StatusTemporaryRedirect)
			return
		}
		if r.URL.Path == "/sourcegraph/api-tokens" || r.URL.Path == "/sourcegraph/api-tokens.html" {
			target := publicsite.Routes(r) + "/user-settings"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusPermanentRedirect)
			return
		}
		name := pageFile(r.URL.Path)
		page := name != ""
		asset := strings.HasPrefix(r.URL.Path, "/sourcegraph/assets/")
		if !page && !asset {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method != "GET" && r.Method != "HEAD" {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "Use GET or HEAD.", http.StatusMethodNotAllowed)
			return
		}
		if page && strings.HasSuffix(r.URL.Path, ".html") {
			target := strings.TrimSuffix(r.URL.Path, ".html")
			if target == "/sourcegraph/index" {
				target = "/sourcegraph/"
			}
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, publicsite.External(r, target), http.StatusPermanentRedirect)
			return
		}
		if asset {
			name = strings.TrimPrefix(r.URL.Path, "/sourcegraph/")
			if path.Clean(name) != name || strings.ContainsAny(name, "\\\x00") || !fs.ValidPath(name) || !allowedAsset(path.Ext(name)) {
				http.NotFound(w, r)
				return
			}
		}
		data, err := fs.ReadFile(root, name)
		if err != nil {
			if page {
				http.Error(w, "Website assets are not built. Run bun run build:web before building the service.", http.StatusServiceUnavailable)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		if ext := path.Ext(name); publicsite.Routes(r) != "/sourcegraph" && (ext == ".html" || ext == ".js" || ext == ".mjs") {
			data = remount(data, publicsite.Routes(r))
			if ext == ".html" && publicsite.Base(r) != "" {
				data = siteAttributes(data, publicsite.From(r.Context()).HTMLAttributes())
			}
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' https: data:; font-src 'self'; connect-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		contentType := mime.TypeByExtension(path.Ext(name))
		if name == "plugins/llms.txt" || name == "plugins.md" {
			contentType = "text/plain; charset=utf-8"
		}
		if path.Ext(name) == ".mjs" || path.Ext(name) == ".js" {
			contentType = "text/javascript; charset=utf-8"
		}
		w.Header().Set("Content-Type", contentType)
		// Revalidate files on deploy; filenames may be stable between builds.
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
	})
}

// rebase points the website's absolute /sourcegraph URLs at a public site's
// base. Website sources always quote such URLs ("/sourcegraph/...",
// '/sourcegraph', ...), so only a quoted occurrence followed by a path
// delimiter changes; TestWebsiteURLsAreRebaseable keeps sources to that form.
func rebase(data []byte, base string) []byte { return remount(data, base+"/sourcegraph") }

// remount replaces each quoted "/sourcegraph" URL prefix with the request's
// external prefix. With an empty prefix (application at the site root) a bare
// '/sourcegraph' becomes ” — website sources only concatenate it with paths
// that start with "/" — and "/sourcegraph?" or "#" becomes "/?" or "/#".
func remount(data []byte, prefix string) []byte {
	const routes = "/sourcegraph"
	out := make([]byte, 0, len(data)+len(prefix)*64)
	last := 0
	for i := 0; ; {
		k := bytes.Index(data[i:], []byte(routes))
		if k < 0 {
			break
		}
		k += i
		end := k + len(routes)
		if k > 0 && strings.IndexByte("\"'`", data[k-1]) >= 0 && (end == len(data) || strings.IndexByte("/\"'`?#", data[end]) >= 0) {
			out = append(out, data[last:k]...)
			out = append(out, prefix...)
			if prefix == "" && end < len(data) && (data[end] == '?' || data[end] == '#') {
				out = append(out, '/')
			}
			last = end
		}
		i = end
	}
	return append(out, data[last:]...)
}

// siteAttributes adds a public site's attributes to the page's <html> tag,
// where the website's theme script and header read them.
func siteAttributes(data []byte, attrs string) []byte {
	const tag = "<html"
	i := bytes.Index(data, []byte(tag))
	if attrs == "" || i < 0 {
		return data
	}
	end := i + len(tag)
	out := make([]byte, 0, len(data)+len(attrs))
	out = append(out, data[:end]...)
	out = append(out, attrs...)
	return append(out, data[end:]...)
}

func allowedAsset(ext string) bool {
	switch ext {
	case ".js", ".mjs", ".css", ".svg", ".png", ".jpg", ".jpeg", ".webp", ".ico", ".woff", ".woff2":
		return true
	}
	return false
}

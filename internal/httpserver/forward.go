package httpserver

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/context4ai/sourcegraph/internal/control"
)

// Router locates the instance holding a repository's write bucket.
type Router interface {
	Route(repoID string) (address string, self bool)
}

const hopHeader = "X-Sourcegraph-Hop"

// ownerRoutes change files on the shared data root, so only the bucket owner
// may run them; other instances forward them one hop.
var ownerRoutes = map[string]bool{
	Prefix + "/api/admin/v1/repo/index":   true,
	Prefix + "/api/admin/v1/repo/cleanup": true,
	Prefix + "/api/admin/v1/repo/delete":  true,
	Prefix + "/api/admin/v1/repo/purge":   true,
}

// ForwardToOwner sends owner-only requests to the bucket owner. The hop
// header is signed with the service credential; a signed request is always
// executed locally (never forwarded again). When the owner is unknown or
// unreachable the request is refused (503): another instance must not change
// the owner's files. Authentication happens on the receiving instance.
func ForwardToOwner(router Router, token string, next http.Handler) http.Handler {
	if router == nil || len(token) < 32 {
		return next
	}
	transport := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: time.Second}).DialContext, ResponseHeaderTimeout: 25 * time.Second, MaxIdleConnsPerHost: 4}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hop := r.Header.Get(hopHeader)
		r.Header.Del(hopHeader)
		if hop != "" && validHop(hop, token, r) {
			next.ServeHTTP(w, r)
			return
		}
		if !ownerRoutes[r.URL.Path] || r.Method == "GET" {
			next.ServeHTTP(w, r)
			return
		}
		repo := r.URL.Query().Get("repo")
		address, self := router.Route(control.ID(repo))
		if repo == "" || self {
			next.ServeHTTP(w, r)
			return
		}
		unavailable := func(w http.ResponseWriter) {
			w.Header().Set("Retry-After", "10")
			writeError(w, "", 503, "OWNER_UNAVAILABLE", "The instance responsible for this repository is not reachable; retry shortly.")
		}
		if address == "" {
			unavailable(w)
			return
		}
		target := &url.URL{Scheme: "http", Host: address}
		proxy := &httputil.ReverseProxy{
			Transport: transport,
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				pr.Out.URL.Path, pr.Out.URL.RawPath = r.URL.Path, r.URL.RawPath
				pr.Out.Host = r.Host
				pr.Out.Header.Set(hopHeader, signHop(token, r, time.Now()))
			},
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
				slog.Warn("forward to bucket owner failed", "path", r.URL.Path, "repo", repo, "owner", address, "error", err)
				unavailable(w)
			},
		}
		proxy.ServeHTTP(w, r)
	})
}

func signHop(token string, r *http.Request, at time.Time) string {
	ts := strconv.FormatInt(at.Unix(), 10)
	m := hmac.New(sha256.New, []byte(token))
	m.Write([]byte(r.Method + "\n" + r.URL.Path + "\n" + r.URL.RawQuery + "\n" + ts))
	return ts + "." + hex.EncodeToString(m.Sum(nil))
}

func validHop(v, token string, r *http.Request) bool {
	ts, mac, ok := strings.Cut(v, ".")
	n, err := strconv.ParseInt(ts, 10, 64)
	if !ok || err != nil || time.Since(time.Unix(n, 0)).Abs() > time.Minute {
		return false
	}
	want := signHop(token, r, time.Unix(n, 0))
	return hmac.Equal([]byte(want), []byte(ts+"."+mac))
}

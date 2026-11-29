package httpserver

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/context4ai/sourcegraph/internal/config"
	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
)

// Public access is method/path specific. A future management route
// cannot become public merely by sharing the same URL prefix.
// refsParameters are the filters GET /v1/repo/refs accepts besides repo and after.
var refsParameters = map[string]bool{"kind": true, "query": true, "author": true, "title": true, "since": true, "until": true, "sort": true, "first": true}

func publicRead(r *http.Request) bool {
	if r.Method == "GET" {
		switch r.URL.Path {
		case Prefix + "/v1/repo/plugins", Prefix + "/v1/capabilities", Prefix + "/v1/code-sources", Prefix + "/v1/repos", Prefix + "/v1/tags", Prefix + "/v1/repo/availability", Prefix + "/v1/repo/refs", Prefix + "/v1/repo/commits", Prefix + "/api/admin/v1/repos", Prefix + "/api/admin/v1/repo", Prefix + "/api/admin/v1/statistics", Prefix + "/api/admin/v1/cluster", Prefix + "/api/admin/v1/instances":
			return true
		}
	}
	if r.Method == "POST" {
		switch r.URL.Path {
		case Prefix + "/api/search", Prefix + "/v1/repo/resolve", Prefix + "/v1/repo/read", Prefix + "/v1/repo/list", Prefix + "/v1/repo/diff", Prefix + "/v1/repo/blob", Prefix + "/v1/repo/blobs", Prefix + "/v1/repo/scope-availability", Prefix + "/v1/repo/directories":
			return true
		}
	}
	return false
}

func accessPolicy(c config.Config, backend, login, userRepositories bool) map[string]bool {
	return map[string]bool{"public_read": backend && c.WebsitePublicRead, "public_prepare": false, "sso_enabled": backend && login, "user_repositories": backend && userRepositories}
}

func sameOrigin(r *http.Request, configured string) bool {
	origin := r.Header.Get("Origin")
	if origin == "" || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	if configured != "" {
		return origin == configured
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Host != r.Host {
		return false
	}
	loopback := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"
	return u.Scheme == "https" || (u.Scheme == "http" && loopback)
}

func anonymousActor(r *http.Request, proxies []netip.Prefix) string {
	return fmt.Sprintf("anonymous:%x", sha256.Sum256([]byte(clientAddress(r, proxies...))))
}

// clientAddress is the peer address used for anonymous attribution and limits.
// Client-provided forwarding headers are never trusted; the exceptions are a
// request from loopback, where the co-located site entry (context-site)
// replaces X-Forwarded-For with the single peer address it observed, and a
// peer in the configured trusted proxies, whose right-most untrusted
// X-Forwarded-For hop is the client.
func clientAddress(r *http.Request, proxies ...netip.Prefix) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() && !trustedProxy(netip.MustParseAddr(ip.String()), proxies) {
		if forwarded := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); forwarded != "" && !strings.Contains(forwarded, ",") {
			if peer := net.ParseIP(forwarded); peer != nil {
				return peer.String()
			}
		}
	}
	if peer, err := netip.ParseAddr(host); err == nil && trustedProxy(peer, proxies) {
		hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		for i := len(hops) - 1; i >= 0; i-- {
			hop, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
			if err != nil {
				break
			}
			if hop = hop.Unmap(); !trustedProxy(hop, proxies) {
				return hop.String()
			}
		}
	}
	return host
}

func trustedProxy(ip netip.Addr, proxies []netip.Prefix) bool {
	for _, p := range proxies {
		if p.Contains(ip.Unmap()) {
			return true
		}
	}
	return false
}

type bucket struct {
	until time.Time
	count int
}
type websiteLimits struct {
	mu      sync.Mutex
	buckets map[string]bucket
}

// InstanceCount reports how many instances share the site's traffic. Each
// instance counts its own requests, so every limit is split among them; the
// load balancer spreads clients evenly enough for per-minute limits.
var InstanceCount = func() int { return 1 }

func share(limit int) int {
	n := InstanceCount()
	if n <= 1 {
		return limit
	}
	v := (limit + n - 1) / n
	if v < 1 {
		v = 1
	}
	return v
}

func (l *websiteLimits) allow(actor, kind string, perClient, total int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.buckets == nil {
		l.buckets = map[string]bucket{}
	}
	if len(l.buckets) >= 2048 {
		for k, b := range l.buckets {
			if !now.Before(b.until) {
				delete(l.buckets, k)
			}
		}
	}
	keys := []string{kind + ":all", kind + ":" + actor}
	maxima := []int{share(total), share(perClient)}
	for i, key := range keys {
		b, ok := l.buckets[key]
		if !ok && len(l.buckets) >= 2048 {
			return false
		}
		if now.Before(b.until) && b.count >= maxima[i] {
			return false
		}
	}
	for _, key := range keys {
		b := l.buckets[key]
		if !now.Before(b.until) {
			b = bucket{until: now.Add(time.Minute)}
		}
		b.count++
		l.buckets[key] = b
	}
	return true
}

// readerBurst bounds one actor's reader preparation requests in this
// process (60 a minute) before any repository work, ready and joined
// requests included; the reader limits proper are counted by the service.
func (l *websiteLimits) readerBurst(ctx context.Context) error {
	if l.allow(identity.Actor(ctx), "reader-prepare", 60, 600) {
		return nil
	}
	return control.ReaderLimit("user", "Too many preparation requests in a minute.", time.Minute)
}

func (l *websiteLimits) authorizePrepare(r *http.Request, c config.Config) error {
	return contract.Fail("PREPARATION_NOT_ALLOWED", "Preparation requires an administrator session or service credential.", 403)
}

// Keep logging accurate even when session authorization or an adapter returns
// its own HTTP status. Unwrap supports the standard ResponseController.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}
func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(200)
	}
	return w.ResponseWriter.Write(b)
}
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *statusWriter) Flush() {
	if w.status == 0 {
		w.WriteHeader(200)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

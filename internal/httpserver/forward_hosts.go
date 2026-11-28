package httpserver

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/context4ai/sourcegraph/internal/config"
)

// ForwardHostTimeout bounds one forwarded request (reading the body and
// writing the response). The service's own request timeout does not apply:
// forwarded traffic includes streamed MCP responses and large uploads.
const ForwardHostTimeout = 30 * time.Minute

// forwardTransport dials upstreams directly (no environment proxy).
var forwardTransport http.RoundTripper = func() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return t
}()

// ForwardHosts sends every request whose Host is configured in forward_hosts
// to that host's upstream unchanged — path, query, method, headers and body,
// streamed both ways — before any of this site's routing. Like a remote
// upstream of context-site, Host and Origin name the upstream and
// X-Forwarded-For/Host/Proto describe the original request. Redirects and
// cookies the upstream scopes to its own origin are pointed back at the
// forwarded host. Other hosts reach next untouched.
func ForwardHosts(routes []config.ForwardHost, next http.Handler) http.Handler {
	if len(routes) == 0 {
		return next
	}
	proxies := map[string]http.Handler{}
	for _, route := range routes {
		target, err := url.Parse(route.Upstream)
		if err != nil {
			continue // Validate rejects it at startup
		}
		host := strings.ToLower(route.Host)
		proxies[host] = &httputil.ReverseProxy{
			Transport: forwardTransport,
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(target)
				pr.SetXForwarded()
				pr.Out.Host = target.Host
				if pr.In.Header.Get("Origin") != "" {
					pr.Out.Header.Set("Origin", target.Scheme+"://"+target.Host)
				}
			},
			ModifyResponse: func(resp *http.Response) error {
				pointBack(resp, target, host)
				return nil
			},
			FlushInterval: -1,
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				if errors.Is(err, context.Canceled) {
					// The client went away; nothing failed on this side.
					slog.Info("forward_host_canceled", "host", host, "upstream", target.Host, "method", r.Method)
				} else {
					slog.Warn("forward_host_failed", "host", host, "upstream", target.Host, "method", r.Method, "error", err)
				}
				writeError(w, "", http.StatusBadGateway, "UPSTREAM_UNAVAILABLE", "The upstream site did not answer; retry shortly.")
			},
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		proxy, ok := proxies[host]
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		rc := http.NewResponseController(w)
		deadline := time.Now().Add(ForwardHostTimeout)
		_ = rc.SetReadDeadline(deadline)
		_ = rc.SetWriteDeadline(deadline)
		proxy.ServeHTTP(w, r)
	})
}

// pointBack rewrites a Location on the upstream's origin to the forwarded
// host, and drops a cookie Domain naming the upstream so the browser keeps the
// cookie for the forwarded host.
func pointBack(resp *http.Response, target *url.URL, host string) {
	origin := target.Scheme + "://" + target.Host
	if loc := resp.Header.Get("Location"); loc == origin || strings.HasPrefix(loc, origin+"/") || strings.HasPrefix(loc, origin+"?") {
		resp.Header.Set("Location", "https://"+host+strings.TrimPrefix(loc, origin))
	}
	cookies := resp.Header.Values("Set-Cookie")
	if len(cookies) == 0 {
		return
	}
	resp.Header.Del("Set-Cookie")
	for _, c := range cookies {
		parts := strings.Split(c, ";")
		kept := parts[:1]
		for _, p := range parts[1:] {
			name, value, _ := strings.Cut(strings.TrimSpace(p), "=")
			if strings.EqualFold(name, "domain") && strings.EqualFold(strings.TrimPrefix(value, "."), target.Hostname()) {
				continue
			}
			kept = append(kept, p)
		}
		resp.Header.Add("Set-Cookie", strings.Join(kept, ";"))
	}
}

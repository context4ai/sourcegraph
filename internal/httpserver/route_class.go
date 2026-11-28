package httpserver

import (
	"regexp"
	"strings"
)

// API and protocol routes are fixed paths (repositories and file paths travel
// in queries and bodies), so they are logged as they are. Anything else is
// reduced to a class, since page and asset paths are not useful in logs.
var routeChars = regexp.MustCompile(`^/[a-z0-9_./-]{0,80}$`)

func routeClass(path string) string {
	p := strings.TrimPrefix(path, Prefix)
	for _, fixed := range []string{"/api/", "/v1/", "/auth/", "/webhooks/", "/mcp", "/readyz", "/healthz", "/access-policy"} {
		if strings.HasPrefix(p, fixed) || p == strings.TrimSuffix(fixed, "/") {
			if routeChars.MatchString(p) && !strings.Contains(p, "..") {
				return p
			}
			return strings.TrimSuffix(fixed, "/") + "/…"
		}
	}
	if strings.HasPrefix(p, "/assets/") {
		return "asset"
	}
	return "page"
}

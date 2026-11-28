package httpserver

import "testing"

func TestRouteClassKeepsFixedRoutesOnly(t *testing.T) {
	for in, want := range map[string]string{
		Prefix + "/api/admin/v1/repos": "/api/admin/v1/repos",
		Prefix + "/mcp":                "/mcp",
		Prefix + "/v1/repo/read":       "/v1/repo/read",
		Prefix + "/api/Weird/Path%20x": "/api/…",
		Prefix + "/assets/app.js":      "asset",
		Prefix + "/repo":               "page",
		Prefix + "/code/ugc/Acme/a.go": "page",
	} {
		if got := routeClass(in); got != want {
			t.Fatalf("%s: got %q, want %q", in, got, want)
		}
	}
}

package mcpserver

import (
	"context"
	"net/url"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// site_admin passes the optional filters of query_errors and logs to the
// same HTTP routes the CLI uses.
func TestSiteAdminQueryErrorsAndLogs(t *testing.T) {
	var path string
	var query url.Values
	api := func(_ context.Context, _, method, p string, q url.Values, _ any, _ map[string]string) (int, []byte) {
		path, query = method+" "+p, q
		return 200, []byte(`{}`)
	}
	session, ctx := connectTest(t, NewManaged(nil, nil, api))
	for _, tc := range []struct {
		args map[string]any
		path string
		want url.Values
	}{
		{map[string]any{"action": "query_errors"}, "GET /api/admin/settings/query-errors", url.Values{}},
		{map[string]any{"action": "query_errors", "after": "c1", "repo": "org/app", "limit": 20}, "GET /api/admin/settings/query-errors", url.Values{"after": {"c1"}, "repo": {"org/app"}, "limit": {"20"}}},
		{map[string]any{"action": "logs"}, "GET /api/admin/v1/logs", url.Values{}},
		{map[string]any{"action": "logs", "hours": 6, "level": "error", "limit": 100, "msg": "sync failed"}, "GET /api/admin/v1/logs", url.Values{"hours": {"6"}, "level": {"error"}, "limit": {"100"}, "msg": {"sync failed"}}},
		{map[string]any{"action": "logs", "access": true, "contains": "L-1"}, "GET /api/admin/v1/logs", url.Values{"category": {"access"}, "contains": {"L-1"}}},
	} {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "site_admin", Arguments: tc.args})
		if err != nil || res.IsError {
			t.Fatalf("%v: %v %+v", tc.args, err, res)
		}
		if path != tc.path || query.Encode() != tc.want.Encode() {
			t.Fatalf("%v: got %s ?%s, want %s ?%s", tc.args, path, query.Encode(), tc.path, tc.want.Encode())
		}
	}
}

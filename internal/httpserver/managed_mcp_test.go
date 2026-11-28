package httpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/config"
	"github.com/context4ai/sourcegraph/internal/sitesettings"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func mcpSession(t *testing.T, endpoint, token string) *mcp.ClientSession {
	t.Helper()
	transport := &mcp.StreamableClientTransport{Endpoint: endpoint}
	if token != "" {
		transport.HTTPClient = &http.Client{Transport: bearerTransport(token)}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "managed-test", Version: "1"}, nil).Connect(ctx, transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func toolNames(t *testing.T, s *mcp.ClientSession) string {
	res, err := s.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return strings.Join(names, ",")
}

func callText(t *testing.T, s *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res.Content)
	return string(b), res.IsError
}

// Management tools act through the site API with the caller's own token: the
// same permissions, validation and results as the website.
func TestManagedMCPActsAsTheCaller(t *testing.T) {
	admin, user := hexID("admin")[:24], hexID("user")[:24]
	s := newSite(t, map[string]string{"alice": admin, "bob": user}, admin)
	rev := s.settings.Snapshot().Access.Revision
	if _, err := s.settings.Update(context.Background(), sitesettings.AccessName, rev, []byte(`{"public_read":true,"allow_registration":true,"allow_user_repositories":true}`), "sso:admin"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(s.handler)
	defer server.Close()
	endpoint := server.URL + "/sourcegraph/mcp"

	anonymous := mcpSession(t, endpoint, "")
	if names := toolNames(t, anonymous); strings.Contains(names, "repository_settings") || !strings.Contains(names, "search") {
		t.Fatalf("anonymous tools: %s", names)
	}
	adminToken, userToken := s.personalToken(admin), s.personalToken(user)
	adminSession, userSession := mcpSession(t, endpoint, adminToken), mcpSession(t, endpoint, userToken)
	for _, want := range []string{"search", "prepare", "whoami", "repository_register", "repository_settings", "repository_jobs", "personal_settings", "site_settings", "site_admin"} {
		if names := toolNames(t, userSession); !strings.Contains(names, want) {
			t.Fatalf("token tools miss %s: %s", want, names)
		}
	}
	if readOnly := toolNames(t, mcpSession(t, endpoint+"?tools=read", userToken)); strings.Contains(readOnly, "repository_settings") {
		t.Fatalf("tools=read still manages: %s", readOnly)
	}
	if text, isErr := callText(t, userSession, "whoami", nil); isErr || !strings.Contains(text, "bob") {
		t.Fatalf("whoami: %s", text)
	}
	// Site settings follow the owner's role.
	if text, isErr := callText(t, userSession, "site_settings", map[string]any{"action": "get"}); !isErr || !strings.Contains(text, "403") {
		t.Fatalf("user reached site settings: %s", text)
	}
	if text, isErr := callText(t, adminSession, "site_settings", map[string]any{"action": "update", "section": "access", "values": map[string]any{"allow_registration": true, "allow_user_repositories": false}}); isErr || !strings.Contains(text, "allow_user_repositories") {
		t.Fatalf("admin update: %s", text)
	}
	if s.settings.Snapshot().Access.Values.AllowUserRepositories {
		t.Fatal("access setting not saved")
	}
}

// A frozen site refuses changes from management tools too (they call the
// site API in-process, inside the freeze wrapper).
func TestManagedMCPRespectsReadOnly(t *testing.T) {
	c := config.Defaults()
	c.ReadOnly = true
	user := hexID("user")[:24]
	s := newSiteWith(t, c, map[string]string{"bob": user}, user)
	server := httptest.NewServer(s.handler)
	defer server.Close()
	session := mcpSession(t, server.URL+"/sourcegraph/mcp", s.personalToken(user))
	if text, isErr := callText(t, session, "repository_register", map[string]any{"name": "org/app", "code_provider": "github"}); !isErr || !strings.Contains(text, "SITE_FROZEN") {
		t.Fatalf("frozen register: %s", text)
	}
	if text, isErr := callText(t, session, "whoami", nil); isErr {
		t.Fatalf("reads still work: %s", text)
	}
}

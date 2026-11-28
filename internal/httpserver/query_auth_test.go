package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/sso"
)

// Retrieval requests reuse a token's authentication; management routes look
// it up every time, so a deleted token stops managing at once.
func TestRetrievalReusesTokenAuthenticationManagementDoesNot(t *testing.T) {
	admin := hexID("admin")[:24]
	s := newSite(t, map[string]string{"alice": admin}, admin)
	token := s.personalToken(admin)
	call := func(method, path, body string) int {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.handler.ServeHTTP(w, r)
		return w.Code
	}
	finds := func() int {
		s.people.mu.Lock()
		defer s.people.mu.Unlock()
		return s.people.finds
	}
	for i := 0; i < 3; i++ {
		if code := call("GET", "/sourcegraph/v1/repos", ""); code != 200 {
			t.Fatalf("repositories: %d", code)
		}
	}
	if n := finds(); n != 1 {
		t.Fatalf("retrieval lookups %d, want 1", n)
	}
	for i := 0; i < 2; i++ {
		if code := call("GET", "/sourcegraph/api/admin/settings", ""); code != 200 {
			t.Fatalf("settings: %d", code)
		}
	}
	if n := finds(); n != 3 {
		t.Fatalf("management lookups %d, want 3", n)
	}
	s.people.mu.Lock()
	s.people.keys = nil
	s.people.mu.Unlock()
	if code := call("GET", "/sourcegraph/api/admin/settings", ""); code != 401 {
		t.Fatalf("deleted token manages: %d", code)
	}
	// The live lookup that refused it also dropped the cached entry here.
	if code := call("GET", "/sourcegraph/v1/repos", ""); code != 401 {
		t.Fatalf("deleted token still queries on this instance: %d", code)
	}
}

func TestRetrievalRoutes(t *testing.T) {
	for _, c := range []struct {
		method, path string
		want         bool
	}{
		{"POST", "/sourcegraph/api/search", true},
		{"POST", "/sourcegraph/v1/repo/read", true},
		{"POST", "/sourcegraph/v1/repo/read_many", false}, // MCP only
		{"GET", "/sourcegraph/v1/repo/refs", true},
		{"POST", "/sourcegraph/v1/tags/rename", false},
		{"GET", "/sourcegraph/api/admin/v1/repos", false},
		{"POST", "/sourcegraph/api/admin/v1/repo/prepare", false},
		{"GET", "/sourcegraph/v1/repo/read", false},
	} {
		r := httptest.NewRequest(c.method, c.path, nil)
		if got := retrievalRoute(r); got != c.want {
			t.Errorf("%s %s: %v", c.method, c.path, got)
		}
	}
}

func TestRecheckMapsTokenAndStorageFailures(t *testing.T) {
	if _, err := recheck(context.Background()); err != nil {
		t.Fatal("no reused authentication: nothing to confirm")
	}
	for _, c := range []struct {
		err  error
		code string
	}{{nil, ""}, {sso.ErrNotFound, "AUTHENTICATION_REQUIRED"}, {errors.New("down"), "AUTH_STORAGE_UNAVAILABLE"}} {
		ctx := withRecheck(context.Background(), func(ctx context.Context) (context.Context, error) { return ctx, c.err })
		_, err := recheck(ctx)
		var ce *contract.Error
		if (c.code == "" && err != nil) || (c.code != "" && (!errors.As(err, &ce) || ce.Code != c.code)) {
			t.Fatalf("%v: %v", c.err, err)
		}
	}
}

// MCP retrieval reuses the token's authentication; prepare looks it up again
// and runs with the current role, so a demotion made elsewhere applies at once.
func TestMCPPrepareUsesTheCurrentRole(t *testing.T) {
	alice, carol := hexID("alice"), hexID("carol")
	s := newSite(t, map[string]string{"alice": alice, "carol": carol}, alice, carol)
	repo := `{"name":"context4ai/prepare-role","policy":{"branches":["main"],"count":10},"code_provider":"github","public_read":true}`
	if code, body := s.call(carol, "POST", "/sourcegraph/api/admin/v1/repos", repo, "Idempotency-Key", "register-prepare-role"); code != 202 {
		t.Fatalf("register: %d %v", code, body)
	}
	token := s.personalToken(alice)
	server := httptest.NewServer(s.handler)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	transport := &mcp.StreamableClientTransport{Endpoint: server.URL + "/sourcegraph/mcp", HTTPClient: &http.Client{Transport: bearerTransport(token)}}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "prepare-role", Version: "1"}, nil).Connect(ctx, transport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "repositories", Arguments: map[string]any{}}); err != nil || res.IsError {
		t.Fatalf("repositories: %v %v", err, res)
	}
	// Demoted on another instance: this one still has alice's administrator
	// authentication cached for retrieval.
	s.people.mu.Lock()
	s.people.access.AdminIDs = []string{carol}
	s.people.mu.Unlock()
	if res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "repositories", Arguments: map[string]any{}}); err != nil || res.IsError {
		t.Fatalf("repositories after demotion: %v %v", err, res)
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "prepare", Arguments: map[string]any{"repo": "context4ai/prepare-role", "idempotency_key": "prepare-role"}})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(res)
	if !res.IsError || !strings.Contains(string(body), "REPOSITORY_MANAGEMENT_DENIED") {
		t.Fatalf("demoted administrator prepared: %s", body)
	}
}

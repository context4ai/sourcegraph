package httpserver

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/identity"
)

// A repository the registration tokens cannot read points the person at a
// personal access token; other failures carry no guidance.
func TestAccessGuidanceSuggestsTokens(t *testing.T) {
	r := httptest.NewRequest("POST", "/sourcegraph/api/admin/v1/repos", nil)
	r = r.WithContext(identity.WithActor(r.Context(), "sso:u1"))
	pat := accessFailure(r, nil, contract.Fail("GIT_ACCESS_DENIED", "denied", 403), "org/app", "github")
	if pat == nil || !strings.Contains(pat.Guidance, "personal access token") || pat.CodeProvider != "github" {
		t.Fatalf("token guidance: %+v", pat)
	}
	if other := accessFailure(r, nil, contract.Fail("INVALID_REPO", "bad", 400), "org/app", "github"); other != nil {
		t.Fatalf("unrelated failure: %+v", other)
	}
}

package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
)

func visibilityFixture() *Service {
	private, public := false, true
	return &Service{DB: &collectionStore{repos: map[string]control.Repository{
		"org/private": {Name: "org/private", Enabled: true, CreatorID: "alice", PublicRead: &private},
		"org/managed": {Name: "org/managed", Enabled: true, CreatorID: "alice", ManagersSet: true, Managers: []string{"carol"}, PublicRead: &private},
		"org/public":  {Name: "org/public", Enabled: true, CreatorID: "alice", PublicRead: &public},
		"org/legacy":  {Name: "org/legacy", Enabled: true},
	}}}
}

func TestNonPublicRepositoriesAreVisibleToSignedInCallers(t *testing.T) {
	s := visibilityFixture()
	base := context.Background()
	all := []string{"org/legacy", "org/managed", "org/private", "org/public"}
	public := []string{"org/legacy", "org/public"}
	cases := []struct {
		name string
		ctx  context.Context
		want []string
	}{
		{"anonymous", identity.WithAnonymous(base, "anon"), public},
		{"other user session", identity.WithActor(base, "sso:bob"), all},
		{"other user token", identity.WithActor(base, "api-key:bob:k"), all},
		{"creator session", identity.WithActor(base, "sso:alice"), all},
		{"creator token", identity.WithActor(base, "api-key:alice:k"), all},
		{"manager token", identity.WithActor(base, "api-key:carol:k"), all},
		{"administrator session", identity.WithAdmin(identity.WithActor(base, "sso:admin")), all},
		{"administrator token", identity.WithTokenOwnerAdmin(identity.WithActor(base, "api-key:admin:k")), all},
		{"service credential", identity.WithAdmin(base), all},
		{"background work", base, all},
	}
	for _, c := range cases {
		want := map[string]bool{}
		for _, name := range c.want {
			want[name] = true
		}
		rows, err := s.catalogRows(c.ctx, "")
		if err != nil || len(rows) != len(c.want) {
			t.Errorf("%s catalog: %d rows %v, want %v", c.name, len(rows), err, c.want)
		}
		for _, r := range rows {
			if !want[r.Name] {
				t.Errorf("%s catalog lists %s", c.name, r.Name)
			}
		}
		for _, name := range all {
			_, err := s.Repo(c.ctx, name)
			var ce *contract.Error
			if want[name] != (err == nil) {
				t.Errorf("%s repo %s: %v", c.name, name, err)
			} else if err != nil && (!errors.As(err, &ce) || ce.Code != "REPOSITORY_SIGN_IN_REQUIRED" || ce.HTTPStatus != 401 || !strings.Contains(ce.Message, name+" is registered but not public")) {
				t.Errorf("%s repo %s: hidden repository must ask to sign in, got %v", c.name, name, err)
			}
		}
	}
}

func TestPrepareNeedsManagementOfVisibleRepositories(t *testing.T) {
	s := visibilityFixture()
	base := context.Background()
	token := identity.WithTokenOwnerAdmin(identity.WithActor(base, "api-key:admin:k"))
	if err := s.AuthorizePrepare(token, "org/public"); err != nil {
		t.Fatalf("public repository: %v", err)
	}
	var ce *contract.Error
	if err := s.AuthorizePrepare(identity.WithAnonymous(base, "anon"), "org/private"); err == nil {
		t.Fatal("anonymous caller prepared a non-public repository")
	}
	own := identity.WithTokenOwnerAdmin(identity.WithActor(base, "api-key:alice:k"))
	if err := s.AuthorizePrepare(own, "org/private"); err != nil {
		t.Fatalf("administrator's own repository: %v", err)
	}
	if err := s.AuthorizePrepare(identity.WithAdmin(identity.WithActor(base, "sso:admin")), "org/private"); err != nil {
		t.Fatalf("administrator session: %v", err)
	}
	if err := s.AuthorizePrepare(identity.WithActor(base, "api-key:bob:k"), "org/private"); err == nil || (errors.As(err, &ce) && ce.Code == "REPOSITORY_NOT_FOUND") {
		t.Fatalf("other user's token sees the repository but must not prepare it: %v", err)
	}
}

func TestStatisticsOmitHiddenRepositoryNames(t *testing.T) {
	s := visibilityFixture()
	minute := time.Now().Unix() / 60 * 60
	s.metrics.buckets = map[int64]*Bucket{minute: {Minute: minute, ByOperation: map[string]Metric{"read": {Requests: 3}}, ByRepo: map[string]Metric{"org/private": {Requests: 1}, "org/public": {Requests: 1}, "org/guessed": {Requests: 1}, "_overflow": {Requests: 1}}}}
	names := func(ctx context.Context) map[string]bool {
		out := map[string]bool{}
		for _, b := range s.StatisticsFor(ctx).(map[string]any)["buckets"].([]Bucket) {
			for name := range b.ByRepo {
				out[name] = true
			}
		}
		return out
	}
	base := context.Background()
	if got := names(identity.WithAnonymous(base, "anon")); len(got) != 0 {
		t.Fatalf("anonymous: %v", got)
	}
	// A signed-in user sees non-public repositories, never a guessed unregistered name.
	if got := names(identity.WithActor(base, "sso:bob")); !got["org/private"] || got["org/guessed"] || !got["org/public"] || !got["_overflow"] {
		t.Fatalf("other user: %v", got)
	}
	if got := names(identity.WithActor(base, "sso:alice")); !got["org/private"] {
		t.Fatalf("creator: %v", got)
	}
	if got := names(identity.WithAdmin(base)); !got["org/private"] || !got["org/guessed"] {
		t.Fatalf("administrator: %v", got)
	}
}

// A tag differing only in case from one on another repository reuses its spelling.
func TestCanonicalTagsReuseExistingSpelling(t *testing.T) {
	s := visibilityFixture()
	db := s.DB.(*collectionStore)
	r := db.repos["org/public"]
	r.Tags = []string{"Live"}
	db.repos["org/public"] = r
	got := s.canonicalTags(context.Background(), []string{"LIVE", "new"}, "org/private")
	if strings.Join(got, ",") != "Live,new" {
		t.Fatalf("canonical tags: %v", got)
	}
	if got = s.canonicalTags(context.Background(), []string{"LIVE"}, "org/public"); got[0] != "LIVE" {
		t.Fatalf("own spelling: %v", got)
	}
}

// An administrator's token carries WithAdmin too: its scope still limits
// what it prepares, over MCP as over HTTP.
func TestAdministratorTokenPreparesOnlyWithinItsScope(t *testing.T) {
	s := visibilityFixture()
	token := identity.WithScope(identity.WithAdmin(identity.WithTokenOwnerAdmin(identity.WithActor(context.Background(), "api-key:admin:k"))), identity.Scope{ExcludePublic: true})
	var ce *contract.Error
	if err := s.AuthorizePrepare(token, "org/public"); !errors.As(err, &ce) || ce.Code != "REPOSITORY_OUTSIDE_TOKEN_SCOPE" {
		t.Fatalf("outside scope: %v", err)
	}
	if err := s.AuthorizePrepare(token, "org/private"); err != nil {
		t.Fatalf("inside scope: %v", err)
	}
	unscoped := identity.WithAdmin(identity.WithTokenOwnerAdmin(identity.WithActor(context.Background(), "api-key:admin:k")))
	if err := s.AuthorizePrepare(unscoped, "org/public"); err != nil {
		t.Fatalf("unscoped administrator token: %v", err)
	}
}

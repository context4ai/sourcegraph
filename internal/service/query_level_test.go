package service

import (
	"context"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
)

type unregisteredStore struct{ Store }

func (unregisteredStore) Get(context.Context, string) (control.Repository, error) {
	return control.Repository{}, contract.NotRegistered()
}

// A name with no record is the caller's mistake: a warning. A registered
// repository hidden from an anonymous caller asks to sign in: also a warning.
func TestOnlyUnregisteredRepositoriesAreWarnings(t *testing.T) {
	anon := identity.WithAnonymous(context.Background(), "anon")
	_, err := (&Service{DB: unregisteredStore{}}).Repo(anon, "org/none")
	if code(err) != "REPOSITORY_NOT_FOUND" || !contract.IsWarning(err) {
		t.Fatalf("unregistered: %v", err)
	}
	_, err = visibilityFixture().Repo(anon, "org/private")
	if code(err) != "REPOSITORY_SIGN_IN_REQUIRED" || !contract.IsWarning(err) {
		t.Fatalf("hidden private repository: %v", err)
	}
	if failed, warned := outcome(err); failed || !warned {
		t.Fatal("a repository that needs sign-in counts as a warning")
	}
	if failed, warned := outcome(contract.NotRegistered()); failed || !warned {
		t.Fatal("an unregistered repository counts as a warning")
	}
}

func TestWarningsAreCountedApartFromErrors(t *testing.T) {
	now := time.Now().Truncate(time.Minute)
	s := &Service{Root: t.TempDir()}
	s.metrics.aggregate(observation{repo: "org/none", op: "search", finished: now, warned: true})
	s.metrics.aggregate(observation{repo: "org/app", op: "search", finished: now, failed: true})
	s.metrics.aggregate(observation{repo: "org/app", op: "search", finished: now})
	m := s.statisticsSnapshot(now).buckets[0].ByOperation["search"]
	if m.Requests != 3 || m.Errors != 1 || m.Warnings != 1 {
		t.Fatalf("search metric: %+v", m)
	}
	if got := addMetric(m, m); got.Warnings != 2 || got.Errors != 2 {
		t.Fatalf("merged metric: %+v", got)
	}
}

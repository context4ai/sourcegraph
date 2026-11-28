package service

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
)

// Only GitHub repositories' Git commands get the proxy, and only while it is on.
func TestGitHubProxyOnlyForGitHub(t *testing.T) {
	s := &Service{}
	env := []string{"https_proxy=http://p:1", "HTTPS_PROXY=http://p:1"}
	on := true
	s.UseGitHubProxy(func() []string {
		if on {
			return env
		}
		return nil
	})
	// GitHub is also the provider of repositories registered without one.
	for _, provider := range []string{"github", ""} {
		if got := s.fetchOptions(control.Repository{Name: "o/r", CodeProvider: provider}, "").ProxyEnv; !slices.Equal(got, env) {
			t.Fatalf("%q: %v", provider, got)
		}
	}
	for _, provider := range []string{"git"} {
		if got := s.fetchOptions(control.Repository{Name: "o/r", CodeProvider: provider}, "").ProxyEnv; got != nil {
			t.Fatalf("%q got the proxy: %v", provider, got)
		}
	}
	on = false
	if got := s.fetchOptions(control.Repository{Name: "o/r", CodeProvider: "github"}, "").ProxyEnv; got != nil {
		t.Fatalf("off: %v", got)
	}
}

// A GitHub Git operation that GitHub refuses once is retried; others are not.
func TestGitHubOperationsRetryOnce(t *testing.T) {
	previous := GitHubRetryDelay
	GitHubRetryDelay = time.Millisecond
	t.Cleanup(func() { GitHubRetryDelay = previous })
	s := &Service{}
	for _, c := range []struct {
		provider string
		calls    int
		ok       bool
	}{{"github", 2, true}, {"git", 1, false}} {
		calls := 0
		err := s.withGitCredential(context.Background(), control.Repository{Name: "o/r", CodeProvider: c.provider}, func(string) error {
			calls++
			if calls == 1 {
				return contract.Fail("GIT_AUTH_FAILED", "denied", 401)
			}
			return nil
		})
		if calls != c.calls || (err == nil) != c.ok {
			t.Fatalf("%s: %d calls, err %v", c.provider, calls, err)
		}
	}
	// Errors that are not about access are not retried.
	calls := 0
	_ = s.withGitCredential(context.Background(), control.Repository{CodeProvider: "github"}, func(string) error { calls++; return contract.Fail("INVALID_REVISION", "bad", 400) })
	if calls != 1 {
		t.Fatalf("non-access error retried: %d", calls)
	}
}

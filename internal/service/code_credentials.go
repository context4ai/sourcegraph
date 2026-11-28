package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/context4ai/sourcegraph/internal/codecredentials"
	"github.com/context4ai/sourcegraph/internal/codesources"
	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
)

func (s *Service) withGitCredential(ctx context.Context, r control.Repository, operation func(string) error) error {
	return s.withGitCredentialPolicy(ctx, r, codecredentials.Policy{}, operation)
}

func (s *Service) withGitCredentialPolicy(ctx context.Context, r control.Repository, policy codecredentials.Policy, operation func(string) error) error {
	operation = s.retryGitHub(ctx, r, operation)
	if s.Credentials == nil {
		return operation(s.Token)
	} // isolated fixtures
	candidates, err := s.Credentials.CandidatesFor(ctx, r.CreatorID, r.CodeProvider, policy)
	if err != nil {
		return err
	}
	for _, candidate := range candidates {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err = operation(candidate.Token)
		var ce *contract.Error
		authFailure := errors.As(err, &ce) && ce.Code == "GIT_AUTH_FAILED"
		if err == nil || authFailure {
			budget, stop := context.WithTimeout(ctx, 2*time.Second)
			s.Credentials.Report(budget, candidate, authFailure)
			stop()
		}
		if err == nil {
			return nil
		}
		if !errors.As(err, &ce) || (ce.Code != "GIT_AUTH_FAILED" && ce.Code != "GIT_ACCESS_DENIED" && ce.Code != "GIT_REPOSITORY_UNAVAILABLE" && ce.Code != "GIT_FETCH_FAILED" && ce.Code != "GIT_HYDRATION_FAILED") {
			return err
		}
	}
	return err
}

// defaultCodeProvider is the provider of repositories registered before providers were recorded.
const defaultCodeProvider = "github"

// DefaultCodeProvider is the code source of registrations that omit code_provider.
const DefaultCodeProvider = defaultCodeProvider

// fetchOptions uses the host pinned at registration; the source still supplies username and anonymous access.
func (s *Service) fetchOptions(r control.Repository, token string) gitstore.FetchOptions {
	provider := r.CodeProvider
	if provider == "" {
		provider = defaultCodeProvider
	}
	source, _ := codesources.Resolve(provider)
	host := r.CodeHost
	if host == "" {
		host = source.Host
	}
	var proxy []string
	if provider == "github" && s.githubProxy != nil {
		proxy = s.githubProxy()
	}
	return gitstore.FetchOptions{ProxyEnv: proxy, Snapshot: true, CheckGrowth: s.fetchGrowthCheck(r), Timeout: time.Duration(s.gitTimeoutMinutes(r)) * time.Minute, CredentialHelper: s.Helper, Token: token, Host: host, Username: source.Username, Anonymous: source.Anonymous, Branches: r.Policy.Branches, MinFreeBytes: s.MinFree}
}

// GitHubRetryDelay separates the two attempts of a GitHub Git operation.
var GitHubRetryDelay = 3 * time.Second

// retryGitHub retries a GitHub Git operation once after a short pause: from
// sites behind a shared exit, GitHub intermittently refuses (401) or drops
// Git requests, mostly anonymous ones. A credential is judged by the second
// attempt only, so one refusal never marks a good token invalid.
func (s *Service) retryGitHub(ctx context.Context, r control.Repository, operation func(string) error) func(string) error {
	if r.CodeProvider != "github" {
		return operation
	}
	return func(token string) error {
		err := operation(token)
		var ce *contract.Error
		if err == nil || !errors.As(err, &ce) || (ce.Code != "GIT_AUTH_FAILED" && ce.Code != "GIT_ACCESS_DENIED" && ce.Code != "GIT_REPOSITORY_UNAVAILABLE" && ce.Code != "GIT_FETCH_FAILED" && ce.Code != "GIT_HYDRATION_FAILED") {
			return err
		}
		slog.Info("github git operation failed; retrying once", "component", "git", "repo", r.Name, "code", ce.Code, "anonymous", token == "")
		select {
		case <-ctx.Done():
			return err
		case <-time.After(GitHubRetryDelay):
		}
		return operation(token)
	}
}

package service

import (
	"context"

	"time"

	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
)

// UseGitTimeoutDefault is wired before background workers and HTTP start.
func (s *Service) UseGitTimeoutDefault(read func() int) { s.gitTimeoutDefault = read }

// UseGitHubProxy supplies the proxy environment for GitHub Git commands
// (website setting; nil while off).
func (s *Service) UseGitHubProxy(read func() []string) {
	s.githubProxy = read
	if s.Credentials != nil {
		s.Credentials.GitHubProxy = read
	}
}

func (s *Service) gitTimeoutMinutes(r control.Repository) int {
	if r.GitTimeoutMinutes != 0 && control.ValidateGitTimeout(r.GitTimeoutMinutes) == nil {
		return r.GitTimeoutMinutes
	}
	if s.gitTimeoutDefault != nil {
		if n := s.gitTimeoutDefault(); n != 0 && control.ValidateGitTimeout(n) == nil {
			return n
		}
	}
	return 15
}

func gitJobBudget(minutes int, kind string) time.Duration {
	budget := time.Duration(minutes) * time.Minute
	if budget < 45*time.Minute {
		budget = 45 * time.Minute
	}
	if kind == "prepare" {
		budget *= 16
	}
	return budget
}

// jobGitContext lets each Git command of a background job take as long as the
// repository's Git timeout (minutes); queries keep the store's short default.
func jobGitContext(ctx context.Context, minutes int) context.Context {
	return gitstore.WithJobCommandTimeout(ctx, time.Duration(minutes)*time.Minute)
}

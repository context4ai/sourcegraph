package service

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
)

// defaultRepositoryBudget bounds a repository's active data (Git that current
// snapshots use and indexes of retained versions) unless set per repository.
const defaultRepositoryBudget int64 = 1 << 40

func appendUnique(values []string, value string) []string {
	for _, v := range values {
		if v == value {
			return values
		}
	}
	return append(values, value)
}

// Reader-prepared versions are kept for readerDays after their last request
// and are outside the policy's Count/Days window.
func retainedSnapshots(r control.Repository, versions []control.Version, heads map[string]string, now time.Time, readerDays int) []control.Version {
	mandatory := map[string]bool{}
	for _, sha := range r.PinnedCommits {
		mandatory[sha] = true
	}
	for _, sha := range heads {
		mandatory[sha] = true
	}
	// Ready heads answer branch requests while newer heads are indexed or
	// loading. Capacity eviction may still release them (protectedCommits
	// does not list them), so they never block a repository's budget.
	for _, sha := range r.ReadyCommits(now) {
		mandatory[sha] = true
	}
	for _, j := range r.Jobs {
		if j.State == "queued" || j.State == "running" {
			mandatory[j.Commit] = true
			mandatory[j.RequestedRevision] = true
		}
	}
	values := append([]control.Version(nil), versions...)
	stamp := func(v control.Version) time.Time {
		if !v.ObservedAt.IsZero() {
			return v.ObservedAt
		}
		return v.Time
	}
	sort.SliceStable(values, func(i, j int) bool { return stamp(values[i]).After(stamp(values[j])) })
	result := []control.Version{}
	seen := map[string]bool{}
	ordinary := 0
	for _, v := range values {
		if seen[v.Commit] {
			continue
		}
		seen[v.Commit] = true
		retain := mandatory[v.Commit]
		if !retain && v.IsReader() {
			retain = now.Sub(readerStamp(v)) < time.Duration(readerDays)*24*time.Hour
		} else if !retain {
			if r.Policy.Count > 0 {
				retain = ordinary < r.Policy.Count
			} else {
				retain = !stamp(v).Before(now.Add(-time.Duration(r.Policy.Days) * 24 * time.Hour))
			}
			if retain {
				ordinary++
			}
		}
		if retain {
			result = append(result, v)
		}
	}
	return result
}

// Workers own the repository preparation slot. The short query barrier drains
// readers of revoked versions. Git keeps every currently readable snapshot rooted
// while atomically replacing packs, so repacking does not block other repositories.
func (s *Service) collectRepositorySnapshots(ctx context.Context, name string) error {
	s.mu.Lock()
	r, err := s.DB.Get(ctx, name)
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if err = gitEpochChanged(ctx, r); err != nil {
		return err
	}
	for _, group := range r.WorkGroups() {
		state := r.Scope(group)
		if len(state.Versions) == 0 {
			continue
		}
		commits := make([]string, 0, len(state.Versions))
		for _, v := range state.Versions {
			commits = append(commits, v.Commit)
		}
		git, _, err := s.groupGit(ctx, r, group)
		if err != nil {
			return err
		}
		if err = git.RetainSnapshots(ctx, name, commits, func() error { return git.CheckFree(s.MinFree) }); err != nil {
			return err
		}
	}
	// Indexes of versions that just left retention go now rather than waiting
	// for the background round; a failure leaves them to that round.
	_, _ = s.reclaimRepository(ctx, name)
	return nil
}

// fetchGrowthBudget bounds one storage check during a Git fetch (a variable for tests).
var fetchGrowthBudget = 5 * time.Second

// fetchGrowthCheck returns the storage check a Git fetch runs before it starts
// and every second while it runs. The repository's active data is measured
// once, on the first call, against the in-flight ceiling (120% of the
// budget); later calls pass. While Git writes, only the global free-space
// guard applies (checked by the fetch itself): the shared volume's used space
// also moves with other instances and services, so it cannot measure one
// repository's growth. A first measurement that runs out of time is logged
// and skipped: an update must not stop because storage is slow, and the
// budget is enforced again at the job's safe points.
func (s *Service) fetchGrowthCheck(r control.Repository) func() error {
	var once sync.Once
	var result error
	return func() error {
		once.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), fetchGrowthBudget)
			defer cancel()
			started := time.Now()
			used, err := s.repositoryUsage(ctx, r)
			if errors.Is(err, context.DeadlineExceeded) {
				slog.Warn("repository storage check timed out", "repo", r.Name, "seconds", time.Since(started).Seconds())
				return
			}
			if err != nil {
				result = err
				return
			}
			if limit := repositoryBudget(r); used >= limit+limit/5 {
				result = contract.Fail("REPOSITORY_STORAGE_LIMIT", "This preparation exceeds the repository storage budget; older snapshots are released before the next attempt, or raise the budget.", 409)
			}
		})
		return result
	}
}

// checkRepositoryBudget guards Git and index I/O while a preparation runs. It
// never evicts (files are in use); it reclaims expired indexes once and refuses
// only above the in-flight ceiling, 120% of the budget. Eviction happens at safe
// points in ensureRepositoryBudget, which keeps steady-state usage under budget.
func (s *Service) checkRepositoryBudget(ctx context.Context, r control.Repository, extra ...string) error {
	limit := repositoryBudget(r)
	ceiling := limit + limit/5
	used, err := s.repositoryUsage(ctx, r, extra...)
	if err != nil {
		return err
	}
	if used >= ceiling {
		// Expired indexes count against the budget until collected. Callers run
		// inside this repository's job, so reclaim them first and measure again.
		if removed, err := s.reclaimRepository(ctx, r.Name); err == nil && removed > 0 {
			if used, err = s.repositoryUsage(ctx, r, extra...); err != nil {
				return err
			}
		}
	}
	if used >= ceiling {
		return contract.Fail("REPOSITORY_STORAGE_LIMIT", "This preparation exceeds the repository storage budget; older snapshots are released before the next attempt, or raise the budget.", 409)
	}
	return nil
}

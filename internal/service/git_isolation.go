package service

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
)

// isolateGit moves a repository to a new Git directory generation before a
// job writes, because the previous writer's work was still marked running and
// that writer may still be alive (paused Pod, hung NFS I/O). The new
// directory shares finished object files by hard link and gets refs and the
// shallow boundary from the database; the old one stays for readers and is
// removed after PackRetireDelay.
func (s *Service) isolateGit(ctx context.Context, name string, j control.Job) error {
	started := time.Now()
	r, err := s.DB.Get(ctx, name)
	if err != nil {
		return err
	}
	from := r.GitEpoch
	to, err := s.Git.CreateEpoch(name, from+1)
	if err != nil {
		return fmt.Errorf("reserve Git directory: %w", err)
	}
	packs, loose, missing := 0, 0, 0
	for _, group := range r.WorkGroups() {
		store := s.Git
		if group != "" {
			if store, err = s.Git.ForGroup(name, group); err != nil {
				return err
			}
		}
		var commits []string
		for _, v := range r.Scope(group).Versions {
			commits = append(commits, v.Commit)
		}
		res, err := store.Isolate(ctx, name, from, to, commits)
		if err != nil {
			slog.Error("git isolation failed", "component", "cluster", "repo", name, "job_id", j.ID, "group", group, "from_epoch", from, "to_epoch", to, "error", err)
			return err
		}
		packs, loose, missing = packs+res.Packs, loose+res.Loose, missing+len(res.Missing)
		if len(res.Missing) > 0 {
			slog.Warn("git isolation: retained commits unreadable; they are fetched again", "component", "cluster", "repo", name, "group", group, "missing", len(res.Missing))
		}
	}
	_, err = control.Mutate(ctx, s.DB, name, func(r *control.Repository) error {
		if _, err := r.Owned(j, s.now()); err != nil {
			return err
		}
		if r.GitEpoch != from {
			return fmt.Errorf("git directory generation changed meanwhile")
		}
		r.RetiredGitDirs = append(r.RetiredGitDirs, control.RetiredGitDir{Epoch: from, Retired: s.now()})
		r.GitEpoch = to
		r.GitWriter = "" // any earlier writer used the retired directory
		return nil
	})
	if err != nil {
		return err
	}
	// Reads move to the new generation: stop readers of the retired one.
	s.Git.CloseRepositoryReaders(name)
	slog.Info("git isolated after unconfirmed takeover", "component", "cluster", "repo", name, "job_id", j.ID, "previous_writer", j.TakeoverFrom, "from_epoch", from, "to_epoch", to, "packs_linked", packs, "loose_linked", loose, "missing_commits", missing, "duration_ms", time.Since(started).Milliseconds())
	return nil
}

// reapGitGenerations removes Git directory generations retired longer than
// PackRetireDelay, and replaced packs of the current generation. The caller
// holds the repository's write slot.
func (s *Service) reapGitGenerations(ctx context.Context, r control.Repository) {
	for _, group := range r.WorkGroups() {
		store := s.gitFor(r)
		if group != "" {
			var err error
			if store, err = store.ForGroup(r.Name, group); err != nil {
				continue
			}
		}
		if n, err := store.ReapRetiredPacks(ctx, r.Name); err != nil {
			slog.Warn("retired pack removal failed", "repo", r.Name, "group", group, "error", err)
		} else if n > 0 {
			slog.Info("retired packs removed", "repo", r.Name, "group", group, "packs", n)
		}
	}
	var due []int
	for _, d := range r.RetiredGitDirs {
		if s.now().Sub(d.Retired) >= PackRetireDelay && d.Epoch != r.GitEpoch {
			due = append(due, d.Epoch)
		}
	}
	if len(due) == 0 {
		return
	}
	base, err := gitstore.RepositoryBase(s.Root, r.Name)
	if err != nil {
		return
	}
	// Only the generations about to be removed: the current one keeps serving.
	s.Git.CloseGenerationReaders(r.Name, due)
	removed := map[int]bool{}
	for _, epoch := range due {
		var err error
		if epoch == 0 {
			// Generation 0 is the original layout directly under the base.
			for _, n := range []string{"bare.git", "groups", "fetch.lock"} {
				if e := os.RemoveAll(filepath.Join(base, n)); e != nil {
					err = e
				}
			}
		} else {
			err = os.RemoveAll(filepath.Join(base, fmt.Sprintf("git-%d", epoch)))
		}
		if err != nil {
			slog.Warn("retired Git directory removal failed", "repo", r.Name, "epoch", epoch, "error", err)
			continue
		}
		removed[epoch] = true
	}
	if len(removed) == 0 {
		return
	}
	_, err = control.Mutate(ctx, s.DB, r.Name, func(r *control.Repository) error {
		kept := r.RetiredGitDirs[:0]
		for _, d := range r.RetiredGitDirs {
			if !removed[d.Epoch] {
				kept = append(kept, d)
			}
		}
		r.RetiredGitDirs = kept
		return nil
	})
	if err == nil {
		slog.Info("retired Git directories removed", "repo", r.Name, "epochs", fmt.Sprint(due))
	}
}

type gitEpochKey struct{}

// withGitEpoch pins the Git directory generation a writer was cleared for
// (a job after its claim and isolation, or background maintenance after its
// mark). Git writes that re-read the repository check it, so a writer that
// resumes after a takeover never follows the repository into the
// generation the new owner isolated into.
func withGitEpoch(ctx context.Context, epoch int) context.Context {
	return context.WithValue(ctx, gitEpochKey{}, epoch)
}

func pinnedGitEpoch(ctx context.Context) (int, bool) {
	e, ok := ctx.Value(gitEpochKey{}).(int)
	return e, ok
}

// gitEpochChanged refuses Git writes when the repository moved to another
// generation than the one this writer was cleared for.
func gitEpochChanged(ctx context.Context, r control.Repository) error {
	if e, ok := pinnedGitEpoch(ctx); ok && e != r.GitEpoch {
		return contract.Fail("GIT_GENERATION_CHANGED", "The repository moved to a new Git directory; this writer stops.", 409)
	}
	return nil
}

// markGitWriter records this instance as the repository's Git writer for
// maintenance that may run outside a job (Git collection). It refuses while
// another instance's mark or running job (live or unconfirmed) remains; done
// clears the mark. The returned context pins the generation it was cleared for.
func (s *Service) markGitWriter(ctx context.Context, name string) (pinned context.Context, done func(), err error) {
	if s.authority == nil {
		return ctx, func() {}, nil
	}
	epoch := 0
	_, err = control.Mutate(ctx, s.DB, name, func(r *control.Repository) error {
		if err := gitEpochChanged(ctx, *r); err != nil {
			return err
		}
		// Another instance's mark, or a running job that is not ours (live or
		// never confirmed), means another writer may still use this directory.
		// Leave it to the next job, which isolates Git first.
		if r.GitWriter != "" && r.GitWriter != s.boot {
			return contract.Fail("REPOSITORY_BUSY", "Another instance may still write this repository's Git directory.", 409)
		}
		for _, j := range r.Jobs {
			if j.State == "running" && j.Owner != s.boot {
				return contract.Fail("REPOSITORY_BUSY", "Another instance may still write this repository's Git directory.", 409)
			}
		}
		r.GitWriter = s.boot
		epoch = r.GitEpoch
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return withGitEpoch(ctx, epoch), func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := control.Mutate(ctx, s.DB, name, func(r *control.Repository) error {
			if r.GitWriter == s.boot {
				r.GitWriter = ""
			}
			return nil
		}); err != nil {
			slog.Warn("git writer mark not cleared; the next job isolates Git", "repo", name, "error", err)
		}
	}, nil
}

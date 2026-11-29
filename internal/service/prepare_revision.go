package service

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/identity"
)

var prepareSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// PrepareRevision records durable intent only. Git and index I/O run in the worker.
func (s *Service) PrepareRevision(ctx context.Context, name, revision, group, key string) (control.Job, error) {
	return s.prepareRequest(ctx, name, revision, group, key, false)
}

// PrepareContent is PrepareRevision without building the index: the commit
// becomes readable (fetched; path-group contents downloaded). Like any
// on-demand snapshot it is not pinned and leaves by retention.
func (s *Service) PrepareContent(ctx context.Context, name, revision, group, key string) (control.Job, error) {
	return s.prepareRequest(ctx, name, revision, group, key, true)
}

func (s *Service) prepareRequest(ctx context.Context, name, revision, group, key string, contentOnly bool) (control.Job, error) {
	if identity.IsAnonymous(ctx) {
		return control.Job{}, contract.Fail("ACCESS_DENIED", "Index preparation requires authorization.", 403)
	}
	revision = strings.TrimPrefix(revision, "refs/heads/")
	action := ":prepare"
	if contentOnly {
		action = ":prepare-content"
	}
	k, err := requestKey(identity.Actor(ctx)+action, key)
	if err != nil {
		return control.Job{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var job control.Job
	var results []string
	_, err = control.Mutate(ctx, s.DB, name, func(r *control.Repository) error {
		results = nil
		if group != "" {
			if _, ok := r.GroupPaths(group); !ok {
				return contract.Fail("UNKNOWN_PATH_GROUP", "Choose a registered group.", 404)
			}
		}
		if _, e := prepareBranch(*r, revision, true); e != nil {
			return e
		}
		var e error
		now := time.Now().UTC()
		mode := "full"
		if contentOnly {
			mode = "content"
			job, e = r.QueueContentRequested(revision, group, k, digest([]string{revision, group, "content"}), identity.Actor(ctx), now)
		} else {
			job, e = r.QueueRequested("prepare", revision, group, k, digest([]string{revision, group}), identity.Actor(ctx), now)
		}
		if e == nil {
			results = append(results, noteManagerPrepare(r, identity.Actor(ctx), mode, group, revision, job, now))
		}
		return e
	})
	if err == nil && contentOnly {
		s.observeManagerContent(results)
	}
	return job, err
}

// Empty means discover the remote default, only when automatic default tracking is enabled.
func prepareBranch(r control.Repository, revision string, beforeSync bool) (string, error) {
	if prepareSHA.MatchString(revision) {
		return revision, nil
	}
	if revision == "" && r.Policy.DefaultBranch {
		if beforeSync {
			return "", nil
		}
		if r.DefaultBranch != "" {
			return r.DefaultBranch, nil
		}
		return "", contract.Fail("DEFAULT_BRANCH_NOT_OBSERVED", "Remote default branch could not be discovered.", 409)
	}
	branches := monitoredBranches(r)
	if revision == "" {
		var defaults []string
		for _, b := range branches {
			if b == "master" || b == "main" {
				defaults = append(defaults, b)
			}
		}
		if len(defaults) != 1 {
			return "", contract.Fail("DEFAULT_BRANCH_UNDETERMINED", "Choose a monitored branch: "+strings.Join(branches, ", "), 409)
		}
		return defaults[0], nil
	}
	for _, b := range branches {
		if revision == b {
			return b, nil
		}
	}
	// First sync discovers whether an explicitly requested branch is the remote default.
	if beforeSync && r.Policy.DefaultBranch && r.DefaultBranch == "" && (revision == "master" || revision == "main") {
		return revision, nil
	}
	return "", contract.Fail("REVISION_NOT_ELIGIBLE", "Choose a monitored branch or a full lowercase SHA.", 400)
}

func (s *Service) prepareRevision(ctx context.Context, r control.Repository, j control.Job) error {
	timeout := r.GitTimeoutMinutes
	groups := r.WorkGroups()
	if j.Group != "" {
		groups = []string{j.Group}
	}
	if len(groups) == 0 {
		return contract.Fail("UNKNOWN_PATH_GROUP", "No registered groups.", 409)
	}
	// A recovered job retains its pinned SHA; it never silently follows a moved branch.
	target := j.Commit
	if target == "" && prepareSHA.MatchString(j.RequestedRevision) {
		target = j.RequestedRevision
	}
	reader := j.Origin == control.OriginReader
	if reader {
		// A reader task never makes room by dropping indexes or ordinary
		// versions: only reader versions go, and a nearly full repository
		// refuses (REPOSITORY_STORAGE_BUSY).
		if err := s.readerBudget(ctx, r.Name); err != nil {
			return err
		}
		var err error
		if r, err = s.DB.Get(ctx, r.Name); err != nil {
			return err
		}
		r.GitTimeoutMinutes = timeout
	}
	observed := target != "" && !s.markStorage(r).StorageMissing
	for _, group := range groups {
		_, ok := r.ScopedVersion(group, target)
		observed = observed && ok
	}
	if !observed && prepareSHA.MatchString(target) {
		// Safe point before Git grows the repository: release old snapshots first.
		if !reader {
			if err := s.ensureRepositoryBudget(ctx, r.Name, 0); err != nil {
				return err
			}
		}
		for _, group := range groups {
			git, _, err := s.groupGit(ctx, r, group)
			if err != nil {
				return err
			}
			err = s.withGitCredential(ctx, r, func(token string) error {
				o := s.fetchOptions(r, token)
				o.Revision = target
				o.DefaultBranch = false
				return git.Fetch(ctx, r.Name, o)
			})
			if err != nil {
				if reader && failsReaderFetch(err) {
					s.noteFetchFailure(ctx, r.Name, target, err)
				}
				return err
			}
			commit, err := git.Snapshot(ctx, r.Name, target)
			if err != nil {
				if reader && failsReaderFetch(err) {
					s.noteFetchFailure(ctx, r.Name, target, err)
				}
				return err
			}
			// Making room may revoke the oldest snapshot, so hold the query lock.
			s.mu.Lock()
			r, err = s.mutateReleasing(ctx, r.Name, func(v *control.Repository) error {
				if _, err := v.Owned(j, s.now()); err != nil {
					return err
				}
				if v.StorageID != s.storageID() {
					v.Scopes = nil
					v.Versions = nil
					v.Heads = nil
					v.ReadyHeads = nil
				}
				state := v.Scope(group)
				if _, ok := v.ScopedVersion(group, target); !ok && reader {
					// A reader version takes room only from older reader versions.
					drop, wait, ok := readerRoom(*v, group, s.ReaderPrepare().Snapshots, s.now())
					if !ok {
						return readerFull(wait)
					}
					kept := state.Versions[:0:0]
					for _, version := range state.Versions {
						if !(version.IsReader() && drop[version.Commit]) {
							kept = append(kept, version)
						}
					}
					state.Versions = append(kept, control.Version{Commit: target, Time: commit.CommitterTime, ObservedAt: time.Now().UTC(), PreparedBy: control.PreparedByReader, ReaderAt: s.now()})
					v.NoteReaderEviction(len(drop), "quota", s.now())
				} else if !ok {
					trimmed, room := trimSnapshots(state.Versions, indexProtected(*v, s.now()), snapshotLimit-1)
					if !room {
						return contract.Fail("SNAPSHOT_LIMIT", "Protected snapshots (branch heads, pinned snapshots and active jobs) fill this path group; remove pins you no longer need.", 409)
					}
					// Versions over the cap are collected by the next daily Git rewrite.
					state.Versions = trimmed
					// An on-demand snapshot is ordinary: retention and eviction release it in order.
					state.Versions = append(state.Versions, control.Version{Commit: target, Time: commit.CommitterTime, ObservedAt: time.Now().UTC()})
				}
				v.StorageID = s.storageID()
				v.SetScope(group, state)
				return nil
			})
			s.mu.Unlock()
			if err != nil {
				return err
			}
		}
		r.GitTimeoutMinutes = timeout
		observed = true
	}
	if !observed {
		for _, group := range groups {
			part := j
			part.Group = group
			if err := s.sync(ctx, r, part); err != nil {
				return err
			}
			var err error
			r, err = s.DB.Get(ctx, r.Name)
			r.GitTimeoutMinutes = timeout
			if err != nil {
				return err
			}
		}
	}
	if target == "" {
		branch, err := prepareBranch(r, j.RequestedRevision, false)
		if err != nil {
			return err
		}
		target = r.Scope(groups[0]).Heads[branch]
	}
	if target == "" {
		return contract.Fail("REVISION_NOT_ELIGIBLE", "Requested head is not observed.", 404)
	}
	// Validate every group before publishing any index. All scopes use the same SHA.
	for _, group := range groups {
		if _, ok := r.ScopedVersion(group, target); !ok {
			return contract.Fail("REVISION_NOT_ELIGIBLE", "Commit is outside a selected group's synchronized retention window.", 404)
		}
	}
	_, err := control.Mutate(ctx, s.DB, r.Name, func(v *control.Repository) error {
		owned, e := v.Owned(j, s.now())
		if e != nil {
			return e
		}
		owned.Commit = target
		owned.Stage = "indexing"
		if j.ContentOnly {
			owned.Stage = "downloading"
		}
		if reader {
			touchReaderVersions(v, groups, target, s.now())
		} else {
			// A manager prepared the commit: its reader versions become ordinary.
			clearReaderMark(v, groups, target)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, group := range groups {
		part := j
		part.Group, part.Commit = group, target
		v, _ := r.ScopedVersion(group, target)
		if j.ContentOnly {
			// Full mode: the fetched commit is all there is to download.
			if r.EffectiveIndexMode() == control.IndexModeMonorepo && !versionContentReady(v) {
				// The same preconditions as build.
				current := s.markStorage(r)
				if current.StorageMissing {
					return contract.Fail("REPOSITORY_STORAGE_MISSING", "Synchronize the repository after changing storage.", 409)
				}
				if _, ok := current.ScopedVersion(group, target); !ok {
					return contract.Fail("REVISION_NOT_ELIGIBLE", "Commit is outside the current path group policy.", 404)
				}
				var git *gitstore.Store
				var paths []string
				var err error
				if reader {
					// readerBudget already ran; a reader never calls ensureRepositoryBudget.
					git, paths, err = s.groupGit(ctx, r, group)
				} else {
					git, paths, err = s.groupGitWithBudget(ctx, r, group, 0)
				}
				if err != nil {
					return err
				}
				if err := s.hydrate(ctx, r, part, git, paths); err != nil {
					return err
				}
			}
			continue
		}
		if v.Generation == 0 {
			if err := s.build(ctx, r, part); err != nil {
				return err
			}
		}
	}
	if reader {
		s.applyRetentionOnly(ctx, r.Name)
		return nil
	}
	s.applyRetention(ctx, r.Name)
	return nil
}

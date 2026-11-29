package service

import (
	"context"
	"sort"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
)

// Projection is read-only: physical generations always live in their own scope.
// A logical version is ready only when every configured group has the same SHA.
func projectRepository(r control.Repository) control.Repository {
	failures := make([]control.JobFailure, 0, len(r.JobFailures))
	for _, f := range r.JobFailures {
		if time.Since(f.Time) < control.JobFailureRetention {
			failures = append(failures, f)
		}
	}
	r.JobFailures = failures
	if r.CodeProvider == "" {
		r.CodeProvider = defaultCodeProvider
	}
	r.IndexMode = r.EffectiveIndexMode()
	r.Versions = append([]control.Version(nil), r.Versions...)
	for i := range r.Versions {
		r.Versions[i].Indexed = r.Versions[i].Generation != 0
	}
	copied := make(map[string]control.ScopeState, len(r.Scopes))
	for group, scope := range r.Scopes {
		scope.Versions = append([]control.Version(nil), scope.Versions...)
		for i := range scope.Versions {
			scope.Versions[i].Indexed = scope.Versions[i].Generation != 0
		}
		copied[group] = scope
	}
	r.Scopes = copied
	if r.IndexMode != control.IndexModeMonorepo {
		return r
	}
	r.Heads = map[string]string{}
	observed := map[string]time.Time{}
	versions := map[string]control.Version{}
	ready := map[string]int{}
	r.ObservedAt = time.Time{}
	r.LastIndexedAt = time.Time{}
	r.LastIndexDurationSeconds = 0
	for _, group := range r.PathGroups {
		scope := r.Scopes[group.Name]
		if scope.ObservedAt.After(r.ObservedAt) {
			r.ObservedAt = scope.ObservedAt
		}
		for branch, sha := range scope.Heads {
			if _, ok := observed[branch]; !ok || scope.ObservedAt.After(observed[branch]) {
				r.Heads[branch] = sha
				observed[branch] = scope.ObservedAt
			}
		}
		for _, v := range scope.Versions {
			merged, ok := versions[v.Commit]
			if !ok {
				merged = control.Version{Commit: v.Commit, Time: v.Time}
			}
			if v.Generation != 0 {
				ready[v.Commit]++
				merged.Generation = v.Generation
				merged.Files += v.Files
				merged.Shards += v.Shards
			}
			versions[v.Commit] = merged
		}
	}
	r.Versions = make([]control.Version, 0, len(versions))
	for sha, v := range versions {
		if ready[sha] != len(r.PathGroups) {
			v.Generation = 0
			v.Files = 0
			v.Shards = 0
		}
		v.Indexed = v.Generation != 0
		r.Versions = append(r.Versions, v)
	}
	sort.Slice(r.Versions, func(i, j int) bool {
		if r.Versions[i].Time.Equal(r.Versions[j].Time) {
			return r.Versions[i].Commit < r.Versions[j].Commit
		}
		return r.Versions[i].Time.After(r.Versions[j].Time)
	})
	return r
}

func (s *Service) QueueGroup(ctx context.Context, name, kind, commit, group, key string) (control.Job, error) {
	jobs, err := s.queueGroups(ctx, name, kind, commit, group, key, false)
	if err != nil {
		return control.Job{}, err
	}
	return jobs[0], nil
}

// Legacy full-repository requests retain the original single-job response.
func (s *Service) QueueSelection(ctx context.Context, name, kind, commit, group, key string) (any, error) {
	jobs, err := s.queueGroups(ctx, name, kind, commit, group, key, true)
	if err != nil {
		return nil, err
	}
	if len(jobs) == 1 {
		return jobs[0], nil
	}
	return map[string]any{"jobs": jobs, "status": "accepted"}, nil
}
func (s *Service) queueGroups(ctx context.Context, name, kind, commit, group, key string, all bool) ([]control.Job, error) {
	// content: make a full SHA readable (fetched, group contents downloaded)
	// without building its index.
	if kind != "sync" && kind != "index" && kind != "content" {
		return nil, contract.Fail("INVALID_ACTION", "Unknown preparation action.", 400)
	}
	k, err := requestKey(identity.Actor(ctx)+":"+kind, key)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var jobs []control.Job
	var results []string
	_, err = control.Mutate(ctx, s.DB, name, func(r *control.Repository) error {
		groups := []string{group}
		if group == "" && r.EffectiveIndexMode() == control.IndexModeMonorepo {
			if !all {
				return contract.Fail("GROUP_REQUIRED", "Select a registered path group.", 400)
			}
			groups = r.WorkGroups()
		}
		jobs, results = nil, nil     // CAS retries rebuild the response from the accepted state.
		queuedAt := time.Now().UTC() // one request queues all groups at the same instant
		for _, g := range groups {
			if _, ok := r.GroupPaths(g); !ok {
				return contract.Fail("UNKNOWN_PATH_GROUP", "Path group is not registered.", 404)
			}
			if (kind == "index" || kind == "content") && !prepareSHA.MatchString(commit) {
				return contract.Fail("INVALID_REVISION", "Use a full lowercase SHA.", 400)
			}
			groupKey := k
			body := digest([]string{kind, commit})
			if g != "" {
				groupKey = digest([]string{k, g})
				body = digest([]string{kind, commit, g})
			}
			queuedKind := kind
			if kind == "index" {
				queuedKind = "prepare"
			}
			var j control.Job
			var e error
			if kind == "content" {
				j, e = r.QueueContentRequested(commit, g, groupKey, body, identity.Actor(ctx), queuedAt)
			} else {
				j, e = r.QueueRequested(queuedKind, commit, g, groupKey, body, identity.Actor(ctx), queuedAt)
			}
			if e != nil {
				return e
			}
			if kind != "sync" {
				mode := "full"
				if kind == "content" {
					mode = "content"
				}
				results = append(results, noteManagerPrepare(r, identity.Actor(ctx), mode, g, commit, j, queuedAt))
			}
			jobs = append(jobs, j)
		}
		return nil
	})
	if err == nil && kind == "content" {
		s.observeManagerContent(results)
	}
	return jobs, err
}

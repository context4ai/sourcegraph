package service

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/context4ai/sourcegraph/internal/config"
	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/stagetime"
)

// Remote reads for clients that update knowledge without a checkout: a
// metadata-only diff, raw blobs (one or a batch), directory listings and an
// availability check for (commit, paths). They never run read plugins and
// keep the existing operations' behaviour unchanged.

// MaxDiffMetadata is the page limit of a metadata-only diff.
const MaxDiffMetadata = 1000

// versionContentReady: a version's contents are local. Records written before
// ContentReady existed count as ready once indexed (Generation != 0).
func versionContentReady(v control.Version) bool { return v.ContentReady || v.Generation != 0 }

// notReadyCode is the code for a commit whose trees or objects are not local
// in the selected scope: a path group's (monorepo) or the repository's.
func notReadyCode(r control.Repository) (string, string) {
	if r.EffectiveIndexMode() == control.IndexModeMonorepo {
		return "SCOPE_NOT_READY", "This path group's objects at the commit are not local yet; prepare the group or retry later."
	}
	return "CONTENT_NOT_READY", "The commit's objects are not local yet; prepare the commit or retry later."
}

// diffMetadata answers a NamesOnly diff: path, kind, object IDs and modes
// from `git diff-tree --raw`, no blob reads, no prepared contents required.
func (s *Service) diffMetadata(ctx context.Context, name string, q contract.DiffRequest) (out gitstore.Diff, err error) {
	start := time.Now()
	ctx = stagetime.Continue(ctx, start, "lock_wait")
	defer func() {
		failed, warned := outcome(err)
		s.metrics.Observe(name, "diff_metadata", start, failed, warned)
		s.logQuery(ctx, name, "diff_metadata", start, q, err)
	}()
	out = gitstore.Diff{Changes: []gitstore.Change{}}
	if q.Base == "" || q.Head == "" {
		return out, contract.Fail("INVALID_REVISION", "Diff requires explicit base and head.", 400)
	}
	if q.First < 1 || q.First > MaxDiffMetadata {
		return out, contract.Fail("INVALID_LIMIT", "Metadata diff limit must be in 1..1000.", 400)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	stagetime.Enter(ctx, "repository")
	r, err := s.Repo(ctx, name)
	if err != nil {
		return out, err
	}
	stagetime.Enter(ctx, "select")
	base, err := eligible(r, q.Base)
	if err != nil {
		return out, err
	}
	head, err := eligible(r, q.Head)
	if err != nil {
		return out, err
	}
	scopes, err := selectScopes(r, head.Commit, q.Paths)
	if err != nil {
		return out, err
	}
	if _, err = selectScopes(r, base.Commit, q.Paths); err != nil {
		return out, err
	}
	identity := digest([]any{"diff-metadata", name, base.Commit, head.Commit, q.Paths, r.PathGroups})
	last, err := decodeAggregateCursor(q.After, identity)
	if err != nil {
		return out, err
	}
	out.BaseCommit, out.HeadCommit = base.Commit, head.Commit
	found := last == ""
	var all []gitstore.Change
	for _, scope := range scopes {
		g, e := s.scopeStore(name, scope)
		if e != nil {
			return out, e
		}
		stagetime.Enter(ctx, "git_diff")
		if len(q.Paths) > 0 {
			presence, e := g.DiffPathStatus(ctx, name, base.Commit, head.Commit)
			if e != nil {
				return out, s.metadataError(ctx, r, g, name, e, base.Commit, head.Commit)
			}
			out.PathStatus = append(out.PathStatus, presence...)
		}
		changes, e := g.Changes(ctx, name, base.Commit, head.Commit)
		if e != nil {
			return out, s.metadataError(ctx, r, g, name, e, base.Commit, head.Commit)
		}
		for _, c := range changes {
			if c.Path == last {
				found = true
			}
			if c.Path > last {
				all = append(all, c)
			}
		}
	}
	if !found {
		return out, contract.Fail("INVALID_CURSOR", "Cursor entry is outside registered coverage.", 400)
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Path < all[j].Path })
	// Registered groups never overlap; keep one record per path regardless.
	unique := all[:0]
	for _, c := range all {
		if len(unique) == 0 || unique[len(unique)-1].Path != c.Path {
			unique = append(unique, c)
		}
	}
	all = unique
	if len(all) > q.First {
		out.HasMoreResults = true
		all = all[:q.First]
		out.NextCursor = encodeAggregateCursor(identity, all[len(all)-1].Path)
	}
	out.Changes = append(out.Changes, all...)
	return out, nil
}

// metadataError maps Git failures of a metadata diff: a commit missing from
// the scope's Git means the scope is not ready (retryable); an oversized diff
// asks for narrower paths; any other failure stays a server error.
func (s *Service) metadataError(ctx context.Context, r control.Repository, g *gitstore.Store, name string, err error, commits ...string) error {
	switch errorCode(err) {
	case "GIT_OUTPUT_LIMIT":
		return contract.Fail("DIFF_TOO_LARGE", "The change list exceeds 8 MiB of Git output (about 80,000 changes); compare narrower paths.", 422)
	case "REVISION_NOT_FOUND":
		return rawError(r, err)
	case "GIT_OPERATION_FAILED":
		// Trees come with their commits (blob:none clones): only a missing
		// commit means "not ready".
		for _, commit := range commits {
			if local, e := g.HasCommit(ctx, name, commit); e == nil && !local {
				code, message := notReadyCode(r)
				return &contract.Error{Code: code, Message: message, HTTPStatus: 409, Retryable: true}
			}
		}
	}
	return err
}

// MaxBlobsBytes bounds the content of one raw batch read.
const MaxBlobsBytes = 16 << 20

// rawSlots bounds concurrent raw reads per process: a response is held in
// memory until written, and http.TimeoutHandler buffers another copy (up to
// 2 x 16 MiB each).
const rawSlots = 8

// rawSlot admits one raw read (RawFile or RawFiles); the caller holds it
// until the response is written.
func (s *Service) rawSlot(ctx context.Context) (func(), error) {
	s.rawOnce.Do(func() { s.raw = make(chan struct{}, rawSlots) })
	select {
	case s.raw <- struct{}{}:
		return func() { <-s.raw }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// rawStore selects the store reading path at v: its registered path group
// must cover it, and a monorepo group must have its contents at v local.
func (s *Service) rawStore(name string, r control.Repository, v control.Version, path string) (*gitstore.Store, error) {
	if err := gitstore.ValidatePath(path, false); err != nil {
		return nil, err
	}
	if r.EffectiveIndexMode() != control.IndexModeMonorepo {
		return s.scopeStore(name, selectedScope{version: v, gitEpoch: r.GitEpoch})
	}
	// The group covering the path; contents, not an index, are required.
	scope, err := registeredScope(r, v.Commit, path)
	if err != nil {
		return nil, err
	}
	if !versionContentReady(scope.version) {
		return nil, &contract.Error{Code: "CONTENT_NOT_READY", Message: "Prepare this path group at the commit before reading it.", HTTPStatus: 409, Retryable: true}
	}
	return s.scopeStore(name, scope)
}

// rawRepository is the repository record for raw reads at revision. Link
// manifests are not loaded: these reads never follow links, so coverage is
// the registered path groups only.
func (s *Service) rawRepository(ctx context.Context, name, revision string) (control.Repository, control.Version, error) {
	stagetime.Enter(ctx, "repository")
	r, err := s.Repo(ctx, name)
	if err != nil {
		return r, control.Version{}, err
	}
	stagetime.Enter(ctx, "select")
	v, err := eligible(r, revision)
	return r, v, err
}

// rawError maps a commit missing from local Git to "not ready" (retryable).
func rawError(r control.Repository, err error) error {
	var ce *contract.Error
	if errors.As(err, &ce) && ce.Code == "REVISION_NOT_FOUND" {
		code, message := notReadyCode(r)
		return &contract.Error{Code: code, Message: message, HTTPStatus: 409, Retryable: true}
	}
	return err
}

// rawLimit is the configured size limit, or the default when unset.
func rawLimit(max int64) int64 {
	if max <= 0 {
		return config.DefaultMaxBlobBytes
	}
	return max
}

// RawFile reads one file's raw bytes (see gitstore.RawFile); max is the
// configured size limit. It waits for a raw read slot (counted in its time);
// on success the caller holds the slot until the bytes are written and then
// calls release. release is never nil.
func (s *Service) RawFile(ctx context.Context, name string, q contract.BlobRequest, max int64) (f gitstore.RawFile, release func(), err error) {
	start := time.Now()
	ctx = stagetime.Continue(ctx, start, "raw_slot")
	release = func() {}
	defer func() {
		failed, warned := outcome(err)
		s.metrics.Observe(name, "blob", start, failed, warned)
		s.logQuery(ctx, name, "blob", start, q, err)
	}()
	free, err := s.rawSlot(ctx)
	if err != nil {
		return f, release, err
	}
	defer func() {
		if err != nil {
			free()
		} else {
			release = free
		}
	}()
	stagetime.Enter(ctx, "lock_wait")
	max = rawLimit(max)
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, v, err := s.rawRepository(ctx, name, q.Revision)
	if err != nil {
		return f, release, err
	}
	g, err := s.rawStore(name, r, v, q.Path)
	if err != nil {
		return f, release, err
	}
	f, err = g.RawFile(ctx, name, v.Commit, q.Path, max, max)
	return f, release, rawError(r, err)
}

// RawItem is one file of a raw batch: its bytes, or its error.
type RawItem struct {
	gitstore.RawFile
	Err *contract.Error
}

// RawFiles reads files' raw bytes at one commit: per-path errors stay with
// their item; a file above max is FILE_TOO_LARGE, one that no longer fits in
// MaxBlobsBytes READ_BUDGET_EXCEEDED. The slot and release work as in RawFile.
func (s *Service) RawFiles(ctx context.Context, name string, q contract.BlobsRequest, max int64) (commit string, items []RawItem, release func(), err error) {
	start := time.Now()
	ctx = stagetime.Continue(ctx, start, "raw_slot")
	release = func() {}
	failedItems := 0
	defer func() {
		failed, warned := outcome(err)
		s.metrics.Observe(name, "blobs", start, failed, warned)
		var problem error = err
		for _, it := range items {
			if it.Err != nil && problem == nil {
				problem = it.Err
			}
		}
		s.logQuery(ctx, name, "blobs", start, map[string]any{"revision": q.Revision, "paths": len(q.Paths), "failed": failedItems}, problem)
	}()
	if len(q.Paths) < 1 || len(q.Paths) > contract.MaxBlobsPaths {
		return "", nil, release, contract.Fail("INVALID_READ_ITEMS", "Request 1..100 paths in a batch.", 400)
	}
	free, err := s.rawSlot(ctx)
	if err != nil {
		return "", nil, release, err
	}
	defer func() {
		if err != nil {
			free()
		} else {
			release = free
		}
	}()
	stagetime.Enter(ctx, "lock_wait")
	max = rawLimit(max)
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, v, err := s.rawRepository(ctx, name, q.Revision)
	if err != nil {
		return "", nil, release, err
	}
	remaining := int64(MaxBlobsBytes)
	for _, path := range q.Paths {
		if err = ctx.Err(); err != nil {
			return "", nil, release, err
		}
		item := RawItem{RawFile: gitstore.RawFile{Path: path, Commit: v.Commit}}
		g, e := s.rawStore(name, r, v, path)
		if e == nil {
			item.RawFile, e = g.RawFile(ctx, name, v.Commit, path, max, remaining)
			e = rawError(r, e)
		}
		if e != nil {
			if ctx.Err() != nil {
				return "", nil, release, ctx.Err()
			}
			var ce *contract.Error
			if !errors.As(e, &ce) {
				return "", nil, release, e
			}
			item.RawFile = gitstore.RawFile{Path: path, Commit: v.Commit}
			item.Err = ce
			failedItems++
		}
		remaining -= int64(len(item.Data))
		items = append(items, item)
	}
	return v.Commit, items, release, nil
}

// PathAvailability is one requested path at a commit. Group is the path group
// covering it (monorepo); Covered reports a registered path group (always
// true in full mode); ContentReady that its files at the commit are local;
// IndexReady that its index at the commit is built.
type PathAvailability struct {
	Path         string
	Group        string `json:",omitempty"`
	Covered      bool
	ContentReady bool
	IndexReady   bool
}

// ScopeAvailability answers whether paths can be read at a commit, with the
// same meaning as availability's versions: Observed is the commit within
// the readable set. It reports facts only, no time estimates.
type ScopeAvailability struct {
	Repository   string
	IndexMode    string
	CodeProvider string
	CodeHost     string
	Commit       string `json:",omitempty"`
	Observed     bool
	// ContentReady and IndexReady hold for every covered requested path, or
	// for every registered group when no paths are given; false when nothing
	// is covered (or a monorepo has no groups).
	ContentReady         bool
	IndexReady           bool
	Paths                []PathAvailability
	QueuedJobs           int
	RunningJobs          int
	GroupQueuedJobs      map[string]int `json:",omitempty"`
	PreviousIndexSeconds float64        `json:",omitempty"`
	PreviousSyncSeconds  float64        `json:",omitempty"`
}

// ScopeAvailability checks (commit, paths) without reading files.
func (s *Service) ScopeAvailability(ctx context.Context, name string, q contract.ScopeAvailabilityRequest) (out ScopeAvailability, err error) {
	start := time.Now()
	ctx = stagetime.Continue(ctx, start, "lock_wait")
	defer func() {
		failed, warned := outcome(err)
		s.metrics.Observe(name, "scope_availability", start, failed, warned)
		s.logQuery(ctx, name, "scope_availability", start, q, err)
	}()
	if len(q.Paths) > contract.MaxBlobsPaths {
		return out, contract.Fail("INVALID_PATHS", "Ask about at most 100 paths.", 400)
	}
	for _, p := range q.Paths {
		if err = gitstore.ValidatePath(p, true); err != nil {
			return out, err
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	stagetime.Enter(ctx, "repository")
	r, err := s.Repo(ctx, name)
	if err != nil {
		return out, err
	}
	out = ScopeAvailability{Repository: r.Name, IndexMode: r.EffectiveIndexMode(), CodeProvider: r.CodeProvider, CodeHost: r.CodeHost, Paths: []PathAvailability{}}
	for _, j := range r.Jobs {
		switch j.State {
		case "queued":
			out.QueuedJobs++
			if j.Group != "" {
				if out.GroupQueuedJobs == nil {
					out.GroupQueuedJobs = map[string]int{}
				}
				out.GroupQueuedJobs[j.Group]++
			}
		case "running":
			out.RunningJobs++
		case "succeeded":
			if j.Kind == "sync" && j.DurationSeconds > 0 && !j.NoChanges {
				out.PreviousSyncSeconds = j.DurationSeconds // jobs are kept in order
			}
		}
	}
	out.PreviousIndexSeconds = r.LastIndexDurationSeconds
	// Coverage is static: registered path groups (monorepo), everything (full).
	monorepo := r.EffectiveIndexMode() == control.IndexModeMonorepo
	for _, p := range q.Paths {
		item := PathAvailability{Path: p, Covered: !monorepo}
		if monorepo {
			if group, ok := registeredGroup(r, p); ok {
				item.Group, item.Covered = group.Name, true
			}
		}
		out.Paths = append(out.Paths, item)
	}
	stagetime.Enter(ctx, "select")
	v, err := eligible(r, q.Revision)
	if errorCode(err) == "REVISION_NOT_ELIGIBLE" {
		// Not observed: a fact, not a failure.
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Commit, out.Observed = v.Commit, true
	if !monorepo {
		stagetime.Enter(ctx, "git_open")
		local, err := s.Git.AtEpoch(r.GitEpoch).HasCommit(ctx, name, v.Commit)
		if err != nil {
			return out, err
		}
		out.ContentReady, out.IndexReady = local, v.Generation != 0
		for i := range out.Paths {
			out.Paths[i].ContentReady, out.Paths[i].IndexReady = out.ContentReady, out.IndexReady
		}
		return out, nil
	}
	ready := func(group string) (content, index bool) {
		gv, ok := r.ScopedVersion(group, v.Commit)
		if state := r.Scope(group); state.LastIndexDurationSeconds > 0 {
			out.PreviousIndexSeconds = max(out.PreviousIndexSeconds, state.LastIndexDurationSeconds)
		}
		return ok && versionContentReady(gv), ok && gv.Generation != 0
	}
	// The top level holds for every covered path; without paths, for every
	// registered group. Nothing covered (or no groups) is not ready.
	covered := 0
	out.ContentReady, out.IndexReady = true, true
	for i, item := range out.Paths {
		if !item.Covered {
			continue
		}
		covered++
		out.Paths[i].ContentReady, out.Paths[i].IndexReady = ready(item.Group)
		out.ContentReady = out.ContentReady && out.Paths[i].ContentReady
		out.IndexReady = out.IndexReady && out.Paths[i].IndexReady
	}
	if len(q.Paths) == 0 {
		for _, group := range r.PathGroups {
			covered++
			content, index := ready(group.Name)
			out.ContentReady, out.IndexReady = out.ContentReady && content, out.IndexReady && index
		}
	}
	if covered == 0 {
		out.ContentReady, out.IndexReady = false, false
	}
	return out, nil
}

// DirectoryPage is one page of a recursive directory listing.
type DirectoryPage struct {
	Commit         string
	Path           string
	Directories    []string
	NextCursor     string `json:",omitempty"`
	HasMoreResults bool
}

// MaxDirectoriesPage bounds one page of a directory listing.
const MaxDirectoriesPage = 1000

// Directories lists every directory below q.Path at a commit (see
// gitstore.Directories), paged in byte order. The path must lie within a
// registered path group (monorepo); only trees are needed, not contents.
func (s *Service) Directories(ctx context.Context, name string, q contract.DirectoriesRequest) (out DirectoryPage, err error) {
	start := time.Now()
	ctx = stagetime.Continue(ctx, start, "lock_wait")
	defer func() {
		failed, warned := outcome(err)
		s.metrics.Observe(name, "directories", start, failed, warned)
		s.logQuery(ctx, name, "directories", start, q, err)
	}()
	out = DirectoryPage{Path: q.Path, Directories: []string{}}
	if q.First < 1 || q.First > MaxDirectoriesPage {
		return out, contract.Fail("INVALID_LIMIT", "Directory page size must be in 1..1000.", 400)
	}
	if err = gitstore.ValidatePath(q.Path, true); err != nil {
		return out, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, v, err := s.rawRepository(ctx, name, q.Revision)
	if err != nil {
		return out, err
	}
	out.Commit = v.Commit
	var g *gitstore.Store
	if r.EffectiveIndexMode() == control.IndexModeFull {
		g, err = s.scopeStore(name, selectedScope{version: v, gitEpoch: r.GitEpoch})
	} else {
		var scope selectedScope
		if scope, err = registeredScope(r, v.Commit, q.Path); err == nil {
			g, err = s.scopeStore(name, scope)
		}
	}
	if err != nil {
		return out, err
	}
	identity := digest([]any{"directories", name, v.Commit, q.Path, r.PathGroups})
	last, err := decodeAggregateCursor(q.After, identity)
	if err != nil {
		return out, err
	}
	dirs, err := g.Directories(ctx, name, v.Commit, q.Path)
	if err != nil {
		return out, rawError(r, err)
	}
	i := sort.SearchStrings(dirs, last)
	if last != "" {
		if i >= len(dirs) || dirs[i] != last {
			return out, contract.Fail("INVALID_CURSOR", "Cursor entry does not exist.", 400)
		}
		i++
	}
	end := min(len(dirs), i+q.First)
	out.Directories = append(out.Directories, dirs[i:end]...)
	if end < len(dirs) {
		out.HasMoreResults = true
		out.NextCursor = encodeAggregateCursor(identity, dirs[end-1])
	}
	return out, nil
}

// registeredGroup is the registered path group containing path; groups
// never overlap, so it is unique. Link expansions are not coverage here.
func registeredGroup(r control.Repository, path string) (control.PathGroup, bool) {
	for _, group := range r.PathGroups {
		for _, p := range group.Paths {
			if control.PathContains(p, path) {
				return group, true
			}
		}
	}
	return control.PathGroup{}, false
}

// registeredScope is registeredGroup at commit, which it must have
// synchronized; reads through it see the group's registered paths only.
func registeredScope(r control.Repository, commit, path string) (selectedScope, error) {
	group, ok := registeredGroup(r, path)
	if !ok {
		return selectedScope{}, contract.Fail("PATH_NOT_REGISTERED", "Path is outside registered coverage: "+path, 400)
	}
	gv, ok := r.ScopedVersion(group.Name, commit)
	if !ok {
		return selectedScope{}, &contract.Error{Code: "SCOPE_NOT_READY", Message: groupLabel(group.Name) + " has not synchronized commit " + commit + "; synchronize that group first.", HTTPStatus: 409, Retryable: true}
	}
	// Without a loaded manifest the store keeps to the registered paths.
	gv.Links, gv.LinkUnavailable = nil, false
	return selectedScope{name: group.Name, paths: group.Paths, version: gv, gitEpoch: r.GitEpoch}, nil
}

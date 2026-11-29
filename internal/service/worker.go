package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/indexer"
	"github.com/context4ai/sourcegraph/internal/zoektclient"
)

// Run owns one automatic worker, one manual worker and an independent scanner.
// Durable repository queues remain bounded; no work goroutine waits on a busy
// repository, and shutdown waits for both executors to release their leases.
func (s *Service) Run(ctx context.Context) {
	var workers sync.WaitGroup
	s.diskSignal()
	workers.Add(1)
	go func() { defer workers.Done(); s.runPlugins(ctx) }()
	workers.Add(1)
	go func() { defer workers.Done(); s.runDiskUsage(ctx) }()
	for _, source := range []string{control.SourceAutomatic, control.SourceManual} {
		workers.Add(1)
		go func(source string) { defer workers.Done(); s.runWorker(ctx, source) }(source)
	}
	defer workers.Wait()
	s.scan(ctx)
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.scan(ctx)
			// Collection reports its own outcome through IndexCollection and logs.
			budget, stop := context.WithTimeout(ctx, 30*time.Second)
			_, _ = s.Collect(budget)
			stop()
			// Git collection of large repositories outlasts the index round's
			// budget; it runs on its own, one pass at a time, until shutdown.
			if s.gitReclaimRunning.CompareAndSwap(false, true) {
				workers.Add(1)
				go func() {
					defer workers.Done()
					defer s.gitReclaimRunning.Store(false)
					s.collectPendingGit(ctx)
				}()
			}
		}
	}
}

func (s *Service) runWorker(ctx context.Context, source string) {
	after := ""
	for ctx.Err() == nil {
		worked := false
		if !s.StorageSettings().CleanupPending {
			rows, err := s.DB.List(ctx, after, 100)
			if err == nil {
				for _, r := range rows {
					after = r.ID
					if !s.canWrite(r.ID) {
						continue
					}
					// Finish the bounded head pipeline before moving to the next repository.
					for count := 0; count < 9 && ctx.Err() == nil; count++ {
						if !s.runNext(ctx, r.Name, source, s.prepare) {
							break
						}
						worked = true
					}
				}
				if len(rows) == 100 {
					continue
				}
			}
		}
		after = ""
		if worked {
			continue
		}
		timer := time.NewTimer(3 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// The local slot protects shared Git snapshot refs even when a cancelled job
// loses its durable lease. The database CAS additionally rejects live owners.
func (s *Service) acquireRepository(name string) (func(), bool) {
	if !s.preparation.TryRLock() {
		return nil, false
	}
	s.repositoryWorkMu.Lock()
	if s.repositoryWork[name] {
		s.repositoryWorkMu.Unlock()
		s.preparation.RUnlock()
		return nil, false
	}
	if s.repositoryWork == nil {
		s.repositoryWork = map[string]bool{}
	}
	s.repositoryWork[name] = true
	s.repositoryWorkMu.Unlock()
	return func() {
		s.repositoryWorkMu.Lock()
		delete(s.repositoryWork, name)
		s.repositoryWorkMu.Unlock()
		s.preparation.RUnlock()
	}, true
}

type preparationFunc func(context.Context, control.Repository, control.Job) error

func (s *Service) runNext(ctx context.Context, name, source string, prepare preparationFunc) bool {
	release, ok := s.acquireRepository(name)
	if !ok {
		return false
	}
	defer release()
	if s.StorageSettings().CleanupPending || ctx.Err() != nil {
		return false
	}
	var job control.Job
	claimed := false
	_, err := control.Mutate(ctx, s.DB, name, func(r *control.Repository) error {
		if !s.canWrite(r.ID) {
			return errNoScheduledWork
		}
		exhausted := false
		for _, pending := range r.Jobs {
			if pending.EffectiveSource() == source && pending.Attempt >= pending.MaxAttempts() && (pending.State == "queued" || (pending.State == "running" && !s.now().Before(pending.LeaseUntil))) {
				exhausted = true
			}
		}
		job, claimed = r.ClaimSource(s.boot, source, s.now())
		if !claimed && !exhausted {
			return errNoScheduledWork
		}
		return nil
	})
	if err != nil || !claimed {
		return false
	}
	s.executeClaimed(ctx, name, job, prepare)
	return true
}

func (s *Service) execute(parent context.Context, name string, j control.Job) {
	release, ok := s.acquireRepository(name)
	if !ok {
		return
	}
	defer release()
	s.executeClaimed(parent, name, j, s.prepare)
}

func (s *Service) prepare(ctx context.Context, r control.Repository, j control.Job) error {
	if j.Kind == "prepare" || j.Kind == "index" {
		// Finish Git collection that an interrupted run committed before adding objects.
		s.finishGitReclaim(ctx, r)
	}
	if j.Kind == "prepare" {
		return s.prepareRevision(ctx, r, j)
	}
	if j.Kind == "sync" {
		if err := s.sync(ctx, r, j); err != nil {
			return err
		}
		// After sync has released the service lock.
		if j.Group != "" {
			s.hydrateNewHeads(ctx, r.Name, j)
		}
		return s.collectRepositorySnapshots(ctx, r.Name)
	}
	if j.Kind == "index" {
		r = s.markStorage(r)
		logIndexStart(r, j)
		if v, ok := r.ScopedVersion(j.Group, j.Commit); ok && v.Generation != 0 {
			return nil
		}
		if err := s.build(ctx, r, j); err != nil {
			return err
		}
		s.clearReaderVersion(ctx, r.Name, j.Group, j.Commit)
		// A build may end above budget (only 120% is enforced while it runs).
		s.applyRetention(ctx, r.Name)
		return nil
	}
	return errors.New("unsupported preparation")
}

func (s *Service) executeClaimed(parent context.Context, name string, j control.Job, prepare preparationFunc) {
	if s.StorageSettings().CleanupPending {
		return
	}
	budget := 60 * time.Minute
	if j.Kind == "prepare" {
		budget = 16 * 60 * time.Minute
	} // up to 16 sequential path groups
	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()
	s.repositoryWorkMu.Lock()
	if s.jobCancels == nil {
		s.jobCancels = map[string]context.CancelFunc{}
	}
	s.jobCancels[j.ID] = cancel
	s.repositoryWorkMu.Unlock()
	defer func() { s.repositoryWorkMu.Lock(); delete(s.jobCancels, j.ID); s.repositoryWorkMu.Unlock() }()
	defer s.trackWork(name, cancel)()
	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		s.keepLease(ctx, cancel, name, j)
	}()

	// timedOut: the job's own time budget ran out. A deadline of some inner
	// call (database, HTTP) is a failure of that call, not a job timeout.
	timedOut := false
	peak := &gitstore.Peak{}
	r, e := s.DB.Get(ctx, name)
	if e == nil {
		if _, e = r.Owned(j, s.now()); e == nil && j.TakeoverFrom != "" && s.authority != nil {
			// The previous writer may still be running: write elsewhere.
			if e = s.isolateGit(ctx, name, j); e == nil {
				r, e = s.DB.Get(ctx, name)
			}
		}
		if e == nil {
			// Resolve inheritance once. Every Git stage of this job uses this snapshot.
			r.GitTimeoutMinutes = s.gitTimeoutMinutes(r)
			// Each Git command of the job may take as long as the repository's
			// Git timeout; queries keep their short per-command limit.
			work, stop := context.WithTimeout(gitstore.WithPeak(jobGitContext(withGitEpoch(ctx, r.GitEpoch), r.GitTimeoutMinutes), peak), gitJobBudget(r.GitTimeoutMinutes, j.Kind))
			e = prepare(work, r, j)
			if work.Err() != nil {
				e = work.Err()
				timedOut = errors.Is(e, context.DeadlineExceeded)
			}
			stop()
		}
	}
	if ctx.Err() != nil {
		e = ctx.Err()
		timedOut = timedOut || errors.Is(e, context.DeadlineExceeded)
	}
	defer func() { cancel(); <-renewDone }()
	if s.interruptedByCoordination(name) || parent.Err() != nil {
		release, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_, _ = control.Mutate(release, s.DB, name, func(r *control.Repository) error { return r.Release(j, s.now()) })
		return
	}
	finish, stop := context.WithTimeout(context.Background(), 25*time.Second)
	defer stop()
	code := ""
	if e != nil {
		code = "PREPARATION_FAILED"
		var problem *contract.Error
		if errors.As(e, &problem) && problem.Code != "" {
			// Persist only the structured public code, never transport errors,
			// repository output or credential-bearing diagnostic text.
			code = problem.Code
		} else if timedOut {
			code = "PREPARATION_TIMEOUT"
		}
		if code == "PREPARATION_FAILED" || code == "PREPARATION_TIMEOUT" {
			logPreparationCause(name, j, e)
		}
	}
	var completed control.Job
	finishErr := retryJobCompletion(finish, func(attempt context.Context) error {
		_, err := control.Mutate(attempt, s.DB, name, func(r *control.Repository) error {
			for _, existing := range r.Jobs {
				if existing.ID == j.ID && existing.Owner == j.Owner && existing.Fence == j.Fence && (existing.State == "succeeded" || existing.State == "failed") {
					completed = existing
					return errCompletionRecorded
				}
			}
			now := s.now()
			if err := r.Complete(j, code, now); err != nil {
				return err
			}
			for i := range r.Jobs {
				if r.Jobs[i].ID == j.ID {
					r.Jobs[i].PeakMemoryBytes = peak.Bytes()
					completed = r.Jobs[i]
					break
				}
			}
			if code == "" {
				r.DiskUsagePending = true
			}
			s.queueHeads(r, j.EffectiveSource(), now)
			r.Prune(now)
			return nil
		})
		if errors.Is(err, errCompletionRecorded) {
			return nil
		}
		return err
	})
	if finishErr != nil {
		logJobWriteFailure(name, j.ID, finishErr)
	} else {
		logJobCompletion(name, completed)
		if completed.ContentOnly && completed.State == "failed" {
			origin := PrepareManager
			if completed.Origin == control.OriginReader {
				origin = PrepareReader
			}
			s.metrics.ObserveCount("prepare_content", origin+"/failed")
		}
	}
	if code == "" && finishErr == nil {
		s.wakeDiskUsage()
		s.wakePlugins(name, j.Commit)
	}
}
func (s *Service) sync(ctx context.Context, r control.Repository, j control.Job) error {
	git, _, err := s.groupGit(ctx, r, j.Group)
	if err != nil {
		return err
	}
	// Safe point before Git grows the repository: release old snapshots first.
	if err = s.ensureRepositoryBudget(ctx, r.Name, 0); err != nil {
		return err
	}
	// Eviction may have revoked versions; build on the stored state, never on the
	// job's earlier copy, while keeping this task's resolved timeout.
	timeout := r.GitTimeoutMinutes
	if r, err = s.DB.Get(ctx, r.Name); err != nil {
		return err
	}
	r.GitTimeoutMinutes = timeout
	// The first fetch of a repository is a full clone: a heavy operation.
	if st := r.Scope(j.Group); st.ObservedAt.IsZero() && len(st.Versions) == 0 {
		release, err := s.heavyGit(ctx, "first clone "+r.Name)
		if err != nil {
			return err
		}
		defer release()
	}
	var defaultBranch string
	e := s.withGitCredential(ctx, r, func(token string) error {
		var err error
		o := s.fetchOptions(r, token)
		o.DefaultBranch = r.Policy.DefaultBranch
		defaultBranch, err = git.FetchSelection(ctx, r.Name, o)
		return err
	})
	if e != nil {
		return e
	}
	branches := append([]string(nil), r.Policy.Branches...)
	if defaultBranch != "" {
		found := false
		for _, b := range branches {
			if b == defaultBranch {
				found = true
			}
		}
		if !found {
			branches = append(branches, defaultBranch)
		}
	}
	heads := map[string]string{}
	versions := append([]control.Version(nil), r.Scope(j.Group).Versions...)
	if r.StorageID != s.storageID() {
		versions = nil
	}
	for _, b := range branches {
		v, e := git.Snapshot(ctx, r.Name, "refs/heads/"+b)
		if e != nil {
			return e
		}
		heads[b] = v.SHA
		found := false
		for i := range versions {
			if versions[i].Commit == v.SHA {
				// Observed by synchronization: a reader version becomes ordinary.
				versions[i].PreparedBy, versions[i].ReaderAt = "", time.Time{}
				found = true
				break
			}
		}
		if !found {
			versions = append(versions, control.Version{Commit: v.SHA, Time: v.CommitterTime, ObservedAt: time.Now().UTC()})
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, e = s.mutateReleasing(ctx, r.Name, func(v *control.Repository) error {
		owned, e := v.Owned(j, s.now())
		if e != nil {
			return e
		}
		owned.NoChanges = v.StorageID == s.storageID() && v.SyncUnchanged(j.Group, heads)
		sameStorage := v.StorageID == s.storageID()
		if !sameStorage {
			// Indexes of another storage directory cannot answer anything.
			v.ReadyHeads = nil
		}
		if v.StorageID != s.storageID() {
			// The first synchronized scope in a new storage directory invalidates
			// every old scope so remaining groups cannot advertise stale shards.
			v.Scopes = nil
		}
		v.StorageID = s.storageID()
		v.DefaultBranch = defaultBranch
		// Remember fully indexed heads before they move, so branch requests
		// keep an answer while the new heads are indexed.
		if sameStorage {
			noteReadyHeads(v)
		}
		state := v.Scope(j.Group)
		state.ObservedAt = time.Now().UTC()
		state.Heads = heads
		// Preserve already published baselines when adopting snapshot retention.
		if !v.SnapshotStorage {
			for _, group := range v.WorkGroups() {
				for _, old := range v.Scope(group).Versions {
					if old.Generation != 0 {
						v.PinnedCommits = appendUnique(v.PinnedCommits, old.Commit)
					}
				}
			}
			v.SnapshotStorage = true
		}
		previous := state.Versions
		// A reader request may have renewed a reader version while Git
		// fetched: keep the newer ReaderAt of the stored record.
		renewed := map[string]time.Time{}
		for _, old := range previous {
			if old.IsReader() {
				renewed[old.Commit] = old.ReaderAt
			}
		}
		for i := range versions {
			if at, ok := renewed[versions[i].Commit]; ok && versions[i].IsReader() && at.After(versions[i].ReaderAt) {
				versions[i].ReaderAt = at
			}
		}
		state.Versions = retainedSnapshots(*v, versions, heads, time.Now().UTC(), s.ReaderPrepare().RetentionDays)
		protected := indexProtected(*v, time.Now().UTC())
		for _, sha := range heads {
			protected[sha] = true
		}
		var room bool
		if state.Versions, room = trimSnapshots(state.Versions, protected, snapshotLimit); !room {
			return contract.Fail("SNAPSHOT_LIMIT", "Protected snapshots (branch heads, pinned snapshots and active jobs) fill this path group; remove pins you no longer need.", 409)
		}
		// Versions leaving by retention are collected by the daily Git rewrite;
		// no immediate rewrite is forced (see RetainSnapshots).
		_ = previous
		v.SetScope(j.Group, state)
		// The new heads may already be indexed (prepared earlier, or moved back),
		// and removed branches need no fallback.
		if sameStorage {
			noteReadyHeads(v)
		}
		return nil
	})
	return e
}

// Light hydration limits: a monorepo group's new head is made local without
// an index when it differs this little from a version whose contents are.
const (
	lightHydrateFiles = 1000
)

// hydrateNewHeads downloads only the files a new head of the job's group
// changed relative to its latest local version, and records the head's
// contents as local: searches of it are then answered from Git (hybrid or
// scan) while the index is built later or not at all. Failures only log:
// indexing hydrates the head as before.
func (s *Service) hydrateNewHeads(ctx context.Context, name string, j control.Job) {
	r, err := s.DB.Get(ctx, name)
	if err != nil || r.EffectiveIndexMode() != control.IndexModeMonorepo {
		return
	}
	git, paths, err := s.groupGit(ctx, r, j.Group)
	if err != nil || len(paths) == 0 {
		return
	}
	state := r.Scope(j.Group)
	var base control.Version
	for _, v := range state.Versions {
		if (v.ContentReady || v.Generation != 0) && versionStamp(v).After(versionStamp(base)) {
			base = v
		}
	}
	if base.Commit == "" {
		return
	}
	for _, head := range state.Heads {
		v, ok := r.ScopedVersion(j.Group, head)
		if !ok || v.ContentReady || v.Generation != 0 {
			continue
		}
		started := time.Now()
		changes, err := git.DiffTree(ctx, name, base.Commit, head, paths, lightHydrateFiles)
		if err != nil {
			slog.Info("light_hydrate_skipped", "repo", name, "group", j.Group, "commit", head, "reason", errorCode(err))
			continue
		}
		var entries []gitstore.Entry
		for _, c := range changes {
			switch c.NewMode {
			case "100644", "100755":
				entries = append(entries, gitstore.Entry{Path: c.Path, Kind: "file", BlobOID: c.NewOID})
			case "120000":
				entries = append(entries, gitstore.Entry{Path: c.Path, Kind: "symlink", BlobOID: c.NewOID})
			}
		}
		if len(entries) > 0 {
			err = s.withGitCredential(ctx, r, func(token string) error {
				return git.HydrateEntries(ctx, name, head, entries, s.fetchOptions(r, token))
			})
			if err != nil {
				slog.Info("light_hydrate_skipped", "repo", name, "group", j.Group, "commit", head, "reason", errorCode(err))
				continue
			}
		}
		marked := control.Job{ID: j.ID, Owner: j.Owner, Fence: j.Fence, PolicyRevision: j.PolicyRevision, Group: j.Group, Commit: head}
		if err = s.markContentReady(ctx, name, marked); err != nil {
			continue
		}
		slog.Info("light_hydrate", "repo", name, "group", j.Group, "commit", head, "base", base.Commit, "files", len(entries), "duration_ms", time.Since(started).Milliseconds())
	}
}

// groupGitWithBudget selects the group's Git (see groupGit) and makes room
// in the repository's budget for reserve bytes beyond what it holds. Call it
// before any Git or index I/O of the job.
func (s *Service) groupGitWithBudget(ctx context.Context, r control.Repository, group string, reserve int64) (*gitstore.Store, []string, error) {
	git, paths, e := s.groupGit(ctx, r, group)
	if e != nil {
		return nil, nil, e
	}
	if e = s.ensureRepositoryBudget(ctx, r.Name, reserve); e != nil {
		return nil, nil, e
	}
	return git, paths, nil
}

// hydrate downloads a path group's contents at j.Commit and records them as
// local (ContentReady); a full-mode repository (no paths) has nothing to do.
func (s *Service) hydrate(ctx context.Context, r control.Repository, j control.Job, git *gitstore.Store, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	if e := s.withGitCredential(ctx, r, func(token string) error {
		return git.HydratePaths(ctx, r.Name, j.Commit, paths, s.fetchOptions(r, token))
	}); e != nil {
		return e
	}
	return s.markContentReady(ctx, r.Name, j)
}

func (s *Service) build(ctx context.Context, r control.Repository, j control.Job) error {
	current := s.markStorage(r)
	if current.StorageMissing {
		return contract.Fail("REPOSITORY_STORAGE_MISSING", "Synchronize the repository after changing storage.", 409)
	}
	if _, ok := current.ScopedVersion(j.Group, j.Commit); !ok {
		return contract.Fail("REVISION_NOT_ELIGIBLE", "Commit is outside the current path group policy.", 404)
	}
	// Safe point: no Git or index I/O for this job has started yet.
	git, paths, e := s.groupGitWithBudget(ctx, r, j.Group, s.indexReserve(ctx, r, j.Group))
	if e != nil {
		return e
	}
	started := time.Now()
	if e = s.hydrate(ctx, r, j, git, paths); e != nil {
		return e
	}
	id, e := s.DB.NextGeneration(ctx)
	if e != nil {
		return e
	}
	target := zoektclient.Target{Repo: r.Name, Commit: j.Commit, RepositoryID: id, Group: j.Group}
	var a indexer.Artifact
	opts := indexer.Options{GitEpoch: r.GitEpoch, CheckStorage: func(stage string) error { return s.checkRepositoryBudget(ctx, r, stage) }, SkipGenerated: !r.IndexGenerated, NoFollowLinks: r.IndexSymlinks != nil && !*r.IndexSymlinks}
	if len(paths) > 0 && !opts.NoFollowLinks {
		guard, err := git.ObjectGrowthGuard(r.Name, 256<<20)
		if err != nil {
			return err
		}
		// One budget check for the whole build: each link hydration would
		// otherwise measure the repository again.
		budgetGuard := s.fetchGrowthCheck(r)
		opts.Hydrate = git.BudgetLinkHydrator(ctx, r.Name, j.Commit, func(entries []gitstore.Entry) error {
			return s.withGitCredential(ctx, r, func(token string) error {
				o := s.fetchOptions(r, token)
				o.CheckGrowth = func() error {
					if err := guard(); err != nil {
						return err
					}
					return budgetGuard()
				}
				return git.HydrateEntries(ctx, r.Name, j.Commit, entries, o)
			})
		}, 256<<20)
	}
	if len(paths) > 0 {
		a, e = s.Builder.BuildPaths(ctx, target, paths, opts)
	} else {
		a, e = s.Builder.Build(ctx, target, opts)
	}
	if e != nil {
		return e
	}
	published := false
	defer func() {
		if !published {
			s.retireGeneration(id)
			for _, name := range a.Shards {
				_ = os.Remove(filepath.Join(s.Root, "index", name))
			}
			_ = os.Remove(filepath.Join(s.Root, "manifests", fmt.Sprintf("%d.json", id)))
		}
	}()
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for {
		loaded, e := s.Engine.Loaded(ctx, target, len(a.Shards), a.Documents)
		if e == nil && loaded {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("engine load deadline")
		case <-tick.C:
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, e = control.Mutate(ctx, s.DB, r.Name, func(v *control.Repository) error {
		if _, e := v.Owned(j, s.now()); e != nil {
			return e
		}
		state := v.Scope(j.Group)
		for i := range state.Versions {
			if state.Versions[i].Commit == j.Commit {
				state.Versions[i].Generation = id
				state.Versions[i].LinkFormat = 1
				state.Versions[i].Files = a.Documents
				state.Versions[i].Shards = len(a.Shards)
				state.Versions[i].IndexedAt = time.Now().UTC()
				state.LastIndexedAt = time.Now().UTC()
				state.LastIndexDurationSeconds = time.Since(started).Seconds()
				v.SetScope(j.Group, state)
				noteReadyHeads(v)
				return nil
			}
		}
		return errors.New("commit no longer eligible")
	})
	published = e == nil
	return e
}

// markContentReady records that a group's contents at the job's commit are
// local: unindexed search may read them while the index is still building.
func (s *Service) markContentReady(ctx context.Context, name string, j control.Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, e := control.Mutate(ctx, s.DB, name, func(v *control.Repository) error {
		if _, e := v.Owned(j, s.now()); e != nil {
			return e
		}
		state := v.Scope(j.Group)
		for i := range state.Versions {
			if state.Versions[i].Commit == j.Commit {
				state.Versions[i].ContentReady = true
				v.SetScope(j.Group, state)
				return nil
			}
		}
		return errors.New("commit no longer eligible")
	})
	return e
}

// clearReaderVersion makes group's version of commit ordinary after a
// manager's index job built it.
func (s *Service) clearReaderVersion(ctx context.Context, name, group, commit string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := control.Mutate(ctx, s.DB, name, func(v *control.Repository) error {
		clearReaderMark(v, []string{group}, commit)
		return nil
	}); err != nil {
		slog.Warn("reader_mark_not_cleared", "repo", name, "commit", commit, "error", errorCode(err))
	}
}

func (s *Service) groupGit(ctx context.Context, r control.Repository, group string) (*gitstore.Store, []string, error) {
	// Every Git write selects its directory here: a writer pinned to another
	// generation (taken over meanwhile) must not reach the new one.
	if err := gitEpochChanged(ctx, r); err != nil {
		return nil, nil, err
	}
	paths, ok := r.GroupPaths(group)
	if !ok {
		return nil, nil, contract.Fail("INVALID_PATH_GROUP", "Choose a registered path group.", 400)
	}
	if group == "" {
		return s.gitFor(r), nil, nil
	}
	store, err := s.gitFor(r).ForGroup(r.Name, group)
	return store, paths, err
}

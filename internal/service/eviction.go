package service

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/indexer"
)

const (
	// snapshotLimit is the per-group version cap; evictionBatch bounds one eviction round.
	snapshotLimit = 1000
	evictionBatch = 64
)

// protectedCommits are never evicted: branch heads, pins and commits of queued or running jobs.
func protectedCommits(r control.Repository) map[string]bool {
	protected := map[string]bool{}
	for _, sha := range r.PinnedCommits {
		protected[sha] = true
	}
	for _, group := range r.WorkGroups() {
		for _, sha := range r.Scope(group).Heads {
			protected[sha] = true
		}
	}
	for _, j := range r.Jobs {
		if j.State == "queued" || j.State == "running" {
			protected[j.Commit] = true
			protected[j.RequestedRevision] = true
		}
	}
	return protected
}

func versionStamp(v control.Version) time.Time {
	if !v.ObservedAt.IsZero() {
		return v.ObservedAt
	}
	return v.Time
}

// trimSnapshots drops the oldest unprotected versions until at most max remain.
// ok is false when protected versions alone exceed max.
func trimSnapshots(versions []control.Version, protected map[string]bool, max int) ([]control.Version, bool) {
	if len(versions) <= max {
		return versions, true
	}
	order := make([]int, len(versions))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return versionStamp(versions[order[a]]).Before(versionStamp(versions[order[b]]))
	})
	excess := len(versions) - max
	drop := map[int]bool{}
	for _, i := range order {
		if excess == 0 {
			break
		}
		if !protected[versions[i].Commit] {
			drop[i] = true
			excess--
		}
	}
	out := make([]control.Version, 0, len(versions)-len(drop))
	for i, v := range versions {
		if !drop[i] {
			out = append(out, v)
		}
	}
	return out, excess == 0
}

// invalidateRetention runs inside a control-data update that is about to revoke
// versions of group, before it commits: Git collection then cannot be skipped as
// already done, even if the process stops before collecting. Its error must
// abort the update. Retried updates repeat it harmlessly.
func (s *Service) invalidateRetention(ctx context.Context, r control.Repository, group string) error {
	if err := gitEpochChanged(ctx, r); err != nil {
		return err
	}
	if s.Git == nil {
		return nil
	}
	git, _, err := s.groupGit(ctx, r, group)
	if err == nil {
		err = git.InvalidateRetention(r.Name)
	}
	if err != nil {
		slog.Warn("retention_marker", "repo", r.Name, "error", errorCode(err))
		return contract.Fail("RECLAIM_FAILED", "Snapshots could not be released safely; nothing was changed. Retry shortly.", 503)
	}
	return nil
}

// evictSnapshots revokes up to n of the oldest unprotected versions across every
// path group in one control-data commit. It holds the query lock, so readers of
// those versions drain before any file is touched; physical collection follows.
func (s *Service) evictSnapshots(ctx context.Context, name string, n int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	_, err := s.mutateReleasing(ctx, name, func(v *control.Repository) error {
		removed = 0
		protected := protectedCommits(*v)
		oldest := map[string]time.Time{}
		for _, group := range v.WorkGroups() {
			for _, version := range v.Scope(group).Versions {
				if protected[version.Commit] {
					continue
				}
				at := versionStamp(version)
				if seen, ok := oldest[version.Commit]; !ok || at.Before(seen) {
					oldest[version.Commit] = at
				}
			}
		}
		commits := make([]string, 0, len(oldest))
		for sha := range oldest {
			commits = append(commits, sha)
		}
		// Ready heads answer branches while newer heads are indexed: they go
		// only when nothing else is left (they must not block the budget).
		ready := map[string]bool{}
		for _, sha := range v.ReadyCommits(s.now()) {
			ready[sha] = true
		}
		sort.Slice(commits, func(i, j int) bool {
			if ready[commits[i]] != ready[commits[j]] {
				return !ready[commits[i]]
			}
			if !oldest[commits[i]].Equal(oldest[commits[j]]) {
				return oldest[commits[i]].Before(oldest[commits[j]])
			}
			return commits[i] < commits[j]
		})
		if len(commits) > n {
			commits = commits[:n]
		}
		drop := map[string]bool{}
		for _, sha := range commits {
			drop[sha] = true
		}
		for _, group := range v.WorkGroups() {
			state := v.Scope(group)
			kept := make([]control.Version, 0, len(state.Versions))
			for _, version := range state.Versions {
				if !drop[version.Commit] {
					kept = append(kept, version)
				}
			}
			if len(kept) < len(state.Versions) {
				if err := s.invalidateRetention(ctx, *v, group); err != nil {
					return err
				}
			}
			state.Versions = kept
			v.SetScope(group, state)
		}
		noteReadyHeads(v)
		removed = len(commits)
		return nil
	})
	return removed, err
}

func repositoryBudget(r control.Repository) int64 {
	if r.MaxStorageBytes > 0 {
		return r.MaxStorageBytes
	}
	return defaultRepositoryBudget
}

// repositoryUsage measures the repository's active data, which the budget
// bounds: Git that current snapshots use and the indexes of retained versions,
// plus extra paths (a build in progress). Data that only waits for removal
// (replaced packs and retired Git directories during their retire delay,
// indexes no version references) is not counted: counting it made eviction
// release more and more while the measured usage kept growing.
func (s *Service) repositoryUsage(ctx context.Context, r control.Repository, extra ...string) (int64, error) {
	parts, err := s.measureRepositoryParts(ctx, r)
	if err != nil {
		return 0, err
	}
	used := parts.git + parts.index
	meter := diskMeter{seen: map[[2]uint64]bool{}}
	for _, path := range extra {
		if err := meter.walk(ctx, path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
	}
	return used + meter.bytes, nil
}

// measureGit adds the repository's Git directory to the meter.
func (s *Service) measureGit(ctx context.Context, meter *diskMeter, r control.Repository) error {
	path, err := gitstore.RepositoryDir(s.gitRoot(), r.Name)
	if err != nil {
		return err
	}
	if err = meter.walk(ctx, filepath.Dir(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// measureIndexes adds the repository's published index shards to the meter.
// Finding them reads every generation manifest, which is slow on network
// storage; callers that measure repeatedly should do it once.
func (s *Service) measureIndexes(ctx context.Context, meter *diskMeter, repo string) error {
	artifacts, err := s.repositoryArtifacts(ctx, repo)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, a := range artifacts {
		for _, shard := range a.Shards {
			if err = meter.walk(ctx, filepath.Join(s.Root, "index", shard)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// indexReserve estimates the space a new index of group needs: 1.2 times its
// latest published generation. It is only an estimate; preparation itself is
// still bounded by the in-flight ceiling and the instance free-space reserve.
func (s *Service) indexReserve(ctx context.Context, r control.Repository, group string) int64 {
	artifacts, err := s.repositoryArtifacts(ctx, r.Name)
	if err != nil {
		return 0
	}
	var latest uint32
	var bytes int64
	for _, a := range artifacts {
		if a.Target.Group == group && a.Target.RepositoryID > latest {
			latest, bytes = a.Target.RepositoryID, s.shardBytes(a)
		}
	}
	return bytes + bytes/5
}

// budgetLowWater is the share of the budget eviction brings active data down
// to, so that usage near the limit does not evict on every update.
const budgetLowWater = 80

// ensureRepositoryBudget runs only at safe points inside the repository's own
// job (before Git or index I/O starts, or after publication). When active data
// plus reserve reaches the budget it frees room down to the low-water mark:
// first by dropping indexes of older versions (they stay searchable from Git,
// and dropping writes nothing), then, only if indexes are not enough, by
// evicting whole versions in one batch followed by one Git collection.
func (s *Service) ensureRepositoryBudget(ctx context.Context, name string, reserve int64) error {
	if err := s.trimIndexTiers(ctx, name); err != nil {
		return err
	}
	r, err := s.DB.Get(ctx, name)
	if err != nil {
		return err
	}
	limit := repositoryBudget(r)
	used, err := s.repositoryUsage(ctx, r)
	if err != nil {
		return err
	}
	if used+reserve < limit {
		return nil
	}
	need := used + reserve - limit*budgetLowWater/100
	freed, dropped, err := s.dropIndexes(ctx, name, need)
	if err != nil {
		return err
	}
	if dropped > 0 {
		slog.Info("index_eviction", "repo", name, "indexes", dropped, "freed_bytes", freed, "used_bytes", used, "limit_bytes", limit, "reserve_bytes", reserve)
		// Measure again rather than trusting the estimate: dropped indexes
		// no longer count as active data.
		if used, err = s.measureActive(ctx, name); err != nil {
			return err
		}
	}
	if used+reserve < limit {
		return nil
	}
	// Indexes were not enough: release whole versions, oldest first, in
	// batches sized from the average version, collecting Git once per batch
	// and measuring again (versions share objects, so a batch may free less
	// than its estimate).
	for round := 0; ; round++ {
		r, err = s.DB.Get(ctx, name)
		if err != nil {
			return err
		}
		versions := map[string]bool{}
		for _, group := range r.WorkGroups() {
			for _, v := range r.Scope(group).Versions {
				versions[v.Commit] = true
			}
		}
		remaining := used + reserve - limit*budgetLowWater/100
		per := used / int64(len(versions)+1)
		n := evictionBatch
		if per > 0 {
			if k := int(remaining/per) + 1; k < n {
				n = k
			}
		}
		evicted, err := s.evictSnapshots(ctx, name, n)
		if err != nil {
			return reclaimFailed(name, "evict", err)
		}
		if evicted == 0 {
			if used < limit {
				// Only the estimate does not fit; the in-flight ceiling still bounds preparation.
				return nil
			}
			return contract.Fail("REPOSITORY_STORAGE_LIMIT", "Protected snapshots (branch heads, pinned snapshots and active jobs) fill the repository storage budget; remove pins you no longer need or raise the budget.", 409)
		}
		slog.Info("snapshot_eviction", "repo", name, "evicted", evicted, "used_bytes", used, "limit_bytes", limit, "reserve_bytes", reserve, "round", round+1)
		if err := s.collectRepositorySnapshots(ctx, name); err != nil {
			var ce *contract.Error
			if errors.As(err, &ce) && ce.Code == "INSUFFICIENT_STORAGE" {
				return err
			}
			return reclaimFailed(name, "collect", err)
		}
		if used, err = s.measureActive(ctx, name); err != nil {
			return err
		}
		if used+reserve < limit {
			return nil
		}
		if round+1 >= evictionRounds {
			if used < limit+limit/5 {
				return nil // the in-flight ceiling still bounds preparation; the next safe point continues
			}
			return contract.Fail("REPOSITORY_STORAGE_LIMIT", "Released snapshots did not bring the repository under its storage budget; raise the budget or remove pins you no longer need.", 409)
		}
	}
}

// evictionRounds bounds the version batches one budget check releases.
const evictionRounds = 4

// measureActive measures a repository's active data from its current record.
func (s *Service) measureActive(ctx context.Context, name string) (int64, error) {
	r, err := s.DB.Get(ctx, name)
	if err != nil {
		return 0, err
	}
	return s.repositoryUsage(ctx, r)
}

// reclaimFailed keeps the cause of a failed release in the log (the public
// code stays generic: causes may name paths or remote output).
func reclaimFailed(name, step string, err error) error {
	slog.Warn("reclaim_failed", "repo", name, "step", step, "code", errorCode(err), "cause", err.Error())
	return contract.Fail("RECLAIM_FAILED", "Older snapshots could not be released; collection continues in the background. Retry shortly.", 503)
}

// dropIndexes removes indexes of unprotected versions — outside the tiers
// first, then the oldest tier indexes — until about need bytes are released,
// keeping the versions themselves: a
// version without an index is still answered from Git. Branch heads, pins,
// ready heads and commits of active jobs keep their indexes. Before an index
// is dropped its contents are recorded as local (ContentReady), so path groups
// stay searchable. The index files are removed by the next collection round.
func (s *Service) dropIndexes(ctx context.Context, name string, need int64) (int64, int, error) {
	if need <= 0 {
		return 0, 0, nil
	}
	artifacts, err := s.repositoryArtifacts(ctx, name)
	if err != nil {
		return 0, 0, err
	}
	sizes := map[uint32]int64{}
	for _, a := range artifacts {
		sizes[a.Target.RepositoryID] = s.generationAllocated(ctx, a)
	}
	// No query barrier: only indexes go (Git stays), and the engine closes a
	// retired generation after its last search.
	var freed int64
	dropped := 0
	_, err = s.mutateReleasing(ctx, name, func(v *control.Repository) error {
		freed, dropped = 0, 0
		if v.StorageMissing || v.StorageID != s.storageID() {
			return nil
		}
		now := s.now()
		protected := indexProtected(*v, now)
		type candidate struct {
			group string
			tier  bool
			at    time.Time
			v     control.Version
		}
		var candidates []candidate
		for _, group := range v.WorkGroups() {
			tiers := indexTiers(v.Scope(group).Versions, now)
			for _, version := range v.Scope(group).Versions {
				if version.Generation != 0 && !protected[version.Commit] {
					candidates = append(candidates, candidate{group, tiers[version.Commit], versionStamp(version), version})
				}
			}
		}
		// Indexes outside the tiers go first, then the oldest tier indexes.
		sort.Slice(candidates, func(i, j int) bool {
			if candidates[i].tier != candidates[j].tier {
				return !candidates[i].tier
			}
			if !candidates[i].at.Equal(candidates[j].at) {
				return candidates[i].at.Before(candidates[j].at)
			}
			return candidates[i].v.Commit < candidates[j].v.Commit
		})
		drop := map[string]map[string]bool{}
		for _, c := range candidates {
			if freed >= need {
				break
			}
			if drop[c.group] == nil {
				drop[c.group] = map[string]bool{}
			}
			drop[c.group][c.v.Commit] = true
			freed += sizes[c.v.Generation]
			dropped++
		}
		for group, commits := range drop {
			state := v.Scope(group)
			for i := range state.Versions {
				if commits[state.Versions[i].Commit] {
					dropIndex(&state.Versions[i])
				}
			}
			v.SetScope(group, state)
		}
		if dropped > 0 {
			noteReadyHeads(v)
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return freed, dropped, nil
}

// dropIndex detaches a version from its index while keeping the version: its
// contents were local (an index was built from them), so they stay readable.
func dropIndex(v *control.Version) {
	if v.Generation != 0 {
		v.ContentReady = true
	}
	v.Generation, v.Files, v.Shards, v.LinkFormat = 0, 0, 0, 0
	v.IndexedAt = time.Time{}
}

// Tiered index retention, per repository (per path group for monorepos):
// every index built in the last indexTierRecent is kept; older versions keep
// only the newest indexed version of each indexTierWindow (UTC 00/06/12/18).
// Branch heads, ready heads, pins and commits of active jobs always keep
// theirs. Versions outside the tiers stay retained without an index and are
// answered by hybrid search from a nearby index.
const (
	indexTierRecent = 72 * time.Hour
	indexTierWindow = 6 * time.Hour
)

// indexBuiltAt is when a version's index was published; records from before
// IndexedAt use the version's own time.
func indexBuiltAt(v control.Version) time.Time {
	if !v.IndexedAt.IsZero() {
		return v.IndexedAt
	}
	return versionStamp(v)
}

// indexTiers returns the commits whose indexes belong to the tiers.
func indexTiers(versions []control.Version, now time.Time) map[string]bool {
	keep := map[string]bool{}
	newest := map[int64]control.Version{}
	for _, v := range versions {
		if v.Generation == 0 {
			continue
		}
		if now.Sub(indexBuiltAt(v)) < indexTierRecent {
			keep[v.Commit] = true
			continue
		}
		// Truncate counts from year 1 UTC, so 6 h windows start at 00/06/12/18 UTC.
		w := versionStamp(v).UTC().Truncate(indexTierWindow).Unix()
		cur, ok := newest[w]
		if !ok || versionStamp(v).After(versionStamp(cur)) || (versionStamp(v).Equal(versionStamp(cur)) && v.Commit > cur.Commit) {
			newest[w] = v
		}
	}
	for _, v := range newest {
		keep[v.Commit] = true
	}
	return keep
}

// indexProtected lists commits whose indexes are never dropped by tiering;
// capacity eviction (dropIndexes) uses the same set.
func indexProtected(r control.Repository, now time.Time) map[string]bool {
	protected := protectedCommits(r)
	for _, sha := range r.ReadyCommits(now) {
		protected[sha] = true
	}
	return protected
}

// outsideTiers reports the indexed versions of a group that tiering drops.
func outsideTiers(r control.Repository, group string, now time.Time) map[string]bool {
	versions := r.Scope(group).Versions
	tiers := indexTiers(versions, now)
	protected := indexProtected(r, now)
	drop := map[string]bool{}
	for _, v := range versions {
		if v.Generation != 0 && !tiers[v.Commit] && !protected[v.Commit] {
			drop[v.Commit] = true
		}
	}
	return drop
}

// tiersPending reports whether some index of r is outside the tiers.
func tiersPending(r control.Repository, now time.Time) bool {
	for _, group := range r.WorkGroups() {
		if len(outsideTiers(r, group, now)) > 0 {
			return true
		}
	}
	return false
}

// trimIndexTiers drops the indexes outside the tiers, keeping the versions
// (their contents stay local: ContentReady). The index files are removed by
// the next collection round.
func (s *Service) trimIndexTiers(ctx context.Context, name string) error {
	r, err := s.DB.Get(ctx, name)
	if err != nil {
		return err
	}
	now := s.now()
	if !tiersPending(r, now) {
		return nil
	}
	// No query barrier (see dropIndexes).
	var retired []uint32
	_, err = s.mutateReleasing(ctx, name, func(v *control.Repository) error {
		retired = nil
		if v.StorageMissing || v.StorageID != s.storageID() {
			return nil
		}
		for _, group := range v.WorkGroups() {
			drop := outsideTiers(*v, group, now)
			if len(drop) == 0 {
				continue
			}
			state := v.Scope(group)
			for i := range state.Versions {
				if drop[state.Versions[i].Commit] {
					retired = append(retired, state.Versions[i].Generation)
					dropIndex(&state.Versions[i])
				}
			}
			v.SetScope(group, state)
		}
		if len(retired) > 0 {
			noteReadyHeads(v)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(retired) > 0 {
		slog.Info("index_tier_trim", "repo", name, "indexes", len(retired))
	}
	return nil
}

// applyRetention re-applies the retention policy after a preparation or index
// task published its index instead of waiting for the next synchronization,
// then brings usage back under the storage budget and collects what left retention. Failures are left to the
// background collection round; the published index stays valid.
func (s *Service) applyRetention(ctx context.Context, name string) {
	s.retain(ctx, name, true)
}

// applyRetentionOnly is applyRetention without the storage budget step: a
// reader task never frees room by dropping indexes or ordinary versions.
func (s *Service) applyRetentionOnly(ctx context.Context, name string) {
	s.retain(ctx, name, false)
}

func (s *Service) retain(ctx context.Context, name string, budget bool) {
	readerDays := s.ReaderPrepare().RetentionDays
	s.mu.Lock()
	_, err := s.mutateReleasing(ctx, name, func(v *control.Repository) error {
		now := time.Now().UTC()
		expired := 0
		for _, group := range v.WorkGroups() {
			state := v.Scope(group)
			if len(state.Versions) == 0 {
				continue
			}
			// Versions leaving by retention are collected by the next daily
			// Git rewrite (the marker still lists them); no rewrite is forced.
			kept := retainedSnapshots(*v, state.Versions, state.Heads, now, readerDays)
			expired += readerVersions(state.Versions) - readerVersions(kept)
			state.Versions = kept
			v.SetScope(group, state)
		}
		v.NoteReaderEviction(expired, "expired", now)
		noteReadyHeads(v)
		return nil
	})
	s.mu.Unlock()
	if err == nil && budget {
		err = s.ensureRepositoryBudget(ctx, name, 0)
	}
	if err == nil {
		var r control.Repository
		if r, err = s.DB.Get(ctx, name); err == nil {
			s.finishGitReclaim(ctx, r)
		}
	}
	if err != nil {
		slog.Warn("retention_after_prepare", "repo", name, "error", errorCode(err))
	}
}

func readerVersions(versions []control.Version) int {
	n := 0
	for _, v := range versions {
		if v.IsReader() {
			n++
		}
	}
	return n
}

// gitReclaimPending reports whether a committed eviction or retention change
// still has Git objects to collect. It only reads retention markers.
// A group that cannot be inspected is logged and skipped, not reported as
// having nothing to collect; the next round checks it again.
func (s *Service) gitReclaimPending(r control.Repository) bool {
	for _, group := range r.WorkGroups() {
		git, _, err := s.groupGit(context.Background(), r, group) // read only
		pending := false
		if err == nil {
			state := r.Scope(group)
			commits := make([]string, 0, len(state.Versions))
			for _, v := range state.Versions {
				commits = append(commits, v.Commit)
			}
			pending, err = git.RetentionPending(r.Name, commits)
		}
		if err != nil {
			slog.Warn("git_reclaim_check", "repo", r.Name, "group", group, "error", inspectionCode(err))
			continue
		}
		if pending {
			return true
		}
	}
	return false
}

// inspectionCode names why local repository files could not be inspected,
// without paths or raw system messages.
func inspectionCode(err error) string {
	if errors.Is(err, fs.ErrPermission) {
		return "permission_denied"
	}
	if code := errorCode(err); code != "internal" {
		return code
	}
	return "unreadable"
}

// finishGitReclaim completes Git collection that an interrupted run committed.
// Callers hold the repository's preparation slot.
func (s *Service) finishGitReclaim(ctx context.Context, r control.Repository) {
	if !s.gitReclaimPending(r) {
		return
	}
	ctx, done, err := s.markGitWriter(ctx, r.Name)
	if err != nil {
		slog.Warn("git_reclaim", "repo", r.Name, "error", errorCode(err))
		return
	}
	defer done()
	if err := s.collectRepositorySnapshots(ctx, r.Name); err != nil {
		slog.Warn("git_reclaim", "repo", r.Name, "error", errorCode(err))
	}
}

func errorCode(err error) string {
	var ce *contract.Error
	if errors.As(err, &ce) {
		return ce.Code
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "canceled"
	}
	return "internal"
}

// generationAllocated is a generation's allocated size (shards and manifest),
// measured as the repository budget measures indexes.
func (s *Service) generationAllocated(ctx context.Context, a indexer.Artifact) int64 {
	files := []string{filepath.Join(s.Root, "manifests", strconv.FormatUint(uint64(a.Target.RepositoryID), 10)+".json")}
	for _, shard := range a.Shards {
		files = append(files, filepath.Join(s.Root, "index", shard))
	}
	var bytes int64
	seen := map[[2]uint64]bool{}
	for _, f := range files {
		_ = walkAllocated(ctx, f, seen, nil, func(_ string, n int64) { bytes += n })
	}
	return bytes
}

// mutateReleasing is control.Mutate for changes that may leave index
// generations unreferenced (dropped indexes, versions leaving by retention,
// the version cap or eviction). Before the change is committed, the manifests
// of those generations are touched, so collection — on any instance sharing
// the storage — waits a full expiredAge from now while other instances may
// still map their shards; a manifest that cannot be touched stops the change.
// After the commit the local engine retires them.
func (s *Service) mutateReleasing(ctx context.Context, name string, fn func(*control.Repository) error) (control.Repository, error) {
	var released []uint32
	r, err := control.Mutate(ctx, s.DB, name, func(v *control.Repository) error {
		before := recordGenerations(*v)
		if err := fn(v); err != nil {
			return err
		}
		var err error
		released, err = s.touchReleased(before, *v)
		return err
	})
	if err == nil {
		s.retireGenerations(released)
	}
	return r, err
}

// touchReleased touches the manifests of the generations in before that r no
// longer references (see mutateReleasing) and returns them; call it before the
// change is committed.
func (s *Service) touchReleased(before map[uint32]bool, r control.Repository) ([]uint32, error) {
	after := recordGenerations(r)
	now := time.Now()
	var released []uint32
	for id := range before {
		if after[id] {
			continue
		}
		manifest := filepath.Join(s.Root, "manifests", strconv.FormatUint(uint64(id), 10)+".json")
		if err := os.Chtimes(manifest, now, now); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		released = append(released, id)
	}
	return released, nil
}

// retireGenerations lets the local engine close released generations after
// their last search; call it once the change is committed.
func (s *Service) retireGenerations(ids []uint32) {
	for _, id := range ids {
		s.retireGeneration(id)
	}
}

// recordGenerations lists the index generations a record references.
func recordGenerations(r control.Repository) map[uint32]bool {
	out := map[uint32]bool{}
	for _, v := range r.Versions {
		if v.Generation != 0 {
			out[v.Generation] = true
		}
	}
	for _, scope := range r.Scopes {
		for _, v := range scope.Versions {
			if v.Generation != 0 {
				out[v.Generation] = true
			}
		}
	}
	return out
}

package service

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/context4ai/sourcegraph/internal/control"
)

var errNoScheduledWork = errors.New("no scheduled preparation")

// A separate scanner revisits every repository once a minute. It only records
// bounded intent; slow fetches and indexing never delay this scan.
func (s *Service) scan(ctx context.Context) {
	if s.StorageSettings().CleanupPending {
		return
	}
	after := ""
	for ctx.Err() == nil {
		rows, err := s.DB.List(ctx, after, 100)
		if err != nil || len(rows) == 0 {
			return
		}
		for _, r := range rows {
			after = r.ID
			if !s.canWrite(r.ID) {
				continue
			}
			s.schedule(ctx, r)
			s.scheduleHeads(ctx, r, time.Now().UTC())
			// Tiers age without new work too (manual or quiet repositories).
			if tiersPending(r, s.now()) {
				if err := s.trimIndexTiers(ctx, r.Name); err != nil {
					slog.Warn("index_tier_trim", "repo", r.Name, "error", errorCode(err))
				}
			}
		}
		if len(rows) < 100 {
			return
		}
	}
}

// scheduleHeads starts the next automatic index round once the cooldown has
// passed. It changes only job records (revision-checked), so it does not take
// the service lock that searches wait on.
func (s *Service) scheduleHeads(ctx context.Context, r control.Repository, now time.Time) {
	if r.StorageID != s.storageID() || !r.Enabled || r.Deleted || !unindexedHead(r) {
		return
	}
	_, _ = control.Mutate(ctx, s.DB, r.Name, func(v *control.Repository) error {
		if !unindexedHead(*v) {
			return errNoScheduledWork
		}
		// New work is told by job ids, not by count: queueing also prunes
		// expired records, which can keep the count unchanged.
		before := map[string]bool{}
		for _, j := range v.Jobs {
			before[j.ID] = true
		}
		superseded := s.queueHeadsFrom(v, control.SourceAutomatic, false, now)
		queued := false
		for _, j := range v.Jobs {
			if !before[j.ID] {
				queued = true
				break
			}
		}
		if !superseded && !queued {
			return errNoScheduledWork
		}
		return nil
	})
}

// unindexedHead reports whether some branch head has no index yet.
func unindexedHead(r control.Repository) bool {
	for _, group := range r.WorkGroups() {
		state := r.Scope(group)
		for _, sha := range state.Heads {
			if v, ok := r.ScopedVersion(group, sha); ok && v.Generation == 0 {
				return true
			}
		}
	}
	return false
}

func (s *Service) schedule(ctx context.Context, r control.Repository) bool {
	return s.scheduleAt(ctx, r, time.Now().UTC())
}

func (s *Service) syncDue(r control.Repository, now time.Time) bool {
	for _, group := range r.WorkGroups() {
		if s.scopeSyncDue(r, group, now) {
			return true
		}
	}
	return false
}

func (s *Service) scopeSyncDue(r control.Repository, group string, now time.Time) bool {
	at, eligible := s.scopeSyncTime(r, group)
	return eligible && !now.Before(at)
}

// Shared by the scheduler and catalog: this is eligibility time, not a promise
// that a worker starts at that second (the scanner runs once a minute).
func (s *Service) scopeSyncTime(r control.Repository, group string) (time.Time, bool) {
	if !r.Enabled || r.Deleted || r.UpdatesPaused != nil || r.ManualUpdates {
		return time.Time{}, false
	}
	var next time.Time
	interval := time.Duration(r.SyncInterval()) * time.Minute
	extend := func(at time.Time) {
		if at.After(next) {
			next = at
		}
	}
	hasSync := false
	if check, ok := r.SyncChecks[group]; ok && check.PolicyRevision == r.PolicyRevision && check.StorageID == s.storageID() {
		hasSync = true
		extend(check.StartedAt.Add(interval))
	}

	for _, j := range r.Jobs {
		if j.Group != group || (j.PolicyRevision != 0 && j.PolicyRevision != r.PolicyRevision) {
			continue
		}
		if j.Kind == "sync" && j.State == "cancelled" && j.Error == "CANCELLED_BY_USER" {
			extend(j.Updated.Add(interval))
		}
		if j.State == "cancelled" && j.Error == "SYNC_INTERVAL_CHANGED" {
			continue
		}
		if j.State == "queued" || j.State == "running" {
			return time.Time{}, false
		}
		if j.Kind == "sync" && (r.StorageID == s.storageID() || !j.Created.Before(s.StorageSettings().UpdatedAt)) {
			hasSync = true
			extend(j.Created.Add(interval))
		}
	}
	if !hasSync && r.StorageID == s.storageID() {
		if at := r.Scope(group).ObservedAt; !at.IsZero() {
			extend(at.Add(interval))
		}
	}
	return next, true
}

func (s *Service) nextSyncTime(r control.Repository) *time.Time {
	var earliest *time.Time
	for _, group := range r.WorkGroups() {
		at, eligible := s.scopeSyncTime(r, group)
		if !eligible {
			continue
		}
		if at.IsZero() {
			at = time.Now().UTC()
		}
		if earliest == nil || at.Before(*earliest) {
			value := at
			earliest = &value
		}
	}
	return earliest
}

func (s *Service) scheduleAt(ctx context.Context, r control.Repository, now time.Time) bool {
	if !s.syncDue(r, now) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := control.Mutate(ctx, s.DB, r.Name, func(v *control.Repository) error {
		// Recheck the current interval and active jobs inside the repository CAS.
		// A settings save therefore takes effect on the next scan.
		if !s.syncDue(*v, now) {
			return errNoScheduledWork
		}
		queued := false
		for _, group := range v.WorkGroups() {
			if !s.scopeSyncDue(*v, group, now) {
				continue
			}
			key := "auto-sync-" + group + "-" + strconv.FormatInt(now.Unix()/60, 10) + "-" + s.storageID()
			if _, err := v.QueueScoped("sync", "", group, key, "", "scheduler", control.SourceAutomatic, now); err != nil {
				// A full bounded queue retains its current work. Other scopes are
				// revisited next minute rather than expanding the backlog.
				if queued {
					return nil
				}
				return err
			}
			queued = true
		}
		if !queued {
			return errNoScheduledWork
		}
		return nil
	})
	return err == nil
}

// Every completion refills missing head work as queue capacity becomes free.
// The successful sync remains the source of the pipeline even when a manual
// historical index is the task that releases its next slot.
func (s *Service) queueHeads(r *control.Repository, source string, now time.Time) {
	s.queueHeadsFrom(r, source, true, now)
}

// queueHeadsFrom queues head index work. With inherit, each group's work takes
// the source of the synchronization that observed its heads (a manual sync is
// followed by manual, unpaced indexing); the periodic scan queues automatic
// work only. Manual work covers every branch at once. Automatic work runs in
// paced rounds: one branch per round — the one whose index is oldest — in
// every group that lacks its head. It reports whether stale queued work was
// superseded.
func (s *Service) queueHeadsFrom(r *control.Repository, source string, inherit bool, now time.Time) bool {
	if r.StorageID != s.storageID() {
		return false
	}
	// Queued work for commits that are no longer heads goes first (latest
	// wins), then pacing is decided once for the repository.
	superseded := false
	for _, group := range r.WorkGroups() {
		if supersedeQueuedIndexes(r, group, now) {
			superseded = true
		}
	}
	branches := watchedBranches(*r)
	var automatic []string
	lastSyncs := map[string]time.Time{}
	for _, group := range r.WorkGroups() {
		groupSource, lastSync := source, time.Time{}
		if inherit {
			groupSource, lastSync = s.headSource(*r, group, source)
		} else {
			_, lastSync = s.headSource(*r, group, source)
		}
		lastSyncs[group] = lastSync
		if groupSource == control.SourceAutomatic {
			automatic = append(automatic, group)
			continue
		}
		s.queueScopeHeads(r, group, groupSource, lastSync, branches, now)
	}
	if len(automatic) == 0 || indexPaced(*r, now) {
		return superseded
	}
	branch := nextIndexBranch(*r, branches, func(group, branch string) bool {
		_, _, ok := s.pendingHead(*r, group, branch, lastSyncs[group])
		return ok
	}, automatic)
	if branch == "" {
		return superseded
	}
	for _, group := range automatic {
		s.queueScopeHeads(r, group, control.SourceAutomatic, lastSyncs[group], []string{branch}, now)
	}
	return superseded
}

func watchedBranches(r control.Repository) []string {
	branches := append([]string(nil), r.Policy.Branches...)
	if r.Policy.DefaultBranch && r.DefaultBranch != "" {
		branches = append(branches, r.DefaultBranch)
	}
	return branches
}

// nextIndexBranch picks the branch for the next automatic round: among the
// branches some group needs indexed, the one whose last complete index is
// oldest (never indexed first; ties keep the configured order), so a busy
// branch cannot starve the others.
func nextIndexBranch(r control.Repository, branches []string, needs func(group, branch string) bool, groups []string) string {
	best, bestAt := "", time.Time{}
	for _, branch := range branches {
		needed := false
		for _, group := range groups {
			if needs(group, branch) {
				needed = true
				break
			}
		}
		if !needed {
			continue
		}
		at := branchIndexedAt(r, branch)
		if best == "" || at.Before(bestAt) {
			best, bestAt = branch, at
		}
	}
	return best
}

// branchIndexedAt is when the branch's ready head (its last complete index)
// was indexed; zero when the branch has none.
func branchIndexedAt(r control.Repository, branch string) time.Time {
	sha := r.ReadyHeads[branch].Commit
	var at time.Time
	if sha == "" {
		return at
	}
	for _, group := range r.WorkGroups() {
		if v, ok := r.ScopedVersion(group, sha); ok && v.Generation != 0 {
			if t := indexBuiltAt(v); t.After(at) {
				at = t
			}
		}
	}
	return at
}

// Index pacing. A repository is indexed automatically in rounds; the next
// round starts at least indexCooldown after the last successful build started
// (three times that build's duration, at least a minute, at most 30). Commits
// pushed meanwhile are not indexed, the branch's newest head is; searches of
// skipped commits are answered without an index. Manual work is not paced.
func indexCooldown(lastBuildSeconds float64) time.Duration {
	d := time.Duration(3 * lastBuildSeconds * float64(time.Second))
	if d < time.Minute {
		d = time.Minute
	}
	if d > 30*time.Minute {
		d = 30 * time.Minute
	}
	return d
}

// indexPaced reports whether the next automatic round must wait: a round is
// still queued or running, or the last successful build started within its
// cooldown. Failed attempts do not start a cooldown.
func indexPaced(r control.Repository, now time.Time) bool {
	for _, j := range r.Jobs {
		if j.Kind == "index" && j.EffectiveSource() == control.SourceAutomatic && (j.State == "running" || j.State == "queued") {
			return true
		}
	}
	var last time.Time
	duration := 0.0
	for _, group := range r.WorkGroups() {
		state := r.Scope(group)
		if state.LastIndexedAt.After(last) {
			last, duration = state.LastIndexedAt, state.LastIndexDurationSeconds
		}
	}
	if last.IsZero() {
		return false
	}
	started := last.Add(-time.Duration(duration * float64(time.Second)))
	return now.Before(started.Add(indexCooldown(duration)))
}

// supersedeQueuedIndexes cancels queued automatic index work of group for
// commits that are no longer a branch head (latest wins); it reports whether
// any was cancelled.
func supersedeQueuedIndexes(r *control.Repository, group string, now time.Time) bool {
	heads := map[string]bool{}
	for _, sha := range r.Scope(group).Heads {
		heads[sha] = true
	}
	changed := false
	for i := range r.Jobs {
		j := &r.Jobs[i]
		if j.Group == group && j.Kind == "index" && j.State == "queued" && j.EffectiveSource() == control.SourceAutomatic && !heads[j.Commit] {
			j.State, j.Error, j.Updated = "cancelled", "SUPERSEDED", now
			changed = true
		}
	}
	return changed
}

// headSource is the source of the synchronization that observed group's
// current heads (fallback when none is recorded) and when it started.
func (s *Service) headSource(r control.Repository, group, fallback string) (string, time.Time) {
	source := fallback
	var lastSync time.Time
	if check, ok := r.SyncChecks[group]; ok && check.PolicyRevision == r.PolicyRevision && check.StorageID == s.storageID() && !check.SuccessStartedAt.Before(s.StorageSettings().UpdatedAt) {
		lastSync, source = check.SuccessStartedAt, check.SuccessSource
	}
	for i := len(r.Jobs) - 1; i >= 0; i-- {
		j := r.Jobs[i]
		if j.Group == group && j.Kind == "sync" && j.State == "succeeded" && j.PolicyRevision == r.PolicyRevision && !j.Created.Before(s.StorageSettings().UpdatedAt) && !j.Created.Before(lastSync) {
			source = j.EffectiveSource()
			lastSync = j.Created
			break
		}
	}
	return source, lastSync
}

// pendingHead returns the branch's head in group and the idempotency key of
// the index work to queue for it, or ok=false when it needs none (indexed,
// already attempted, or failed three times).
func (s *Service) pendingHead(r control.Repository, group, branch string, lastSync time.Time) (string, string, bool) {
	head := r.Scope(group).Heads[branch]
	v, ok := r.ScopedVersion(group, head)
	if !ok || v.Generation != 0 {
		return "", "", false
	}
	cancelledID := ""
	failedID := ""
	failures := 0
	for _, j := range r.Jobs {
		if j.Group != group || j.Kind != "index" || j.Commit != head || j.Created.Before(s.StorageSettings().UpdatedAt) {
			continue
		}
		if j.State == "failed" && j.PolicyRevision == r.PolicyRevision {
			failures++
			if failedID == "" || j.Updated.Before(lastSync) {
				failedID = j.ID
			}
			if j.Updated.Before(lastSync) {
				continue
			}
		}
		if currentHeadAttempt(j, r.PolicyRevision) {
			return "", "", false
		}
		if j.State == "cancelled" && j.PolicyRevision == r.PolicyRevision {
			cancelledID = j.ID
		}
	}
	if failures >= 3 {
		return "", "", false
	}
	key := "head-" + group + "-" + head + "-" + s.storageID() + "-policy-" + strconv.FormatInt(r.PolicyRevision, 10)
	if failedID != "" {
		key += "-after-failure-" + failedID
	}
	if cancelledID != "" {
		key += "-after-" + cancelledID
	}
	return head, key, true
}

func (s *Service) queueScopeHeads(r *control.Repository, group, source string, lastSync time.Time, branches []string, now time.Time) {
	seen := map[string]bool{}
	for _, branch := range branches {
		head, key, ok := s.pendingHead(*r, group, branch, lastSync)
		if !ok || seen[head] {
			continue
		}
		seen[head] = true
		if _, err := r.QueueScoped("index", head, group, key, digest([]string{"index", head, group}), "worker", source, now); err != nil {
			return
		}
	}
}

// Queued legacy jobs have no captured policy revision until their first claim.
// Policy updates cancel queued work, so a surviving queued legacy job is current.
func currentHeadAttempt(j control.Job, revision int64) bool {
	switch j.State {
	case "queued":
		return j.PolicyRevision == 0 || j.PolicyRevision == revision
	case "running", "succeeded", "failed":
		return j.PolicyRevision == revision
	default:
		return false
	}
}

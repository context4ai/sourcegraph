package service

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
)

// Prepare access of a caller (PrepareAccess).
const (
	// PrepareManager: an administrator, the service credential or a manager
	// of the repository, on the existing preparation path.
	PrepareManager = "manager"
	// PrepareReader: an ordinary reader, for content preparation only.
	PrepareReader = "reader"
)

// UseReaderPrepare supplies the reader preparation setting; without it
// readers cannot prepare (and reader versions keep the default retention).
func (s *Service) UseReaderPrepare(read func() contract.ReaderPrepare) { s.readerPrepare = read }

// ReaderPrepare is the current reader preparation setting; zero values of an
// incomplete setting fall back to the defaults.
func (s *Service) ReaderPrepare() contract.ReaderPrepare {
	if s.readerPrepare == nil {
		v := contract.DefaultReaderPrepare
		v.Enabled = false
		return v
	}
	v, d := s.readerPrepare(), contract.DefaultReaderPrepare
	for _, f := range []struct {
		value    *int
		fallback int
	}{{&v.UserPerHour, d.UserPerHour}, {&v.UserActive, d.UserActive}, {&v.RepositoryPerHour, d.RepositoryPerHour}, {&v.RepositoryActive, d.RepositoryActive}, {&v.Snapshots, d.Snapshots}, {&v.RetentionDays, d.RetentionDays}} {
		if *f.value < 1 {
			*f.value = f.fallback
		}
	}
	return v
}

// PrepareAccess decides how the caller may prepare repository name.
// AuthorizePrepare decides first: whoever it admits keeps the existing path
// and limits (PrepareManager). Otherwise, for content preparation while the
// reader setting is on, a signed-in user or personal token that can see the
// repository (token scope included) is an ordinary reader (PrepareReader).
// Anyone else gets AuthorizePrepare's refusal.
func (s *Service) PrepareAccess(ctx context.Context, name string, contentOnly bool) (string, error) {
	err := s.AuthorizePrepare(ctx, name)
	if err == nil {
		return PrepareManager, nil
	}
	if !contentOnly || !s.ReaderPrepare().Enabled || identity.IsAnonymous(ctx) || identity.UserID(ctx) == "" {
		return "", err
	}
	var ce *contract.Error
	if !errors.As(err, &ce) || ce.Code != "REPOSITORY_MANAGEMENT_DENIED" {
		// Hidden repositories, token scopes and storage errors stay refusals.
		return "", err
	}
	return PrepareReader, nil
}

// readerRate counts each user's new reader tasks of the last hour in this
// process; the hourly rate is shared among the serving instances.
type readerRate struct {
	mu    sync.Mutex
	users map[string][]time.Time
}

func (l *readerRate) recent(user string, now time.Time) []time.Time {
	kept := l.users[user][:0]
	for _, at := range l.users[user] {
		if now.Sub(at) < control.ReaderWindow {
			kept = append(kept, at)
		}
	}
	if len(kept) == 0 {
		delete(l.users, user)
		return nil
	}
	l.users[user] = kept
	return kept
}

// wait is how long user must wait for one more task under limit (0: none).
func (l *readerRate) wait(user string, limit int, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	recent := l.recent(user, now)
	if len(recent) < limit {
		return 0
	}
	return recent[len(recent)-limit].Add(control.ReaderWindow).Sub(now)
}

func (l *readerRate) take(user string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.users == nil {
		l.users = map[string][]time.Time{}
	}
	if len(l.users) >= 4096 {
		for u := range l.users {
			l.recent(u, now)
		}
	}
	l.users[user] = append(l.recent(user, now), now)
}

// readerShare is this instance's share of a site-wide rate.
func (s *Service) readerShare(limit int) int {
	n := 1
	if s.Serving != nil {
		n = s.Serving()
	}
	if n <= 1 {
		return limit
	}
	if v := (limit + n - 1) / n; v > 1 {
		return v
	}
	return 1
}

// activeReaderJobs counts user's queued and running reader tasks outside
// repository except.
func (s *Service) activeReaderJobs(ctx context.Context, user, except string) (int, error) {
	if indexed, ok := s.DB.(interface {
		ActiveReaderJobs(context.Context, string) (map[string]int, error)
	}); ok {
		counts, err := indexed.ActiveReaderJobs(ctx, user)
		if err != nil {
			return 0, err
		}
		n := 0
		for name, c := range counts {
			if name != except {
				n += c
			}
		}
		return n, nil
	}
	n, after := 0, ""
	for {
		rows, err := s.DB.List(ctx, after, 100)
		if err != nil {
			return 0, err
		}
		for _, r := range rows {
			if r.Name == except {
				continue
			}
			for _, j := range r.Jobs {
				if j.Origin == control.OriginReader && (j.State == "queued" || j.State == "running") && identity.ActorUserID(j.RequestedBy) == user {
					n++
				}
			}
		}
		if len(rows) < 100 {
			return n, nil
		}
		after = rows[len(rows)-1].ID
	}
}

// readerGroups are the groups a reader request for group covers.
func readerGroups(r control.Repository, group string) []string {
	if group != "" {
		return []string{group}
	}
	return r.WorkGroups()
}

// readerReady reports whether sha is already readable in every group, so a
// reader request needs no task.
func (s *Service) readerReady(r control.Repository, groups []string, sha string) bool {
	if len(groups) == 0 || s.markStorage(r).StorageMissing {
		return false
	}
	for _, group := range groups {
		v, ok := r.ScopedVersion(group, sha)
		if !ok || (r.EffectiveIndexMode() == control.IndexModeMonorepo && !versionContentReady(v)) {
			return false
		}
	}
	return true
}

// touchReaderVersions restarts the retention and protection of the reader
// versions of sha in groups.
func touchReaderVersions(r *control.Repository, groups []string, sha string, now time.Time) {
	for _, group := range groups {
		state := r.Scope(group)
		changed := false
		for i := range state.Versions {
			if state.Versions[i].Commit == sha && state.Versions[i].IsReader() {
				state.Versions[i].ReaderAt = now
				changed = true
			}
		}
		if changed {
			r.SetScope(group, state)
		}
	}
}

// clearReaderMark makes the versions of sha in groups ordinary: a manager
// prepared the commit or synchronization observed it.
func clearReaderMark(r *control.Repository, groups []string, sha string) {
	for _, group := range groups {
		state := r.Scope(group)
		changed := false
		for i := range state.Versions {
			if state.Versions[i].Commit == sha && state.Versions[i].IsReader() {
				state.Versions[i].PreparedBy, state.Versions[i].ReaderAt = "", time.Time{}
				changed = true
			}
		}
		if changed {
			r.SetScope(group, state)
		}
	}
}

func readerStamp(v control.Version) time.Time {
	if !v.ReaderAt.IsZero() {
		return v.ReaderAt
	}
	return versionStamp(v)
}

// readerRoom finds room in group for one more reader version: the oldest
// unprotected reader versions to release so that group stays within quota
// reader versions and the snapshot cap. Reader versions requested within
// ReaderProtection are kept; when no room can be made, ok is false and wait
// is when the oldest of them may go. Ordinary versions are never chosen.
func readerRoom(r control.Repository, group string, quota int, now time.Time) (drop map[string]bool, wait time.Duration, ok bool) {
	versions := r.Scope(group).Versions
	readers := 0
	for _, v := range versions {
		if v.IsReader() {
			readers++
		}
	}
	excess := readers + 1 - quota
	if over := len(versions) + 1 - snapshotLimit; over > excess {
		excess = over
	}
	drop = map[string]bool{}
	if excess <= 0 {
		return drop, 0, true
	}
	protected := protectedCommits(r)
	var candidates []control.Version
	for _, v := range versions {
		if v.IsReader() && !protected[v.Commit] {
			candidates = append(candidates, v)
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool { return readerStamp(candidates[i]).Before(readerStamp(candidates[j])) })
	for _, v := range candidates {
		if len(drop) == excess {
			break
		}
		if age := now.Sub(readerStamp(v)); age < control.ReaderProtection {
			return nil, control.ReaderProtection - age, false
		}
		drop[v.Commit] = true
	}
	if len(drop) < excess {
		return nil, control.ReaderProtection, false
	}
	return drop, 0, true
}

func readerFull(wait time.Duration) error {
	seconds := int((wait + time.Second - 1) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	return contract.FailRetryAfter("READER_PREPARE_FULL", "Reader-prepared versions of this repository fill their share and were all requested within the last hour; retry later or ask a repository manager.", 409, seconds)
}

// readerTouch is how stale a reader version's last request may get before a
// ready request records a new one (bounds writes by polling callers).
const readerTouch = 10 * time.Minute

// Mutate aborts of a reader request: the commit became ready, or the request
// now queues new work and needs the user's tasks in other repositories.
var (
	errReaderReady   = errors.New("reader commit ready")
	errReaderRecount = errors.New("reader tasks to count")
)

// readerUserLocks serialize one user's reader requests in this process, so
// concurrent requests to several repositories cannot all pass the user's
// concurrency check. Across instances the check is best effort.
var readerUserLocks [64]sync.Mutex

func readerUserLock(user string) *sync.Mutex {
	h := uint32(2166136261)
	for i := 0; i < len(user); i++ {
		h = (h ^ uint32(user[i])) * 16777619
	}
	return &readerUserLocks[h%uint32(len(readerUserLocks))]
}

// ReaderPrepareContent queues an ordinary reader's content preparation of
// sha (a full SHA) in group (empty: every group, in one task). Callers admit
// the reader with PrepareAccess first. A commit that is already readable is
// answered as ready without a task (State succeeded, Stage ready, no job ID);
// live preparation of it is joined. Neither counts against the reader limits.
// Refusals and ready answers are decided from the stored record without the
// query lock and are not written (log and statistics only); only accepted and
// joined requests update the repository and its preparation audit. keyScope
// namespaces idempotency keys like the manager path of the caller's
// interface.
func (s *Service) ReaderPrepareContent(ctx context.Context, name, sha, group, keyScope, key string) (control.Job, error) {
	actor := identity.Actor(ctx)
	user := identity.UserID(ctx)
	settings := s.ReaderPrepare()
	result, code := control.ReaderRejected, ""
	defer func() {
		slog.Info("reader_prepare_requested", "actor", actor, "repo", name, "group", group, "commit", sha, "result", result, "code", code)
		s.metrics.ObserveCount("prepare_content", "reader/"+result)
	}()
	fail := func(outcome string, err error) (control.Job, error) {
		result, code = outcome, errorCode(err)
		if outcome == control.ReaderFetchFailed {
			// A remembered failed fetch uses the user's hourly rate.
			result = control.ReaderRejected
			s.readerLimit.take(user, s.now())
		}
		return control.Job{}, err
	}
	// Who asked for joined work is shown to managers only.
	own := func(j control.Job) control.Job {
		if j.RequestedBy != actor {
			j.RequestedBy = ""
		}
		return j
	}
	if !settings.Enabled || user == "" || identity.IsAnonymous(ctx) {
		return fail(control.ReaderRejected, contract.Fail("REPOSITORY_MANAGEMENT_DENIED", "Only this repository's managers or a site administrator can prepare it.", 403))
	}
	if !prepareSHA.MatchString(sha) {
		return fail(control.ReaderRejected, contract.Fail("READER_PREPARE_REQUIRES_SHA", "Readers prepare the contents of one full 40-character lowercase SHA; monitored branches are prepared by synchronization.", 400))
	}
	k, err := requestKey(actor+keyScope, key)
	if err != nil {
		return fail(control.ReaderRejected, err)
	}
	body := digest([]string{sha, group, "content"})
	lock := readerUserLock(user)
	lock.Lock()
	defer lock.Unlock()
	current, err := s.DB.Get(ctx, name)
	if err != nil {
		return fail(control.ReaderRejected, err)
	}
	if group != "" {
		if _, ok := current.GroupPaths(group); !ok {
			return fail(control.ReaderRejected, contract.Fail("UNKNOWN_PATH_GROUP", "Choose a registered group.", 404))
		}
	}
	if !current.Enabled || current.Deleted {
		// Before any answer from the record: ready, replay or a limit.
		return fail(control.ReaderRejected, contract.Fail("REPOSITORY_DISABLED", "Repository is not enabled.", 403))
	}
	groups := readerGroups(current, group)
	now := s.now()
	ready := control.Job{Kind: "prepare", Group: group, RequestedRevision: sha, Commit: sha, ContentOnly: true, Origin: control.OriginReader, Source: control.SourceManual, State: "succeeded", Stage: "ready", Created: now, Updated: now}
	if s.readerReady(current, groups, sha) {
		result = control.ReaderReady
		stale := false
		for _, g := range groups {
			if v, _ := current.ScopedVersion(g, sha); v.IsReader() && now.Sub(v.ReaderAt) >= readerTouch {
				stale = true
			}
		}
		if stale {
			// Restart the version's protection and retention; a failed write
			// leaves the version as it was and still answers ready.
			s.mu.Lock()
			_, err := control.Mutate(ctx, s.DB, name, func(r *control.Repository) error {
				touchReaderVersions(r, readerGroups(*r, group), sha, s.now())
				return nil
			})
			s.mu.Unlock()
			if err != nil {
				slog.Warn("reader_version_touch_failed", "repo", name, "commit", sha, "error", errorCode(err))
			}
		}
		return ready, nil
	}
	// Decide replays and refusals from the stored record first: no query
	// lock, no cross-repository count and no write.
	job, replayed, live, err := current.ReaderReplay(sha, group, k, body, now)
	if err != nil {
		return fail(control.ReaderRejected, err)
	}
	if replayed {
		result = control.ReaderJoined
		return own(job), nil
	}
	wait := s.readerLimit.wait(user, s.readerShare(settings.UserPerHour), now)
	room := func(r control.Repository) func() error {
		return func() error {
			for _, g := range readerGroups(r, group) {
				if _, ok := r.ScopedVersion(g, sha); ok {
					continue
				}
				if _, wait, ok := readerRoom(r, g, settings.Snapshots, s.now()); !ok {
					return readerFull(wait)
				}
			}
			return nil
		}
	}
	if !live {
		if wait > 0 {
			return fail(control.ReaderLimited, control.ReaderLimit("user", "You reached the hourly limit of reader preparations.", wait))
		}
		if failure, ok := current.FetchFailed(sha, now); ok {
			return fail(control.ReaderFetchFailed, control.FetchFailedError(failure))
		}
		if err := room(current)(); err != nil {
			return fail(control.ReaderRejected, err)
		}
	}
	elsewhere, counted := 0, false
	if !live {
		if elsewhere, err = s.activeReaderJobs(ctx, user, name); err != nil {
			return fail(control.ReaderRejected, err)
		}
		counted = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	outcome := control.ReaderRejected
	mutate := func(r *control.Repository) error {
		at := s.now()
		if s.readerReady(*r, readerGroups(*r, group), sha) {
			// The work it would have joined finished meanwhile.
			return errReaderReady
		}
		if !counted {
			if _, replayed, live, _ := r.ReaderReplay(sha, group, k, body, at); !replayed && !live {
				// It would now queue new work: count the user's tasks first.
				return errReaderRecount
			}
		}
		limits := control.ReaderLimits{RepositoryPerHour: settings.RepositoryPerHour, RepositoryActive: settings.RepositoryActive, UserActive: settings.UserActive, UserActiveElsewhere: elsewhere, UserRetryAfter: wait, Room: room(*r)}
		var e error
		job, outcome, e = r.QueueReaderContent(sha, group, k, body, actor, at, limits)
		if e != nil {
			// Refusals change nothing.
			return e
		}
		r.AddPrepareAudit(control.PrepareAudit{Actor: actor, Mode: "content", Origin: PrepareReader, Group: group, Commit: sha, Result: outcome, At: at})
		return nil
	}
	_, err = control.Mutate(ctx, s.DB, name, mutate)
	if errors.Is(err, errReaderRecount) {
		s.mu.Unlock()
		elsewhere, err = s.activeReaderJobs(ctx, user, name)
		s.mu.Lock()
		if err != nil {
			return fail(control.ReaderRejected, err)
		}
		counted = true
		_, err = control.Mutate(ctx, s.DB, name, mutate)
	}
	if errors.Is(err, errReaderReady) {
		result = control.ReaderReady
		return ready, nil
	}
	if err != nil {
		if outcome == control.ReaderAccepted || outcome == control.ReaderJoined {
			outcome = control.ReaderRejected // the store refused the write
		}
		return fail(outcome, err)
	}
	result = outcome
	if outcome == control.ReaderAccepted {
		s.readerLimit.take(user, s.now())
	}
	return own(job), nil
}

// noteManagerPrepare records a manager's accepted preparation request in the
// audit and returns its result: a job created at now is new (accepted), any
// other was joined.
func noteManagerPrepare(r *control.Repository, actor, mode, group, commit string, job control.Job, now time.Time) string {
	result := control.ReaderJoined
	if job.Created.Equal(now) {
		result = control.ReaderAccepted
	}
	r.AddPrepareAudit(control.PrepareAudit{Actor: actor, Mode: mode, Origin: PrepareManager, Group: group, Commit: commit, Result: result, At: now})
	return result
}

// observeManagerContent counts managers' content preparation requests.
func (s *Service) observeManagerContent(results []string) {
	for _, result := range results {
		s.metrics.ObserveCount("prepare_content", PrepareManager+"/"+result)
	}
}

// readerBudget makes room before a reader task's Git work: at or above the
// budget's low-water mark it releases reader versions, oldest first and
// regardless of their protection, until usage is below the mark. It never
// drops indexes or ordinary versions; if releasing reader versions is not
// enough it refuses with REPOSITORY_STORAGE_BUSY.
func (s *Service) readerBudget(ctx context.Context, name string) error {
	for round := 0; ; round++ {
		r, err := s.DB.Get(ctx, name)
		if err != nil {
			return err
		}
		limit := repositoryBudget(r)
		used, err := s.repositoryUsage(ctx, r)
		if err != nil {
			return err
		}
		if used < limit*budgetLowWater/100 {
			return nil
		}
		evicted := 0
		if round < evictionRounds {
			if evicted, err = s.evictReaderVersions(ctx, name, evictionBatch, "storage"); err != nil {
				return reclaimFailed(name, "evict", err)
			}
		}
		if evicted == 0 {
			slog.Info("reader_prepare_storage_busy", "repo", name, "used_bytes", used, "limit_bytes", limit)
			return contract.Fail("REPOSITORY_STORAGE_BUSY", "This repository's storage is nearly full; readers cannot prepare more commits now. Ask a repository manager to raise the budget or release snapshots.", 409)
		}
		slog.Info("reader_snapshot_eviction", "repo", name, "evicted", evicted, "used_bytes", used, "limit_bytes", limit, "round", round+1)
		if err := s.collectRepositorySnapshots(ctx, name); err != nil {
			var ce *contract.Error
			if errors.As(err, &ce) && ce.Code == "INSUFFICIENT_STORAGE" {
				return err
			}
			return reclaimFailed(name, "collect", err)
		}
	}
}

// evictReaderVersions revokes up to n of the oldest unprotected reader
// versions (one group's version each) in one control-data commit, holding
// the query lock like evictSnapshots.
func (s *Service) evictReaderVersions(ctx context.Context, name string, n int, reason string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	_, err := s.mutateReleasing(ctx, name, func(v *control.Repository) error {
		removed = 0
		protected := protectedCommits(*v)
		type entry struct {
			group, commit string
			at            time.Time
		}
		var entries []entry
		for _, group := range v.WorkGroups() {
			for _, version := range v.Scope(group).Versions {
				if version.IsReader() && !protected[version.Commit] {
					entries = append(entries, entry{group, version.Commit, readerStamp(version)})
				}
			}
		}
		sort.SliceStable(entries, func(i, j int) bool { return entries[i].at.Before(entries[j].at) })
		if len(entries) > n {
			entries = entries[:n]
		}
		drop := map[string]map[string]bool{}
		for _, e := range entries {
			if drop[e.group] == nil {
				drop[e.group] = map[string]bool{}
			}
			drop[e.group][e.commit] = true
		}
		for group, commits := range drop {
			if err := s.invalidateRetention(ctx, *v, group); err != nil {
				return err
			}
			state := v.Scope(group)
			kept := make([]control.Version, 0, len(state.Versions))
			for _, version := range state.Versions {
				if !(version.IsReader() && commits[version.Commit]) {
					kept = append(kept, version)
				}
			}
			state.Versions = kept
			v.SetScope(group, state)
		}
		removed = len(entries)
		v.NoteReaderEviction(removed, reason, s.now())
		return nil
	})
	return removed, err
}

// noteFetchFailure remembers that a reader task could not fetch sha.
func (s *Service) noteFetchFailure(ctx context.Context, name, sha string, cause error) {
	if ctx.Err() != nil {
		return // interrupted, not refused
	}
	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := control.Mutate(record, s.DB, name, func(r *control.Repository) error {
		r.RecordFetchFailure(sha, errorCode(cause), s.now())
		return nil
	}); err != nil {
		slog.Warn("reader_fetch_failure_not_recorded", "repo", name, "commit", sha, "error", errorCode(err))
	}
}

// failsReaderFetch reports whether a reader task's failure is a refused
// fetch worth remembering (not a local or interrupted one).
func failsReaderFetch(err error) bool {
	code := errorCode(err)
	return code != "" && !strings.HasPrefix(code, "REPOSITORY_STORAGE") && code != "INSUFFICIENT_STORAGE"
}

// ReaderSnapshots summarizes a repository's reader-prepared versions for its
// storage view: how many (one per group and commit), the per-group share,
// their retention and the latest release.
type ReaderSnapshots struct {
	Versions      int                     `json:"versions"`
	Quota         int                     `json:"quota_per_group"`
	RetentionDays int                     `json:"retention_days"`
	Enabled       bool                    `json:"enabled"`
	LastEviction  *control.ReaderEviction `json:"last_eviction,omitempty"`
}

// ReaderSnapshotSummary describes r's reader-prepared versions.
func (s *Service) ReaderSnapshotSummary(r control.Repository) ReaderSnapshots {
	settings := s.ReaderPrepare()
	out := ReaderSnapshots{Quota: settings.Snapshots, RetentionDays: settings.RetentionDays, Enabled: settings.Enabled, LastEviction: r.ReaderEviction}
	for _, group := range r.WorkGroups() {
		out.Versions += readerVersions(r.Scope(group).Versions)
	}
	return out
}

// PrepareAuditOf returns name's preparation audit, oldest first. Callers
// show it to the repository's managers and site administrators only.
func (s *Service) PrepareAuditOf(ctx context.Context, name string) []control.PrepareAudit {
	r, err := s.DB.Get(ctx, name)
	if err != nil {
		return nil
	}
	return append([]control.PrepareAudit(nil), r.PrepareAudit...)
}

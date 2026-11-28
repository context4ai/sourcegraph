package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
	"github.com/context4ai/sourcegraph/internal/unindexed"
	"github.com/context4ai/sourcegraph/internal/zoektclient"
	"github.com/sourcegraph/zoekt"
)

// Unindexed search limits, per instance (never split by instance count).
const (
	unindexedSlots      = 2
	unindexedQueue      = 4
	unindexedQueueWait  = 5 * time.Second
	unindexedScanBudget = 20 * time.Second
	// unindexedReserve is left before the request deadline to encode the
	// partial result.
	unindexedReserve  = 2 * time.Second
	unindexedPerMin   = 6
	unindexedProfile  = "unindexed-text"
	unindexedSymlinks = "not_followed"
)

// unindexedGate admits unindexed scans: unindexedSlots at once on this
// instance, one per repository and one per caller, a short queue, and a
// per-caller rate. Nothing here touches s.mu or other service locks.
type unindexedGate struct {
	mu      sync.Mutex
	running int
	repos   map[string]bool
	callers map[string]bool
	waiting int
	// changed is closed (and replaced) whenever a slot is released.
	changed chan struct{}
	starts  map[string][]time.Time
	pruned  time.Time
	// now and wait are replaced in tests.
	now  func() time.Time
	wait time.Duration
}

func (g *unindexedGate) init() {
	if g.repos == nil {
		g.repos, g.callers, g.starts = map[string]bool{}, map[string]bool{}, map[string][]time.Time{}
		g.changed = make(chan struct{})
	}
	if g.now == nil {
		g.now = time.Now
	}
	if g.wait == 0 {
		g.wait = unindexedQueueWait
	}
}

// searchBusy refuses a scan the instance cannot take now. The commit itself
// is searchable: retrying after the delay is the only thing to do.
func searchBusy(seconds int) error {
	return &contract.Error{Code: "SEARCH_BUSY", Message: fmt.Sprintf("This commit has no index here yet and is searched by scanning its files, which is busy on this instance; retry in %d seconds. Narrow paths or glob to make it faster.", seconds), HTTPStatus: 503, Retryable: true, RetryAfterSeconds: seconds, Warning: true}
}

// acquire waits for a slot (at most the queue wait) and returns its release
// and the time spent waiting.
func (g *unindexedGate) acquire(ctx context.Context, repo, caller string) (func(), time.Duration, error) {
	g.mu.Lock()
	g.init()
	began := time.Now()
	g.prune()
	if wait := g.rateWait(caller); wait > 0 {
		g.mu.Unlock()
		return nil, 0, searchBusy(wait)
	}
	free := func() bool { return g.running < unindexedSlots && !g.repos[repo] && !g.callers[caller] }
	retry := int(g.wait / time.Second)
	if !free() && g.waiting >= unindexedQueue {
		g.mu.Unlock()
		return nil, 0, searchBusy(retry)
	}
	timer := time.NewTimer(g.wait)
	defer timer.Stop()
	queued := false
	for !free() {
		if !queued {
			g.waiting++
			queued = true
		}
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-changed:
			g.mu.Lock()
			continue
		case <-timer.C:
			err := searchBusy(retry)
			g.mu.Lock()
			g.waiting--
			g.mu.Unlock()
			return nil, time.Since(began), err
		case <-ctx.Done():
			g.mu.Lock()
			g.waiting--
			g.mu.Unlock()
			return nil, time.Since(began), ctx.Err()
		}
	}
	if queued {
		g.waiting--
	}
	// Requests queued together all passed the rate check before any of them
	// ran: check again now that this one would start.
	if wait := g.rateWait(caller); wait > 0 {
		g.mu.Unlock()
		return nil, time.Since(began), searchBusy(wait)
	}
	g.running++
	g.repos[repo], g.callers[caller] = true, true
	g.starts[caller] = append(g.starts[caller], g.now())
	g.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			g.running--
			delete(g.repos, repo)
			delete(g.callers, caller)
			close(g.changed)
			g.changed = make(chan struct{})
			g.mu.Unlock()
		})
	}, time.Since(began), nil
}

// rateWait is the seconds until caller may start another scan (0: now).
// The caller holds g.mu.
func (g *unindexedGate) rateWait(caller string) int {
	now := g.now()
	var recent []time.Time
	for _, t := range g.starts[caller] {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	if len(recent) == 0 {
		delete(g.starts, caller)
		return 0
	}
	g.starts[caller] = recent
	if len(recent) < unindexedPerMin {
		return 0
	}
	return int((time.Minute-now.Sub(recent[0]))/time.Second) + 1
}

// prune drops callers with no start in the last minute, at most once a
// minute, so many distinct (anonymous) callers do not accumulate. The caller
// holds g.mu.
func (g *unindexedGate) prune() {
	now := g.now()
	if now.Sub(g.pruned) < time.Minute {
		return
	}
	g.pruned = now
	for caller, starts := range g.starts {
		if len(starts) == 0 || now.Sub(starts[len(starts)-1]) >= time.Minute {
			delete(g.starts, caller)
		}
	}
}

// unindexedCaller names the caller for limits: the user behind a session or
// token, otherwise the authenticated actor (service credentials).
func unindexedCaller(ctx context.Context) string {
	if id := identity.UserID(ctx); id != "" {
		return "user:" + id
	}
	return identity.Actor(ctx)
}

// unindexedPlan is everything a scan needs, decided under s.mu and then
// used without any service lock.
type unindexedPlan struct {
	repo      control.Repository
	version   control.Version
	groups    []unindexed.Group
	coverage  []string
	names     []string
	uncovered []string
	git       string
}

// planUnindexed validates the request and selects what to scan. Monorepo
// groups that have not synchronized the commit, or whose contents are not
// local yet, are left uncovered instead of failing the whole search.
func (s *Service) planUnindexed(ctx context.Context, name, revision string, paths []string) (unindexedPlan, error) {
	// Only the control record is read under s.mu; Git is consulted after it
	// is released, so slow storage cannot hold up writers (and, behind a
	// waiting writer, every other query).
	r, v, e := func() (control.Repository, control.Version, error) {
		s.mu.RLock()
		defer s.mu.RUnlock()
		r, e := s.Repo(ctx, name)
		if e != nil {
			return r, control.Version{}, e
		}
		// The ready heads were tried by indexed search already: scan the
		// branch's newest synchronized head (or the exact commit).
		v, e := eligible(r, revision)
		return r, v, e
	}()
	if e != nil {
		return unindexedPlan{}, e
	}
	p, e := s.planScan(ctx, name, r, v, paths)
	switch errorCode(e) {
	case "SCOPE_NOT_READY", "CONTENT_NOT_READY", "REVISION_NOT_FOUND", "REPOSITORY_NOT_READY":
		return p, s.notSearchable(ctx, r, v.Commit, e)
	}
	return p, e
}

// notSearchable is the one answer when neither an index nor the commit's
// contents are here: another commit is needed, so it names those that can be
// searched now. The internal reason stays in the message for diagnosis.
func (s *Service) notSearchable(ctx context.Context, r control.Repository, commit string, reason error) error {
	var ce *contract.Error
	detail := ""
	if errors.As(reason, &ce) {
		detail = " (" + ce.Code + ": " + ce.Message + ")"
	}
	msg := "Commit " + commit + " cannot be searched on this server yet: it has no index and its files are not here" + detail + "."
	if alternatives := s.searchableCommits(ctx, r, commit); len(alternatives) > 0 {
		msg += " Search one of these instead: " + strings.Join(alternatives, ", ") + "."
	} else {
		msg += " No other commit of this repository can be searched here yet; try again after synchronization and indexing finish."
	}
	return &contract.Error{Code: "REVISION_NOT_SEARCHABLE", Message: msg, HTTPStatus: 409}
}

// maxSearchableChecks bounds the engine probes one refusal may spend.
const maxSearchableChecks = 20

// searchableCommits lists, per branch (default branch first, at most five),
// the newest commit this instance can answer from its index: the branch head,
// else its ready heads (newest first). Every group's index must be loaded here.
func (s *Service) searchableCommits(ctx context.Context, r control.Repository, except string) []string {
	checks := 0
	indexedHere := func(sha string) bool {
		var versions []control.Version
		var groups []string
		if r.EffectiveIndexMode() == control.IndexModeFull {
			v, ok := r.Version(sha)
			if !ok {
				return false
			}
			versions, groups = []control.Version{v}, []string{""}
		} else {
			for _, g := range r.PathGroups {
				v, ok := r.ScopedVersion(g.Name, sha)
				if !ok {
					return false
				}
				versions, groups = append(versions, v), append(groups, g.Name)
			}
		}
		if len(versions) == 0 {
			return false
		}
		for i, v := range versions {
			if v.Generation == 0 {
				return false
			}
			if s.Engine == nil {
				continue
			}
			if checks++; checks > maxSearchableChecks {
				return false
			}
			loaded, err := s.Engine.Loaded(ctx, zoektclient.Target{Repo: r.Name, Commit: sha, RepositoryID: v.Generation, Group: groups[i]}, v.Shards, v.Files)
			if err != nil || !loaded {
				return false
			}
		}
		return true
	}
	branches := make([]string, 0, len(r.Heads))
	for b := range r.Heads {
		branches = append(branches, b)
	}
	sort.Slice(branches, func(i, j int) bool {
		if (branches[i] == r.DefaultBranch) != (branches[j] == r.DefaultBranch) {
			return branches[i] == r.DefaultBranch
		}
		return branches[i] < branches[j]
	})
	out := []string{}
	now := s.now()
	for _, b := range branches {
		candidates := append([]string{r.Heads[b]}, r.ReadyHeads[b].Candidates(now)...)
		seen := map[string]bool{}
		for _, sha := range candidates {
			if sha == "" || sha == except || seen[sha] {
				continue
			}
			seen[sha] = true
			if indexedHere(sha) {
				out = append(out, b+" = "+sha)
				break
			}
		}
		if len(out) == 5 || checks > maxSearchableChecks {
			break
		}
	}
	return out
}

// planScan selects what to scan at v.
func (s *Service) planScan(ctx context.Context, name string, r control.Repository, v control.Version, paths []string) (unindexedPlan, error) {
	p := unindexedPlan{repo: r, version: v}
	store := s.gitFor(r)
	if r.EffectiveIndexMode() == control.IndexModeFull {
		dir, git, e := store.ObjectDir(ctx, name, v.Commit)
		if e != nil {
			return p, unindexedGitError(e)
		}
		p.git = git
		p.groups = []unindexed.Group{{Dir: dir, Paths: paths}}
		p.coverage, p.names = paths, []string{""}
		return p, nil
	}
	matched := make([]bool, len(paths))
	synced := 0
	for _, group := range r.PathGroups {
		coverage := []string{}
		if len(paths) == 0 {
			coverage = append(coverage, group.Paths...)
		}
		for i, path := range paths {
			for _, registered := range group.Paths {
				if control.PathContains(registered, path) {
					coverage = append(coverage, path)
					matched[i] = true
				} else if control.PathContains(path, registered) {
					coverage = append(coverage, registered)
					matched[i] = true
				}
			}
		}
		if len(coverage) == 0 {
			continue
		}
		gv, ok := r.ScopedVersion(group.Name, v.Commit)
		if !ok {
			p.uncovered = append(p.uncovered, group.Name)
			continue
		}
		synced++
		// Records written before ContentReady existed count as ready once indexed.
		if !gv.ContentReady && gv.Generation == 0 {
			p.uncovered = append(p.uncovered, group.Name)
			continue
		}
		g, e := store.ForGroup(name, group.Name)
		if e != nil {
			return p, e
		}
		dir, git, e := g.ObjectDir(ctx, name, v.Commit)
		if e != nil {
			if code := errorCode(e); code == "REVISION_NOT_FOUND" || code == "REPOSITORY_NOT_READY" {
				p.uncovered = append(p.uncovered, group.Name)
				continue
			}
			return p, unindexedGitError(e)
		}
		p.git = git
		p.groups = append(p.groups, unindexed.Group{Name: group.Name, Dir: dir, Paths: coverage})
		p.coverage = append(p.coverage, coverage...)
		p.names = append(p.names, group.Name)
	}
	for i, ok := range matched {
		if !ok {
			return p, contract.Fail("PATH_NOT_REGISTERED", "Path is outside registered coverage: "+paths[i], 400)
		}
	}
	if len(p.groups) == 0 {
		if synced == 0 {
			return p, contract.Fail("SCOPE_NOT_READY", "No selected path group has synchronized commit "+v.Commit+"; synchronize the repository first.", 409)
		}
		return p, contract.Fail("CONTENT_NOT_READY", "The selected path groups' contents at "+v.Commit+" are not local yet; request preparation for this commit.", 409)
	}
	return p, nil
}

// unindexedGitError reports a repository directory that disappeared
// (deleted or replaced meanwhile) as unavailable, not as a service failure.
func unindexedGitError(err error) error {
	var ce *contract.Error
	if errors.As(err, &ce) {
		return err
	}
	if errors.Is(err, os.ErrNotExist) {
		return &contract.Error{Code: "REPOSITORY_UNAVAILABLE", Message: "The repository's local copy is unavailable (deleted or being replaced); retry later.", HTTPStatus: 409, Retryable: true, Warning: true}
	}
	return err
}

// searchUnindexed answers a search when no index can: it scans the commit's
// Git objects with the indexed search's matcher, holding no service lock and
// in a separate, lower-priority process. The answer keeps the indexed search's
// shape and says how it was produced (Meta.Unindexed). When the contents are
// not here either, the caller learns which commits can be searched instead.
func (s *Service) searchUnindexed(ctx context.Context, name string, req contract.SearchRequest, pattern zoektclient.Pattern, paths []string) (out any, err error) {
	start := time.Now()
	var plan unindexedPlan
	var stats unindexed.Stats
	var queued time.Duration
	defer func() {
		code := ""
		if err != nil {
			code = errorCode(err)
		}
		slog.Info("unindexed_search", "repo", name, "commit", plan.version.Commit, "stop_reason", stats.StopReason, "queue_wait_ms", queued.Milliseconds(), "candidate_files", stats.CandidateFiles, "scanned_files", stats.ScannedFiles, "scanned_bytes", stats.ScannedBytes, "duration_ms", time.Since(start).Milliseconds(), "code", code)
	}()
	if plan, err = s.planUnindexed(ctx, name, req.Revision, paths); err != nil {
		return nil, err
	}
	release, wait, err := s.unindexed.acquire(ctx, name, unindexedCaller(ctx))
	queued = wait
	if err != nil {
		return nil, err
	}
	defer release()
	deadline := time.Now().Add(unindexedScanBudget)
	if d, ok := ctx.Deadline(); ok && d.Add(-unindexedReserve).Before(deadline) {
		deadline = d.Add(-unindexedReserve)
	}
	result, err := s.scanUnindexed(ctx, unindexed.Request{Repo: name, Commit: plan.version.Commit, Groups: plan.groups, Pattern: pattern, FilesOnly: req.Output == "files", Deadline: deadline, Git: plan.git})
	stats = result.Stats
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		for _, g := range plan.groups {
			if _, e := os.Stat(g.Dir); e != nil {
				return nil, unindexedGitError(e)
			}
		}
		return nil, err
	}
	return unindexedResponse(name, plan, result, req.Output == "files")
}

// scanUnindexed runs the scan in the isolated worker; tests may replace it.
func (s *Service) scanUnindexed(ctx context.Context, req unindexed.Request) (unindexed.Result, error) {
	if s.unindexedScan != nil {
		return s.unindexedScan(ctx, req)
	}
	return unindexed.RunIsolated(ctx, req)
}

func unindexedResponse(name string, plan unindexedPlan, result unindexed.Result, filesOnly bool) (any, error) {
	st := result.Stats
	uncovered := append(append([]string{}, plan.uncovered...), st.UncoveredGroups...)
	partial := st.StopReason != "complete" || len(uncovered) > 0 || st.MissingObjects > 0 || result.MatchCount >= 10000
	state := "ok"
	if partial {
		state = "partial"
	}
	shown := 0
	for _, f := range result.Files {
		shown += len(f.LineMatches)
	}
	coverage := map[string]any{"Profile": unindexedProfile, "CompleteRepository": false, "IndexMode": plan.repo.EffectiveIndexMode(), "Paths": nonNilStrings(plan.coverage), "Groups": plan.names, "Symlinks": unindexedSymlinks}
	if len(uncovered) > 0 {
		coverage["UncoveredGroups"] = uncovered
	}
	meta := map[string]any{"Protocol": "zoekt-single-repo-v1", "Status": state, "Partial": partial, "Truncated": result.FileCount > len(result.Files) || (!filesOnly && result.MatchCount > shown), "Commit": plan.version.Commit, "Repository": name, "Coverage": coverage, "Unindexed": true, "CandidateFiles": st.CandidateFiles, "ScannedFiles": st.ScannedFiles, "ScannedBytes": st.ScannedBytes, "SkippedLargeFiles": st.SkippedLargeFiles, "SkippedBinaryFiles": st.SkippedBinaryFiles, "SkippedGeneratedFiles": st.SkippedGeneratedFiles, "SkippedSymlinks": st.SkippedSymlinks, "MissingObjects": st.MissingObjects, "TruncatedLines": st.TruncatedLines, "StopReason": st.StopReason}
	if st.SkippedUnsupportedPaths > 0 {
		coverage["UnsupportedPathsSkipped"] = true
	}
	if len(uncovered) > 0 {
		meta["UncoveredGroups"] = uncovered
	}
	if filesOnly {
		meta["FilesOnly"] = true
	}
	files := result.Files
	// The same response budget as indexed search: drop context lines, then
	// matched lines (files only).
	for attempt := 0; ; attempt++ {
		body := map[string]any{"Result": map[string]any{"Files": files, "FileCount": result.FileCount, "MatchCount": result.MatchCount}, "Meta": meta}
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		if len(data) <= zoektclient.MaxResponseBytes || attempt == 2 {
			// Decoded like the engine's JSON, so every consumer (HTTP, MCP
			// text) sees the indexed search's shape.
			var native map[string]any
			if err = json.Unmarshal(data, &native); err != nil {
				return nil, err
			}
			return native, nil
		}
		meta["Truncated"] = true
		meta["TruncationReason"] = "response_bytes"
		meta["FilesOnly"] = attempt == 1 || filesOnly
		trimmed := make([]zoekt.FileMatch, len(files))
		for i, f := range files {
			if attempt == 0 {
				lines := make([]zoekt.LineMatch, len(f.LineMatches))
				for j, l := range f.LineMatches {
					l.Before, l.After = nil, nil
					lines[j] = l
				}
				f.LineMatches = lines
			} else {
				f.LineMatches = nil
			}
			trimmed[i] = f
		}
		files = trimmed
	}
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

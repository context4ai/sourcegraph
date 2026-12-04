package service

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/unindexed"
	"github.com/context4ai/sourcegraph/internal/zoektclient"
)

// Hybrid search answers a commit that has no index here from a nearby
// indexed commit (the base) plus the files that differ: the base's index is
// searched without the changed paths, and the changed files are read and
// matched at the target. Results are exactly the target's.
//
// Limits: changed files to read (added, modified, type changed), paths to
// exclude from the base, and the share of the base's documents that changed.
// Beyond them hybrid search declines and the next answer applies.
const (
	hybridMaxScanFiles     = 1000
	hybridMaxScanBytes     = 64 << 20
	hybridLightFiles       = 500
	hybridLightBytes       = 16 << 20
	hybridMaxExclude       = 5000
	hybridMaxChangedShare  = 10 // percent of the base's documents
	hybridMaxCandidates    = 5
	hybridGateSlots        = 16
	hybridCacheBytes       = 128 << 20
	hybridCacheTTL         = 30 * time.Minute
	hybridCacheContentSize = 4 << 20
)

// hybridMinDocuments: smaller repositories are scanned whole instead (cheap).
var hybridMinDocuments = 2000

// hybridPlan is decided under s.mu and used without it. Each selected group
// has its own base (monorepo groups are indexed independently); a group
// indexed at the target is its own base with no changes.
type hybridPlan struct {
	repo   control.Repository
	target control.Version
	scopes []selectedScope
	// bases are the groups' base versions with their link manifests;
	// changes are each group's changes inside the request's paths.
	bases   map[string]control.Version
	changes map[string][]gitstore.TreeChange
	docs    int
	exclude []string
	scan    int
}

// baseCommit is the first group's base; bases lists every group's when they
// differ (nil otherwise).
func (p *hybridPlan) baseCommit() (string, map[string]string) {
	first := ""
	all := map[string]string{}
	same := true
	for _, scope := range p.scopes {
		c := p.bases[scope.name].Commit
		if first == "" {
			first = c
		} else if c != first {
			same = false
		}
		all[scope.name] = c
	}
	if same {
		return first, nil
	}
	return first, all
}

// searchHybrid returns ok=false when hybrid search does not apply; the caller
// then tries the next answer. Any failure declines.
func (s *Service) searchHybrid(ctx context.Context, name string, req contract.SearchRequest, pattern zoektclient.Pattern, q string, options zoektclient.DisplayOptions, paths []string) (any, bool) {
	if s.Git == nil || s.Engine == nil {
		return nil, false
	}
	select {
	case s.hybridGate() <- struct{}{}:
		defer func() { <-s.hybridGate() }()
	default:
		return nil, false // busy: decline rather than wait
	}
	started := time.Now()
	plan, reason := s.planHybrid(ctx, name, req.Revision, paths)
	if plan == nil {
		slog.Debug("hybrid_search_declined", "repo", name, "reason", reason)
		return nil, false
	}
	// The bases' indexes without the changed paths.
	baseOptions := options
	baseOptions.ExcludePaths = plan.exclude
	baseOptions.MixedCommits = true
	baseOut, err := s.searchBases(ctx, name, plan, q, baseOptions, paths)
	if err != nil {
		slog.Debug("hybrid_search_declined", "repo", name, "reason", "base_search", "code", errorCode(err))
		return nil, false
	}
	// The changed files at the target.
	delta, err := s.scanChanged(ctx, name, plan, pattern, req.Output == "files")
	if err != nil {
		slog.Debug("hybrid_search_declined", "repo", name, "reason", "changed_files", "code", errorCode(err))
		return nil, false
	}
	out, err := mergeHybrid(baseOut, delta, plan, req.Output == "files")
	if err != nil {
		slog.Debug("hybrid_search_declined", "repo", name, "reason", "merge", "error", err.Error())
		return nil, false
	}
	base, _ := plan.baseCommit()
	slog.Info("hybrid_search", "repo", name, "target", plan.target.Commit, "base", base, "changed", plan.scan, "excluded", len(plan.exclude), "scanned_files", delta.Stats.ScannedFiles, "duration_ms", time.Since(started).Milliseconds())
	return out, true
}

// searchBases searches every group's base under the service lock, after
// checking that the target and the bases are still what the plan saw: the
// plan was made without the lock, and cached change lists would otherwise
// answer a commit that left retention or a base whose index changed.
func (s *Service) searchBases(ctx context.Context, name string, plan *hybridPlan, q string, options zoektclient.DisplayOptions, paths []string) (any, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, err := s.Repo(ctx, name)
	if err != nil {
		return nil, err
	}
	if r.StorageID != plan.repo.StorageID || r.StorageMissing {
		return nil, errors.New("storage changed")
	}
	if _, err = eligible(r, plan.target.Commit); err != nil {
		return nil, err
	}
	scopes := make([]selectedScope, 0, len(plan.scopes))
	targets := make([]zoektclient.Target, 0, len(plan.scopes))
	coverage, groups := []string{}, []string{}
	docs := 0
	for _, scope := range plan.scopes {
		base := plan.bases[scope.name]
		current, ok := r.ScopedVersion(scope.name, base.Commit)
		if !ok || current.Generation != base.Generation {
			return nil, errors.New("base changed")
		}
		target := zoektclient.Target{Repo: name, Commit: base.Commit, RepositoryID: base.Generation, Group: scope.name}
		if loaded, err := s.Engine.Loaded(ctx, target, base.Shards, base.Files); err != nil || !loaded {
			return nil, errors.New("base not loaded")
		}
		at := scope
		at.version = base
		at.paths = baseCoverage(r, scope, base, paths)
		scopes = append(scopes, at)
		targets = append(targets, target)
		coverage = append(coverage, at.paths...)
		groups = append(groups, scope.name)
		docs += base.Files
	}
	return s.runIndexedSearch(ctx, name, r, plan.target, scopes, targets, coverage, groups, docs, q, options, paths)
}

// baseCoverage is a group's coverage at its base, as selectScopes computes it
// for an indexed commit: the base's links may extend a monorepo group beyond
// its registered paths, and its index holds those files.
func baseCoverage(r control.Repository, scope selectedScope, base control.Version, paths []string) []string {
	if r.EffectiveIndexMode() != control.IndexModeMonorepo {
		return scope.paths
	}
	registered := groupPaths(r, scope.name)
	if base.Links != nil {
		registered = base.Links.Paths
	}
	paths, _ = queryPaths(paths)
	if len(paths) == 0 {
		return append([]string(nil), registered...)
	}
	coverage := []string{}
	for _, p := range paths {
		for _, reg := range registered {
			if control.PathContains(reg, p) {
				coverage = append(coverage, p)
			} else if control.PathContains(p, reg) {
				coverage = append(coverage, reg)
			}
		}
	}
	return coverage
}

func (s *Service) hybridGate() chan struct{} {
	s.hybridOnce.Do(func() { s.hybridSlots = make(chan struct{}, hybridGateSlots) })
	return s.hybridSlots
}

// planHybrid chooses each group's base and changes, or returns nil and the reason.
func (s *Service) planHybrid(ctx context.Context, name, revision string, paths []string) (*hybridPlan, string) {
	r, target, scopes, err := func() (control.Repository, control.Version, []selectedScope, error) {
		s.mu.RLock()
		defer s.mu.RUnlock()
		r, err := s.Repo(ctx, name)
		if err != nil {
			return r, control.Version{}, nil, err
		}
		v, err := eligible(r, revision)
		if err != nil {
			return r, v, nil, err
		}
		scopes, err := selectScopes(r, v.Commit, paths)
		return r, v, scopes, err
	}()
	if err != nil {
		return nil, "target"
	}
	// Every selected group's contents at the target must be local.
	for _, scope := range scopes {
		if r.EffectiveIndexMode() == control.IndexModeMonorepo && !scope.version.ContentReady && scope.version.Generation == 0 {
			return nil, "content_not_local"
		}
	}
	plan := &hybridPlan{repo: r, target: target, scopes: scopes, bases: map[string]control.Version{}, changes: map[string][]gitstore.TreeChange{}}
	for _, scope := range scopes {
		var base control.Version
		var changes []gitstore.TreeChange
		own := false
		if scope.version.Generation != 0 && !scope.version.LinkUnavailable {
			// Indexed at the target: the group's own index answers it, once
			// loaded here; otherwise an older base does.
			if withLinks, err := s.contentRepository(r, target.Commit); err == nil {
				base, _ = withLinks.ScopedVersion(scope.name, target.Commit)
				own = s.groupLoaded(ctx, r, scope.name, base)
			}
		}
		if !own {
			var reason string
			if base, changes, reason = s.chooseBase(ctx, r, target, scope); reason != "" {
				return nil, reason
			}
		}
		plan.bases[scope.name] = base
		plan.changes[scope.name] = changes
		plan.docs += base.Files
	}
	if reason := plan.limits(); reason != "" {
		return nil, reason
	}
	return plan, ""
}

// chooseBase picks a group's base: the candidate with the fewest changes
// whose changes fit (ties keep the candidates' order: the branch's ready
// head and the default branch first). Only the chosen base is opened:
// checking that a base is loaded loads its index.
func (s *Service) chooseBase(ctx context.Context, r control.Repository, target control.Version, scope selectedScope) (control.Version, []gitstore.TreeChange, string) {
	type choice struct {
		base    control.Version
		changes []gitstore.TreeChange
	}
	var choices []choice
	tooMany := false
	for _, c := range hybridCandidates(r, target, scope.name, s.now()) {
		withLinks, err := s.contentRepository(r, c.Commit)
		if err != nil {
			continue
		}
		base, ok := withLinks.ScopedVersion(scope.name, c.Commit)
		if !ok {
			continue
		}
		changes, err := s.diffCached(ctx, r, scope.name, diffPaths(groupPaths(r, scope.name), base.Links), c.Commit, target.Commit)
		if err != nil {
			if errors.Is(err, gitstore.ErrTooManyChanges) {
				tooMany = true
			}
			continue
		}
		choices = append(choices, choice{base, changes})
	}
	if len(choices) == 0 {
		if tooMany {
			return control.Version{}, nil, "too_many_changes"
		}
		return control.Version{}, nil, "no_indexed_base"
	}
	sort.SliceStable(choices, func(i, j int) bool { return len(choices[i].changes) < len(choices[j].changes) })
	reason := ""
	for _, c := range choices {
		inScope, why := groupChanges(scope.paths, c.base.Links, c.changes)
		if why == "" {
			if scan, exclude := changeCounts(inScope); scan > hybridMaxScanFiles || exclude > hybridMaxExclude {
				why = "too_many_changes"
			}
		}
		if why == "" && !s.groupLoaded(ctx, r, scope.name, c.base) {
			why = "base_not_loaded"
		}
		if why != "" {
			if reason == "" {
				reason = why // the best candidate's reason is reported
			}
			continue
		}
		return c.base, inScope, ""
	}
	return control.Version{}, nil, reason
}

func (s *Service) groupLoaded(ctx context.Context, r control.Repository, group string, v control.Version) bool {
	loaded, err := s.Engine.Loaded(ctx, zoektclient.Target{Repo: r.Name, Commit: v.Commit, RepositoryID: v.Generation, Group: group}, v.Shards, v.Files)
	return err == nil && loaded
}

// hybridCandidates are a group's indexed versions that may serve as a base,
// in order of preference: the requested branch's ready head and head, the
// default branch's head and ready head, then the closest two before and two
// after the target in time. A base need not be an ancestor: the result is
// exact for any base.
func hybridCandidates(r control.Repository, target control.Version, group string, now time.Time) []control.Version {
	state := r.Scope(group)
	indexed := func(sha string) (control.Version, bool) {
		v, ok := r.ScopedVersion(group, sha)
		return v, ok && sha != target.Commit && v.Generation != 0 && !v.LinkUnavailable
	}
	out := []control.Version{}
	pick := map[string]bool{}
	add := func(sha string) {
		if sha == "" || pick[sha] || len(out) >= hybridMaxCandidates {
			return
		}
		if v, ok := indexed(sha); ok {
			pick[sha] = true
			out = append(out, v)
		}
	}
	for _, branch := range []string{target.Branch, r.DefaultBranch} {
		if branch == "" {
			continue
		}
		ready := r.ReadyHeads[branch].Candidates(now)
		if branch == target.Branch {
			for _, sha := range ready {
				add(sha)
			}
			add(state.Heads[branch])
		} else {
			add(state.Heads[branch])
			for _, sha := range ready {
				add(sha)
			}
		}
	}
	var all []control.Version
	for _, v := range state.Versions {
		if iv, ok := indexed(v.Commit); ok {
			all = append(all, iv)
		}
	}
	at := versionStamp(target)
	sort.Slice(all, func(i, j int) bool { return versionStamp(all[i]).Before(versionStamp(all[j])) })
	var before, after []control.Version
	for _, v := range all {
		if versionStamp(v).After(at) {
			after = append(after, v)
		} else {
			before = append(before, v)
		}
	}
	for i := len(before) - 1; i >= 0 && i >= len(before)-2; i-- {
		add(before[i].Commit)
	}
	for i := 0; i < len(after) && i < 2; i++ {
		add(after[i].Commit)
	}
	return out
}

// groupPaths are a group's registered paths (none for a full repository:
// the whole tree).
func groupPaths(r control.Repository, group string) []string {
	for _, g := range r.PathGroups {
		if g.Name == group {
			return g.Paths
		}
	}
	return nil
}

// diffPaths are the paths to compare: the whole group — never only the
// request's paths, whose ancestors (turned into a link) or link targets
// elsewhere would go unseen — plus what the base's links expanded the group to.
// A full repository compares its whole tree. Changes outside the request's
// paths are filtered out later (groupChanges), so one cached list serves
// every request.
func diffPaths(group []string, links *gitstore.LinkSnapshot) []string {
	if len(group) == 0 {
		return nil
	}
	out := append([]string(nil), group...)
	if links != nil {
		out = append(out, links.Paths...)
	}
	sort.Strings(out)
	unique := out[:0]
	for i, p := range out {
		if i == 0 || p != out[i-1] {
			unique = append(unique, p)
		}
	}
	return unique
}

// groupChanges refuses changes the base's index cannot be corrected for and
// keeps the changes inside the request's paths. Refused: any symlink changed
// (anywhere: it may be an ancestor of a requested path or a step of another
// link); a change at or below the target of a link the request can see (its
// alias inside the requested paths, or a requested path inside its alias),
// which the base answered under the alias. Links whose expansion failed have
// no target to follow.
func groupChanges(paths []string, links *gitstore.LinkSnapshot, changes []gitstore.TreeChange) ([]gitstore.TreeChange, string) {
	inPaths := func(p string) bool {
		if len(paths) == 0 {
			return true
		}
		for _, q := range paths {
			if control.PathContains(q, p) {
				return true
			}
		}
		return false
	}
	visible := func(alias string) bool {
		if inPaths(alias) {
			return true
		}
		for _, q := range paths {
			if control.PathContains(alias, q) {
				return true
			}
		}
		return false
	}
	targets := map[string]bool{}
	if links != nil {
		for alias, l := range links.Links {
			if l.FollowError == "" && visible(alias) {
				targets[l.Target] = true
			}
		}
	}
	for _, c := range changes {
		if c.OldMode == "120000" || c.NewMode == "120000" {
			return nil, "symlink_changed"
		}
		if links != nil {
			if _, ok := links.Links[c.Path]; ok && visible(c.Path) {
				return nil, "symlink_target_changed"
			}
		}
		if len(targets) == 0 {
			continue
		}
		if targets[""] || targets["."] {
			return nil, "symlink_target_changed" // a link to the repository root
		}
		for at := c.Path; ; at = path.Dir(at) {
			if targets[at] {
				return nil, "symlink_target_changed"
			}
			if !strings.Contains(at, "/") {
				break
			}
		}
	}
	var in []gitstore.TreeChange
	for _, c := range changes {
		if inPaths(c.Path) {
			in = append(in, c)
		}
	}
	return in, ""
}

// changeCounts counts the files to read (added or modified regular files)
// and the paths to exclude from the base: every changed path, additions too
// (another group's base may already have the file; excluding a path a base
// lacks is harmless).
func changeCounts(changes []gitstore.TreeChange) (scan, exclude int) {
	for _, c := range changes {
		exclude++
		if regularFile(c.NewMode) {
			scan++
		}
	}
	return scan, exclude
}

// limits applies the limits over all groups (paths shared by overlapping
// groups count once) and fills exclude and scan; it returns the reason to
// decline or "".
func (p *hybridPlan) limits() string {
	exclude := map[string]bool{}
	scan := map[string]bool{}
	changed := map[string]bool{}
	for _, scope := range p.scopes {
		for _, c := range p.changes[scope.name] {
			changed[c.Path] = true
			exclude[c.Path] = true
			if c.NewMode == "100644" || c.NewMode == "100755" {
				scan[c.Path] = true
			}
		}
	}
	if p.docs > 0 && p.docs < hybridMinDocuments {
		return "small_repository"
	}
	if len(scan) > hybridMaxScanFiles || len(exclude) > hybridMaxExclude {
		return "too_many_changes"
	}
	if p.docs > 0 && len(changed)*100 > p.docs*hybridMaxChangedShare {
		return "changed_share"
	}
	p.scan = len(scan)
	p.exclude = p.exclude[:0]
	for path := range exclude {
		p.exclude = append(p.exclude, path)
	}
	sort.Strings(p.exclude)
	return ""
}

// hybridDiffTimeout bounds one shared change-list computation; it does not
// end with the caller that started it.
const hybridDiffTimeout = 10 * time.Second

// diffCached compares a group's trees at base and target under paths, cached.
// The paths are part of the key: a list computed for one directory must not
// answer a wider search.
func (s *Service) diffCached(ctx context.Context, r control.Repository, group string, paths []string, base, target string) ([]gitstore.TreeChange, error) {
	key := r.Name + "\x00" + group + "\x00" + base + "\x00" + target + "\x00" + strings.Join(paths, "\x00")
	if v, ok := s.hybridCache().get(key); ok {
		return v.([]gitstore.TreeChange), nil
	}
	value, err := s.hybridFlight().do(ctx, key, func() (any, error) {
		run, cancel := context.WithTimeout(context.WithoutCancel(ctx), hybridDiffTimeout)
		defer cancel()
		store := s.gitFor(r)
		if group != "" {
			var err error
			if store, err = store.ForGroup(r.Name, group); err != nil {
				return nil, err
			}
		}
		changes, err := store.DiffTree(run, r.Name, base, target, paths, hybridMaxScanFiles+hybridMaxExclude)
		if err != nil {
			return nil, err
		}
		size := 64
		for _, c := range changes {
			size += len(c.Path) + 120
		}
		s.hybridCache().put(key, changes, size)
		return changes, nil
	})
	if err != nil {
		return nil, err
	}
	return value.([]gitstore.TreeChange), nil
}

// scanChanged matches the target's added and modified files. Small change
// sets are read here (and their contents cached by object id); larger ones are
// scanned by the isolated worker under its own limits. A path shared by
// overlapping groups is read once.
func (s *Service) scanChanged(ctx context.Context, name string, p *hybridPlan, pattern zoektclient.Pattern, filesOnly bool) (unindexed.Result, error) {
	deadline := time.Now().Add(unindexedScanBudget)
	if d, ok := ctx.Deadline(); ok && d.Add(-unindexedReserve).Before(deadline) {
		deadline = d.Add(-unindexedReserve)
	}
	req := unindexed.Request{Repo: name, Commit: p.target.Commit, Pattern: pattern, FilesOnly: filesOnly, Deadline: deadline, Limits: unindexed.Limits{MaxScanBytes: hybridMaxScanBytes}}
	if p.scan == 0 {
		return unindexed.Result{Stats: unindexed.Stats{StopReason: "complete"}}, nil
	}
	if p.scan <= hybridLightFiles {
		files, err := s.changedContents(ctx, p)
		if err == nil {
			return unindexed.ScanFiles(ctx, req, files)
		}
		if !errors.Is(err, errHybridTooLarge) {
			return unindexed.Result{}, err
		}
	}
	seen := map[string]bool{}
	for _, scope := range p.scopes {
		var changed []string
		for _, c := range p.changes[scope.name] {
			if regularFile(c.NewMode) && !seen[c.Path] {
				seen[c.Path] = true
				changed = append(changed, c.Path)
			}
		}
		if len(changed) == 0 {
			continue
		}
		store := s.gitFor(p.repo)
		if scope.name != "" {
			var err error
			if store, err = store.ForGroup(name, scope.name); err != nil {
				return unindexed.Result{}, err
			}
		}
		dir, git, err := store.ObjectDir(ctx, name, p.target.Commit)
		if err != nil {
			return unindexed.Result{}, err
		}
		req.Git = git
		req.Groups = append(req.Groups, unindexed.Group{Name: scope.name, Dir: dir, Paths: changed})
	}
	result, err := s.scanUnindexed(ctx, req)
	if err == nil && len(result.Stats.UncoveredGroups)+result.Stats.MissingObjects > 0 {
		return result, errors.New("changed files are not local")
	}
	return result, err
}

func regularFile(mode string) bool { return mode == "100644" || mode == "100755" }

var errHybridTooLarge = errors.New("changed files exceed the in-process limit")

// changedContents reads the added and modified files of the target, using
// the content cache for small files.
func (s *Service) changedContents(ctx context.Context, p *hybridPlan) ([]unindexed.File, error) {
	var files []unindexed.File
	total := 0
	seen := map[string]bool{}
	type cached struct {
		oid     string
		content []byte
	}
	var read []cached
	for _, scope := range p.scopes {
		var entries []gitstore.Entry
		for _, c := range p.changes[scope.name] {
			if !regularFile(c.NewMode) || seen[c.Path] {
				continue
			}
			seen[c.Path] = true
			if v, ok := s.hybridCache().get("blob\x00" + c.NewOID); ok {
				content := v.([]byte)
				if total += len(content); total > hybridLightBytes {
					return nil, errHybridTooLarge
				}
				files = append(files, unindexed.File{Paths: []string{c.Path}, Content: content})
				continue
			}
			entries = append(entries, gitstore.Entry{Path: c.Path, Kind: "file", BlobOID: c.NewOID})
		}
		if len(entries) == 0 {
			continue
		}
		store := s.gitFor(p.repo)
		if scope.name != "" {
			var err error
			if store, err = store.ForGroup(p.repo.Name, scope.name); err != nil {
				return nil, err
			}
		}
		err := store.VisitBlobs(ctx, p.repo.Name, p.target.Commit, entries, 2<<20, func(e gitstore.Entry, content []byte) error {
			if content == nil {
				return nil // over the file limit: skipped, as indexing skips it
			}
			if total += len(content); total > hybridLightBytes {
				return errHybridTooLarge
			}
			files = append(files, unindexed.File{Paths: []string{e.Path}, Content: content})
			read = append(read, cached{e.BlobOID, content})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	// Contents are cached only for small change sets.
	if total <= hybridCacheContentSize {
		for _, c := range read {
			s.hybridCache().put("blob\x00"+c.oid, c.content, len(c.content)+64)
		}
	}
	return files, nil
}

// Display limits of indexed search, shared by the merged answer.
const (
	hybridShownFiles = 100
	hybridShownLines = 1000
)

// mergeHybrid combines the bases' answer (without the changed paths) and the
// changed files' answer into the target's, in the indexed search's shape:
// changed files first, within the same display limits (files, matched lines)
// and response size budget.
func mergeHybrid(baseOut any, delta unindexed.Result, p *hybridPlan, filesOnly bool) (any, error) {
	body, ok := baseOut.(map[string]any)
	if !ok {
		return nil, errors.New("unexpected base answer")
	}
	native, _ := body["Result"].(map[string]any)
	meta, _ := body["Meta"].(map[string]any)
	if native == nil || meta == nil {
		return nil, errors.New("unexpected base answer")
	}
	raw, err := json.Marshal(delta.Files)
	if err != nil {
		return nil, err
	}
	var deltaFiles []any
	if err = json.Unmarshal(raw, &deltaFiles); err != nil {
		return nil, err
	}
	baseFiles, _ := native["Files"].([]any)
	// A base answer reduced to files (response size) reduces the changed
	// files' answer the same way, so every file has the same shape.
	baseReduced, _ := meta["FilesOnly"].(bool)
	baseReduced = baseReduced && !filesOnly
	files := []any{}
	shown := 0
	named := map[string]bool{}
	for _, f := range append(deltaFiles, baseFiles...) {
		m, ok := f.(map[string]any)
		if !ok {
			continue
		}
		// The target's own file wins over a base's (bases exclude changed
		// paths; this keeps one answer per path regardless).
		if name, _ := m["FileName"].(string); name != "" {
			if named[name] {
				continue
			}
			named[name] = true
		}
		if len(files) >= hybridShownFiles || (!filesOnly && !baseReduced && shown >= hybridShownLines) {
			break
		}
		m["Version"] = p.target.Commit
		if baseReduced {
			m["LineMatches"] = nil
		} else if !filesOnly {
			lines, _ := m["LineMatches"].([]any)
			if room := hybridShownLines - shown; len(lines) > room {
				m["LineMatches"] = lines[:room]
				lines = lines[:room]
			}
			shown += len(lines)
		}
		files = append(files, m)
	}
	num := func(k string) float64 { return number(native[k]) }
	fileCount := num("FileCount") + float64(delta.FileCount)
	matchCount := num("MatchCount") + float64(delta.MatchCount)
	native["Files"], native["FileCount"], native["MatchCount"] = files, fileCount, matchCount
	partial, _ := meta["Partial"].(bool)
	reasons, _ := meta["PartialReasons"].([]string)
	if delta.Stats.StopReason != "complete" && !slices.Contains(reasons, PartialScanStopped) {
		reasons = append(reasons, PartialScanStopped)
	}
	if matchCount >= 10000 && !slices.Contains(reasons, PartialMatchLimit) {
		reasons = append(reasons, PartialMatchLimit)
	}
	partial = partial || len(reasons) > 0
	if len(reasons) > 0 {
		meta["PartialReasons"] = reasons
		if _, ok := meta["Hint"]; !ok || delta.Stats.StopReason != "complete" {
			meta["Hint"] = hybridHint(reasons, delta.Stats.StopReason, native)
		}
	}
	truncated, _ := meta["Truncated"].(bool)
	truncated = truncated || fileCount > float64(len(files)) || (!filesOnly && matchCount > float64(shown))
	state := "ok"
	if partial {
		state = "partial"
	}
	meta["Commit"], meta["Partial"], meta["Truncated"], meta["Status"] = p.target.Commit, partial, truncated, state
	delete(meta, "ServedHead")
	base, bases := p.baseCommit()
	info := map[string]any{"Base": base, "ChangedFiles": p.scan, "ExcludedFiles": len(p.exclude), "ScannedFiles": delta.Stats.ScannedFiles, "StopReason": delta.Stats.StopReason}
	if bases != nil {
		info["Bases"] = bases
	}
	meta["Hybrid"] = info
	return fitResponse(body, filesOnly)
}

// fitResponse applies indexed search's response budget to a merged answer:
// drop context lines, then matched lines (files only).
func fitResponse(body map[string]any, filesOnly bool) (any, error) {
	meta := body["Meta"].(map[string]any)
	files, _ := body["Result"].(map[string]any)["Files"].([]any)
	for attempt := 0; ; attempt++ {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		if len(data) <= zoektclient.MaxResponseBytes {
			return body, nil
		}
		if attempt == 2 {
			return nil, errors.New("merged answer exceeds the response budget")
		}
		meta["Truncated"] = true
		meta["TruncationReason"] = "response_bytes"
		meta["FilesOnly"] = attempt == 1 || filesOnly
		for _, f := range files {
			m, _ := f.(map[string]any)
			if m == nil {
				continue
			}
			if attempt == 1 {
				m["LineMatches"] = nil
				continue
			}
			lines, _ := m["LineMatches"].([]any)
			for _, l := range lines {
				if lm, ok := l.(map[string]any); ok {
					delete(lm, "Before")
					delete(lm, "After")
				}
			}
		}
	}
}

// hybridCache is a byte-bounded LRU with expiry for change lists and small
// file contents (keys are content-addressed or commit-pinned, so entries
// never go stale; expiry only bounds memory over time).
type hybridLRU struct {
	mu    sync.Mutex
	items map[string]*list.Element
	order *list.List
	bytes int
}

type hybridEntry struct {
	key   string
	value any
	size  int
	at    time.Time
}

func (s *Service) hybridCache() *hybridLRU {
	s.hybridOnce2.Do(func() { s.hybridLRU = &hybridLRU{items: map[string]*list.Element{}, order: list.New()} })
	return s.hybridLRU
}

func (c *hybridLRU) get(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.items[key]
	if !ok {
		return nil, false
	}
	entry := e.Value.(*hybridEntry)
	if time.Since(entry.at) > hybridCacheTTL {
		c.remove(e)
		return nil, false
	}
	c.order.MoveToFront(e)
	return entry.value, true
}

func (c *hybridLRU) put(key string, value any, size int) {
	if size > hybridCacheBytes/4 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.items[key]; ok {
		c.remove(e)
	}
	c.items[key] = c.order.PushFront(&hybridEntry{key, value, size, time.Now()})
	c.bytes += size
	for c.bytes > hybridCacheBytes {
		c.remove(c.order.Back())
	}
}

func (c *hybridLRU) remove(e *list.Element) {
	entry := e.Value.(*hybridEntry)
	delete(c.items, entry.key)
	c.order.Remove(e)
	c.bytes -= entry.size
}

// hybridCall is one in-flight computation shared by concurrent callers.
type hybridCall struct {
	done  chan struct{}
	value any
	err   error
}

type hybridGroup struct {
	mu    sync.Mutex
	calls map[string]*hybridCall
}

func (s *Service) hybridFlight() *hybridGroup {
	s.hybridOnce3.Do(func() { s.hybridCalls = &hybridGroup{calls: map[string]*hybridCall{}} })
	return s.hybridCalls
}

func (g *hybridGroup) do(ctx context.Context, key string, fn func() (any, error)) (any, error) {
	g.mu.Lock()
	c, ok := g.calls[key]
	if !ok {
		c = &hybridCall{done: make(chan struct{})}
		g.calls[key] = c
		g.mu.Unlock()
		// fn does not depend on this caller's context (see diffCached) and
		// runs on its own, so every caller may leave when its context ends;
		// the call is always finished and forgotten, even if fn panics.
		go func() {
			defer func() {
				if p := recover(); p != nil {
					c.err = fmt.Errorf("hybrid computation failed: %v", p)
				}
				g.mu.Lock()
				delete(g.calls, key)
				g.mu.Unlock()
				close(c.done)
			}()
			c.value, c.err = fn()
		}()
	} else {
		g.mu.Unlock()
	}
	select {
	case <-c.done:
		return c.value, c.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// hybridHint explains a partial hybrid answer; a stopped scan of the changed
// files comes first because it is specific to hybrid search.
func hybridHint(reasons []string, stop string, native map[string]any) string {
	if slices.Contains(reasons, PartialScanStopped) {
		return "The files changed since the indexed commit were scanned and the scan stopped early (" + stop + "); changed files after that point were not searched. Narrow paths or globs, or search again once this commit is indexed."
	}
	return partialHint(reasons, native)
}

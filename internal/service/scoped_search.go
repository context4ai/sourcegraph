package service

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"

	"strings"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/stagetime"
	"github.com/context4ai/sourcegraph/internal/zoektclient"
)

type selectedScope struct {
	name    string
	paths   []string
	version control.Version
	// gitEpoch is the repository's Git directory generation when selected.
	gitEpoch int
}

func queryPaths(paths []string) ([]string, error) {
	if len(paths) > 64 {
		return nil, contract.Fail("INVALID_PATHS", "Choose at most 64 relative directories.", 400)
	}
	out := make([]string, 0, len(paths))
	seen := map[string]bool{}
	whole := false
	for _, original := range paths {
		// rg-style spellings: "./src", "src/" and "." or "./" (the whole repository).
		p := original
		for strings.HasPrefix(p, "./") {
			p = p[2:]
		}
		if p != "/" {
			p = strings.TrimRight(p, "/")
		}
		if p == "." || (p == "" && strings.HasPrefix(original, ".")) {
			whole = true
			continue
		}
		if gitstore.ValidatePath(p, false) != nil {
			return nil, contract.Fail("INVALID_PATHS", "Use repository-relative directories.", 400)
		}
		for _, part := range strings.Split(p, "/") {
			if strings.EqualFold(part, ".git") {
				return nil, contract.Fail("INVALID_PATHS", "Git metadata cannot be queried.", 400)
			}
		}
		if !seen[p] {
			out = append(out, p)
			seen[p] = true
		}
	}
	if whole {
		return []string{}, nil
	}
	sort.Strings(out)
	return out, nil
}

// groupLabel names a path group in messages; the unnamed group is the whole repository.
func groupLabel(name string) string {
	if name == "" {
		return "The repository"
	}
	return "Group " + name
}

// Paths narrow registered coverage; a broader parent selects its registered children.
// Every requested path must intersect coverage so typos cannot silently appear empty.
func selectScopes(r control.Repository, sha string, paths []string) ([]selectedScope, error) {
	scopes, err := selectScopesAt(r, sha, paths)
	for i := range scopes {
		scopes[i].gitEpoch = r.GitEpoch
	}
	return scopes, err
}

func selectScopesAt(r control.Repository, sha string, paths []string) ([]selectedScope, error) {
	paths, err := queryPaths(paths)
	if err != nil {
		return nil, err
	}
	if r.EffectiveIndexMode() == control.IndexModeFull {
		v, ok := r.Version(sha)
		if !ok {
			return nil, contract.Fail("REVISION_NOT_ELIGIBLE", "Commit is outside the current policy.", 404)
		}
		return []selectedScope{{paths: paths, version: v}}, nil
	}
	matched := make([]bool, len(paths))
	out := []selectedScope{}
	for _, group := range r.PathGroups {
		registeredPaths := group.Paths
		if v, ok := r.ScopedVersion(group.Name, sha); ok && v.Links != nil {
			registeredPaths = v.Links.Paths
		}
		coverage := []string{}
		if len(paths) == 0 {
			coverage = append(coverage, registeredPaths...)
		} else {
			for i, p := range paths {
				for _, registered := range registeredPaths {
					if control.PathContains(registered, p) {
						coverage = append(coverage, p)
						matched[i] = true
					} else if control.PathContains(p, registered) {
						coverage = append(coverage, registered)
						matched[i] = true
					}
				}
			}
		}
		if len(coverage) == 0 {
			continue
		}
		v, ok := r.ScopedVersion(group.Name, sha)
		if !ok {
			return nil, contract.Fail("SCOPE_NOT_READY", groupLabel(group.Name)+" has not synchronized commit "+sha+"; synchronize that group first.", 409)
		}
		out = append(out, selectedScope{name: group.Name, paths: coverage, version: v})
	}
	for i, ok := range matched {
		if !ok {
			for _, group := range r.PathGroups {
				if v, exists := r.ScopedVersion(group.Name, sha); exists && v.LinkUnavailable {
					return nil, contract.Fail("SCOPE_NOT_READY", "A snapshot manifest is unavailable; expanded path coverage is unknown.", 409)
				}
			}
			return nil, contract.Fail("PATH_NOT_REGISTERED", "Path is outside registered coverage: "+paths[i], 400)
		}
	}
	if len(out) == 0 {
		return nil, contract.Fail("PATH_NOT_REGISTERED", "No registered groups cover this request.", 400)
	}
	return out, nil
}
func pathFilter(q string, paths []string) string {
	if len(paths) == 0 {
		return q
	}
	parts := []string{}
	for _, p := range paths {
		parts = append(parts, "file:"+zoektclient.QuoteQuery("^"+regexp.QuoteMeta(p)+"(/|$)"))
	}
	return "( " + q + " ) ( case:yes ( " + strings.Join(parts, " or ") + " ) )"
}

// Search runs an rg-style search at one commit; the engine query is generated
// here, never supplied by the caller.
func (s *Service) Search(ctx context.Context, name string, req contract.SearchRequest) (out any, err error) {
	start := time.Now()
	stagetime.Enter(ctx, "search")
	revision := req.Revision
	// A search answered by scanning Git is counted apart, so its latency does
	// not blur indexed search's.
	op := "search"
	defer func() {
		failed, warned := outcome(err)
		kind := "branch"
		if prepareSHA.MatchString(revision) {
			kind = "sha"
		}
		s.metrics.ObserveSearch(name, op, kind, start, failed, warned)
		s.logQuery(ctx, name, op, start, map[string]any{"revision": revision, "pattern": req.Pattern, "fixed_strings": req.FixedStrings, "ignore_case": req.IgnoreCase, "glob": req.Glob, "paths": req.Paths, "output": req.Output}, err)
	}()
	if req.Output != "" && req.Output != "content" && req.Output != "files" {
		return nil, contract.Fail("INVALID_OUTPUT", "output must be content or files.", 400)
	}
	pattern := zoektclient.Pattern{Text: req.Pattern, FixedStrings: req.FixedStrings, IgnoreCase: req.IgnoreCase, Globs: req.Glob}
	options := zoektclient.DisplayOptions{FilesOnly: req.Output == "files", Pattern: &pattern}
	paths, e := queryPaths(req.Paths)
	if e != nil {
		return nil, e
	}
	q, e := zoektclient.PatternQuery(pattern)
	if e != nil {
		return nil, e
	}
	// Answers, in order: (1) the commit's own index; (2) hybrid: a nearby
	// indexed commit plus the files that differ, exact and fast; (3) for a
	// branch, the branch's last indexed head (ServedHead); (4) scanning the
	// commit's files; (5) REVISION_NOT_SEARCHABLE.
	indexed := func(readyHead bool, v *control.Version) (any, error) {
		stagetime.Enter(ctx, "lock_wait")
		s.mu.RLock()
		defer s.mu.RUnlock()
		stagetime.Enter(ctx, "search_indexed")
		return s.searchIndexedAt(ctx, name, revision, q, options, paths, v, readyHead)
	}
	var v control.Version
	out, err = indexed(false, &v)
	if err == nil || v.Commit == "" || !indexMissing(err) {
		return out, err
	}
	stagetime.Enter(ctx, "search_hybrid")
	if hybrid, ok := s.searchHybrid(ctx, name, req, pattern, q, options, paths); ok {
		op = "search_hybrid"
		return hybrid, nil
	}
	if v.Branch != "" {
		var ready control.Version
		if out, err = indexed(true, &ready); err == nil || !indexMissing(err) {
			return out, err
		}
	}
	if s.Git == nil {
		return out, err
	}
	// No index answers this commit here: scan its Git contents, without
	// holding the service lock.
	op = "search_unindexed"
	stagetime.Enter(ctx, "search_unindexed")
	return s.searchUnindexed(ctx, name, req, pattern, paths)
}

// indexMissing reports the refusals an unindexed scan can still answer: the
// commit is synchronized but its index is not built or loaded here.
func indexMissing(err error) bool {
	switch errorCode(err) {
	case "INDEX_NOT_READY", "SCOPE_NOT_READY":
		return true
	}
	return false
}

// searchIndexed answers from the index (or a branch's ready head); v is the
// version it tried. The caller holds s.mu.
func (s *Service) searchIndexed(ctx context.Context, name, revision, q string, options zoektclient.DisplayOptions, paths []string, tried *control.Version) (any, error) {
	return s.searchIndexedAt(ctx, name, revision, q, options, paths, tried, true)
}

// searchIndexedAt answers from the index of revision; readyHead lets a branch
// request fall back to the branch's ready head.
func (s *Service) searchIndexedAt(ctx context.Context, name, revision, q string, options zoektclient.DisplayOptions, paths []string, tried *control.Version, readyHead bool) (any, error) {
	r, e := s.Repo(ctx, name)
	if e != nil {
		return nil, e
	}
	v, e := eligible(r, revision)
	if e != nil {
		return nil, e
	}
	*tried = v
	base := r
	var scopes []selectedScope
	var targets []zoektclient.Target
	var coverage, groups []string
	docs := 0
	// The newest head answers when this instance can search it; otherwise a
	// branch request answers from the branch's ready head (still indexing,
	// or published by another instance and not loaded here yet).
	answer := func(at control.Version) error {
		var e error
		if r, e = s.contentRepository(base, at.Commit); e != nil {
			return e
		}
		if scopes, e = selectScopes(r, at.Commit, paths); e != nil {
			return e
		}
		targets, coverage, groups, docs = make([]zoektclient.Target, 0, len(scopes)), []string{}, []string{}, 0
		for _, scope := range scopes {
			if scope.version.Generation == 0 || scope.version.LinkUnavailable {
				return contract.Fail("INDEX_NOT_READY", groupLabel(scope.name)+" is not indexed at "+at.Commit+"; request preparation for this commit.", 409)
			}
			target := zoektclient.Target{Repo: name, Commit: at.Commit, RepositoryID: scope.version.Generation, Group: scope.name}
			loaded, e := s.Engine.Loaded(ctx, target, scope.version.Shards, scope.version.Files)
			if e != nil {
				return e
			}
			if !loaded {
				return contract.Fail("INDEX_NOT_READY", "A selected group's complete index is not loaded.", 409)
			}
			targets = append(targets, target)
			coverage = append(coverage, scope.paths...)
			groups = append(groups, scope.name)
			docs += scope.version.Files
		}
		v = at
		return nil
	}
	if readyHead {
		e = withReadyFallback(base, v, answer)
	} else {
		e = answer(v)
	}
	if e != nil {
		return nil, e
	}
	return s.runIndexedSearch(ctx, name, r, v, scopes, targets, coverage, groups, docs, q, options, paths)
}

// runIndexedSearch searches the given engine targets (one per selected scope)
// and returns the answer in the query API's shape for version v.
func (s *Service) runIndexedSearch(ctx context.Context, name string, r control.Repository, v control.Version, scopes []selectedScope, targets []zoektclient.Target, coverage, groups []string, docs int, q string, options zoektclient.DisplayOptions, paths []string) (any, error) {
	// Monorepo snapshots are already physically restricted. Only add a query
	// predicate for an explicit narrower request, preserving the query budget.
	if len(paths) > 0 {
		q = pathFilter(q, coverage)
	}
	result, e := s.Engine.SearchManyWithOptions(ctx, targets, q, options)
	if e != nil {
		return nil, e
	}
	var native map[string]any
	if e = json.Unmarshal(result, &native); e != nil {
		return nil, e
	}
	if files, ok := native["Files"].([]any); ok {
		for _, f := range files {
			m := f.(map[string]any)
			fileCoverage := coverage
			engineName, _ := m["Repository"].(string)
			for i, target := range targets {
				if target.EngineName() == engineName {
					fileCoverage = scopes[i].paths
					break
				}
			}
			if len(fileCoverage) > 0 {
				path, _ := m["FileName"].(string)
				allowed := false
				for _, p := range fileCoverage {
					if control.PathContains(p, path) {
						allowed = true
						break
					}
				}
				if !allowed {
					return nil, contract.Fail("ENGINE_SCOPE_MISMATCH", "Engine returned a file outside selected paths.", 502)
				}
			}
			// Preserve engine identity until canonicalization.
		}
	}
	num := func(k string) float64 { return number(native[k]) }
	displayed := 0
	if files, ok := native["Files"].([]any); ok {
		displayed = len(files)
	}
	reasons := partialReasons(native)
	partial := len(reasons) > 0
	responseTruncated, _ := native["ResponseTruncated"].(bool)
	filesOnly, _ := native["ResponseFilesOnly"].(bool)
	delete(native, "ResponseTruncated")
	delete(native, "ResponseFilesOnly")
	truncated := responseTruncated || num("FileCount") > float64(displayed) || num("MatchCount") > 1000
	state := "ok"
	if partial {
		state = "partial"
	}
	for _, key := range []string{"RepoURLs", "LineFragments"} {
		if values, ok := native[key].(map[string]any); ok {
			for _, target := range targets {
				if value, exists := values[target.EngineName()]; exists {
					native[key] = map[string]any{name: value}
					break
				}
			}
		}
	}
	meta := map[string]any{"Protocol": "zoekt-single-repo-v1", "Status": state, "Partial": partial, "Truncated": truncated, "Commit": v.Commit, "Repository": name, "Coverage": map[string]any{"Profile": "text-no-ctags", "IndexedDocuments": docs, "CompleteRepository": false, "IndexMode": r.EffectiveIndexMode(), "Paths": coverage, "Groups": groups}}
	if partial {
		meta["PartialReasons"] = reasons
		meta["Hint"] = partialHint(reasons, native)
	}
	for k, value := range linkCoverage(scopes) {
		meta["Coverage"].(map[string]any)[k] = value
	}
	if v.Served != nil {
		meta["ServedHead"] = v.Served
	}
	if e := canonicalSearchFiles(native, targets, scopes); e != nil {
		return nil, e
	}
	// Never report fewer files than the answer holds.
	if files, ok := native["Files"].([]any); ok && number(native["FileCount"]) < float64(len(files)) {
		native["FileCount"] = float64(len(files))
	}
	if filesOnly {
		meta["FilesOnly"] = true
	}
	if responseTruncated {
		meta["TruncationReason"] = "response_bytes"
		meta["FilesOnly"] = filesOnly
	}
	return map[string]any{"Result": native, "Meta": meta}, nil
}

// Partial reasons of an indexed search (Meta.PartialReasons).
const (
	PartialDeadline         = "deadline"          // the engine's time limit stopped it before every candidate file or shard was checked
	PartialMatchLimit       = "match_limit"       // the internal match budget (10000) was reached
	PartialEngineError      = "engine_error"      // an index shard failed
	PartialFilterCandidates = "filter_candidates" // word-boundary or glob verification left engine candidates unchecked
	PartialSkipped          = "files_skipped"     // the engine skipped files for another limit
	PartialScanStopped      = "scan_stopped"      // hybrid search: the scan of files changed since the index stopped early
)

// partialReasons says why an engine answer is incomplete; none means complete
// within the engine's limits (not that the whole repository was covered).
func partialReasons(native map[string]any) []string {
	num := func(k string) float64 { return number(native[k]) }
	var out []string
	if num("Crashes") > 0 {
		out = append(out, PartialEngineError)
	}
	// The engine counts a shard it never started because the time ran out
	// as ShardsSkipped: a deadline, not the match budget.
	if num("FilesSkippedDueToCancellation") > 0 || num("ShardsSkipped") > 0 {
		out = append(out, PartialDeadline)
	}
	if num("MatchCount") >= 10000 {
		out = append(out, PartialMatchLimit)
	}
	if more, _ := native["MoreCandidates"].(bool); more {
		out = append(out, PartialFilterCandidates)
	}
	if len(out) == 0 && num("FilesSkipped") > 0 {
		out = append(out, PartialSkipped)
	}
	return out
}

// partialHint tells the caller what to do with an incomplete answer.
func partialHint(reasons []string, native map[string]any) string {
	num := func(k string) float64 { return number(native[k]) }
	for _, r := range reasons {
		switch r {
		case PartialDeadline:
			unchecked := fmt.Sprintf("%d candidate files", int(num("FilesSkippedDueToCancellation")))
			if num("FilesSkippedDueToCancellation") == 0 {
				unchecked = fmt.Sprintf("%d index shards", int(num("ShardsSkipped")))
			}
			return "The search reached its time limit with " + unchecked + " unchecked, so results can differ between runs and missing files are not absent. Narrow it: add paths or -g globs, use a fixed string (-F) or a more specific term."
		case PartialFilterCandidates:
			return fmt.Sprintf("Word-boundary or glob verification checked %d candidate files and more remain unchecked; missing files are not absent. Narrow it with paths or -g globs, or search the terms separately.", int(num("CandidatesChecked")))
		case PartialMatchLimit:
			return "Too many matches (internal budget 10000); results are incomplete. Use a more specific pattern or narrow paths."
		case PartialEngineError:
			return "An index shard failed during the search; retry, and report it if it repeats."
		}
	}
	return "The engine skipped some files; results are incomplete. Narrow paths or the pattern."
}

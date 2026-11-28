package service

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/sourcegraph/zoekt"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/indexer"
	"github.com/context4ai/sourcegraph/internal/unindexed"
	"github.com/context4ai/sourcegraph/internal/zoektclient"
)

// hybridFixture: base (indexed) and target (not indexed) commits of one
// repository; the target modifies, deletes and adds files.
func hybridFixture(t *testing.T) (*Service, *readManyStore, string, string) {
	t.Helper()
	saved := hybridMinDocuments
	hybridMinDocuments = 0
	t.Cleanup(func() { hybridMinDocuments = saved })
	files := map[string]string{"src/a.go": "Needle in base\n", "src/b.go": "Needle unchanged\n", "src/c.go": "Needle deleted\n"}
	for i := 0; i < 40; i++ {
		files["fill/f"+string(rune('a'+i%26))+string(rune('a'+i/26))+".txt"] = "filler\n"
	}
	s, db, path, base := readManyFixture(t, files)
	delete(files, "src/c.go")
	files["src/a.go"] = "Needle in target\n"
	files["src/d.go"] = "Needle added\n"
	tree := readManyTree(t, path, files)
	target := readManyGit(t, path, "", "commit-tree", tree, "-p", base, "-m", "target")
	readManyGit(t, path, "", "update-ref", "refs/heads/main", target)
	a, err := (indexer.Builder{Root: s.Root}).Build(context.Background(), zoektclient.Target{Repo: "org/repo", Commit: base, RepositoryID: 21}, indexer.Options{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r := db.repo
	// As synchronization does: the indexed head becomes the ready head before
	// the branch moves to the new commit.
	baseVersion := control.Version{Commit: base, Time: now.Add(-time.Hour), ObservedAt: now.Add(-time.Hour), Generation: 21, Files: a.Documents, Shards: len(a.Shards), LinkFormat: 1}
	r.Heads = map[string]string{"main": base}
	r.Versions = []control.Version{baseVersion}
	noteReadyHeads(&r)
	r.Heads = map[string]string{"main": target}
	r.Versions = []control.Version{{Commit: target, Time: now, ObservedAt: now}, baseVersion}
	noteReadyHeads(&r)
	db.repo = r
	s.Engine = zoektclient.NewLocal(s.Root)
	t.Cleanup(s.Engine.Close)
	return s, db, base, target
}

func answerLines(t *testing.T, out any) []string {
	t.Helper()
	body := out.(map[string]any)
	meta := body["Meta"].(map[string]any)
	var lines []string
	for _, f := range body["Result"].(map[string]any)["Files"].([]any) {
		m := f.(map[string]any)
		if m["Version"] != meta["Commit"] {
			t.Fatalf("file version %v, answer %v", m["Version"], meta["Commit"])
		}
		for _, l := range m["LineMatches"].([]any) {
			raw, _ := base64.StdEncoding.DecodeString(l.(map[string]any)["Line"].(string))
			lines = append(lines, m["FileName"].(string)+":"+strings.TrimSpace(string(raw)))
		}
	}
	sort.Strings(lines)
	return lines
}

// A commit without an index is answered from the indexed base plus the
// changed files, exactly as a scan of the commit would answer.
func TestHybridSearchMatchesScan(t *testing.T) {
	s, _, base, target := hybridFixture(t)
	ctx := signedIn()
	out, err := s.Search(ctx, "org/repo", contract.SearchRequest{Revision: target, Pattern: "Needle"})
	if err != nil {
		t.Fatal(err)
	}
	meta := out.(map[string]any)["Meta"].(map[string]any)
	hybrid, _ := meta["Hybrid"].(map[string]any)
	if hybrid == nil || hybrid["Base"] != base || meta["Commit"] != target || meta["Unindexed"] != nil {
		t.Fatalf("not answered by hybrid search: %+v", meta)
	}
	got := answerLines(t, out)
	want := []string{"src/a.go:Needle in target", "src/b.go:Needle unchanged", "src/d.go:Needle added"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("hybrid answer %v", got)
	}
	scan, err := s.searchUnindexed(ctx, "org/repo", contract.SearchRequest{Revision: target}, zoektclient.Pattern{Text: "Needle"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(answerLines(t, scan), "|") != strings.Join(got, "|") {
		t.Fatalf("scan %v, hybrid %v", answerLines(t, scan), got)
	}
	// A second search reuses the cached change list and contents.
	if _, ok := s.hybridCache().get("org/repo\x00\x00" + base + "\x00" + target + "\x00"); !ok {
		t.Fatal("change list not cached")
	}
}

// A branch whose newest head has no index answers that head through hybrid
// search, before falling back to the ready head.
func TestBranchSearchPrefersHybridOverReadyHead(t *testing.T) {
	s, _, _, target := hybridFixture(t)
	out, err := s.Search(signedIn(), "org/repo", contract.SearchRequest{Revision: "main", Pattern: "Needle"})
	if err != nil {
		t.Fatal(err)
	}
	meta := out.(map[string]any)["Meta"].(map[string]any)
	if meta["Commit"] != target || meta["ServedHead"] != nil || meta["Hybrid"] == nil {
		t.Fatalf("branch answer: %+v", meta)
	}
	// Beyond the limits hybrid declines and the ready head answers.
	saved := hybridMinDocuments
	hybridMinDocuments = 1 << 30
	defer func() { hybridMinDocuments = saved }()
	out, err = s.Search(signedIn(), "org/repo", contract.SearchRequest{Revision: "main", Pattern: "Needle"})
	if err != nil {
		t.Fatal(err)
	}
	meta = out.(map[string]any)["Meta"].(map[string]any)
	if meta["Hybrid"] != nil || meta["ServedHead"] == nil {
		t.Fatalf("declined hybrid did not fall back to the ready head: %+v", meta)
	}
}

func TestHybridPlanLimits(t *testing.T) {
	saved := hybridMinDocuments
	defer func() { hybridMinDocuments = saved }()
	hybridMinDocuments = 2000
	plan := func(docs int, changes ...gitstore.TreeChange) *hybridPlan {
		return &hybridPlan{scopes: []selectedScope{{name: ""}}, changes: map[string][]gitstore.TreeChange{"": changes}, bases: map[string]control.Version{}, docs: docs}
	}
	file := func(status, path string) gitstore.TreeChange {
		c := gitstore.TreeChange{Status: status, Path: path, OldMode: "100644", NewMode: "100644"}
		if status == "A" {
			c.OldMode = ""
		}
		if status == "D" {
			c.NewMode = ""
		}
		return c
	}
	// Every changed path is excluded from the base, additions too.
	p := plan(10000, file("M", "a"), file("D", "b"), file("A", "c"))
	if reason := p.limits(); reason != "" || p.scan != 2 || strings.Join(p.exclude, ",") != "a,b,c" {
		t.Fatalf("plain change: %q scan %d exclude %v", reason, p.scan, p.exclude)
	}
	if reason := plan(100, file("M", "a")).limits(); reason != "small_repository" {
		t.Fatalf("small repository: %q", reason)
	}
	var many []gitstore.TreeChange
	for i := 0; i < 1100; i++ {
		many = append(many, file("A", "f"+strings.Repeat("x", i%7)+string(rune('a'+i%26))+string(rune(i))))
	}
	if reason := plan(1_000_000, many...).limits(); reason != "too_many_changes" {
		t.Fatalf("too many: %q", reason)
	}
	if reason := plan(3000, many[:400]...).limits(); reason != "changed_share" {
		t.Fatalf("changed share: %q", reason)
	}
	// A modified file is one changed path (read and excluded), not two.
	var modified []gitstore.TreeChange
	for i := 0; i < 150; i++ {
		modified = append(modified, file("M", "m"+string(rune('a'+i%26))+string(rune(i))))
	}
	if reason := plan(2000, modified...).limits(); reason != "" {
		t.Fatalf("150 of 2000 modified is under 10%%: %q", reason)
	}
	// Overlapping groups: a path in both counts once.
	overlap := &hybridPlan{scopes: []selectedScope{{name: "g1"}, {name: "g2"}}, bases: map[string]control.Version{}, docs: 10000,
		changes: map[string][]gitstore.TreeChange{"g1": {file("M", "shared/x")}, "g2": {file("M", "shared/x")}}}
	if reason := overlap.limits(); reason != "" || overlap.scan != 1 || len(overlap.exclude) != 1 {
		t.Fatalf("overlap: %q scan %d exclude %v", reason, overlap.scan, overlap.exclude)
	}

	// Symlinks.
	if _, reason := groupChanges(nil, nil, []gitstore.TreeChange{{Status: "M", Path: "l", OldMode: "120000", NewMode: "120000"}}); reason != "symlink_changed" {
		t.Fatalf("symlink: %q", reason)
	}
	fileLink := &gitstore.LinkSnapshot{Links: map[string]gitstore.LinkInfo{"alias.txt": {Target: "target.txt"}}}
	if _, reason := groupChanges(nil, fileLink, []gitstore.TreeChange{file("M", "target.txt")}); reason != "symlink_target_changed" {
		t.Fatalf("link target: %q", reason)
	}
	// A directory link exposes every file below its target under the alias.
	dirLink := &gitstore.LinkSnapshot{Links: map[string]gitstore.LinkInfo{"docs": {Target: "real/docs", TargetKind: "directory"}}}
	if _, reason := groupChanges(nil, dirLink, []gitstore.TreeChange{file("A", "real/docs/new.md")}); reason != "symlink_target_changed" {
		t.Fatalf("directory link above a change: %q", reason)
	}
	if _, reason := groupChanges(nil, dirLink, []gitstore.TreeChange{file("M", "real/other.md")}); reason != "" {
		t.Fatalf("unrelated link declined: %q", reason)
	}
	// Only changes inside the request's paths are read or excluded.
	in, reason := groupChanges([]string{"src"}, nil, []gitstore.TreeChange{file("M", "src/a"), file("M", "docs/b")})
	if reason != "" || len(in) != 1 || in[0].Path != "src/a" {
		t.Fatalf("paths: %q %v", reason, in)
	}
	// The whole group is compared, plus what the base's links expanded it to;
	// a full repository compares its whole tree.
	expanded := &gitstore.LinkSnapshot{Paths: []string{"pkg/a", "shared/lib.go"}}
	if got := diffPaths([]string{"pkg/a"}, expanded); strings.Join(got, ",") != "pkg/a,shared/lib.go" {
		t.Fatalf("diff paths: %v", got)
	}
	if got := diffPaths(nil, expanded); got != nil {
		t.Fatalf("whole tree: %v", got)
	}
	// A link whose expansion failed has no target: unrelated changes pass.
	broken := &gitstore.LinkSnapshot{Links: map[string]gitstore.LinkInfo{"dangling": {FollowError: "LINK_DANGLING"}}}
	if _, reason := groupChanges(nil, broken, []gitstore.TreeChange{file("M", "src/a.go")}); reason != "" {
		t.Fatalf("broken link refused an unrelated change: %q", reason)
	}
	// A requested path below a directory link sees the link's target.
	view := &gitstore.LinkSnapshot{Links: map[string]gitstore.LinkInfo{"context/view": {Target: "docs", TargetKind: "directory"}}}
	if _, reason := groupChanges([]string{"context/view/sub"}, view, []gitstore.TreeChange{file("A", "docs/sub/b.md")}); reason != "symlink_target_changed" {
		t.Fatalf("link above the requested path: %q", reason)
	}
	// A link the request cannot see does not refuse it.
	if in, reason := groupChanges([]string{"src"}, view, []gitstore.TreeChange{file("A", "docs/b.md"), file("M", "src/a")}); reason != "" || len(in) != 1 {
		t.Fatalf("unrelated link: %q %v", reason, in)
	}
	// A requested path's ancestor turned into a link is a symlink change.
	if _, reason := groupChanges([]string{"a/sub"}, nil, []gitstore.TreeChange{{Status: "T", Path: "a", OldMode: "040000", NewMode: "120000"}}); reason != "symlink_changed" {
		t.Fatalf("ancestor became a link: %q", reason)
	}
}

// The merged answer keeps indexed search's display limits and shape.
func TestMergeHybridLimits(t *testing.T) {
	lines := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = map[string]any{"Line": "eA==", "Before": "eA==", "After": "eA=="}
		}
		return out
	}
	base := func(filesOnly bool, matches int) map[string]any {
		meta := map[string]any{"Partial": false, "Truncated": false}
		if filesOnly {
			meta["FilesOnly"] = true
		}
		file := map[string]any{"FileName": "base.go", "LineMatches": lines(matches)}
		if filesOnly {
			file["LineMatches"] = nil
		}
		return map[string]any{"Meta": meta, "Result": map[string]any{"Files": []any{file}, "FileCount": 1.0, "MatchCount": float64(matches)}}
	}
	plan := &hybridPlan{target: control.Version{Commit: "t"}, scopes: []selectedScope{{name: ""}}, bases: map[string]control.Version{"": {Commit: "b"}}}
	delta := unindexed.Result{FileCount: 1, MatchCount: 950, Stats: unindexed.Stats{StopReason: "complete"}}
	delta.Files = []zoekt.FileMatch{{FileName: "changed.go", LineMatches: make([]zoekt.LineMatch, 950)}}
	out, err := mergeHybrid(base(false, 400), delta, plan, false)
	if err != nil {
		t.Fatal(err)
	}
	shown := 0
	for _, f := range out.(map[string]any)["Result"].(map[string]any)["Files"].([]any) {
		l, _ := f.(map[string]any)["LineMatches"].([]any)
		shown += len(l)
	}
	if meta := out.(map[string]any)["Meta"].(map[string]any); shown != 1000 || meta["Truncated"] != true {
		t.Fatalf("shown %d lines, meta %v", shown, meta)
	}
	// A base reduced to files reduces the changed files too.
	out, err = mergeHybrid(base(true, 0), delta, plan, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range out.(map[string]any)["Result"].(map[string]any)["Files"].([]any) {
		if l, _ := f.(map[string]any)["LineMatches"].([]any); len(l) > 0 {
			t.Fatalf("file with lines in a files-only answer: %v", f)
		}
	}
	// One answer per path: the target's file wins over a base's.
	dup := base(false, 1)
	dup["Result"].(map[string]any)["Files"].([]any)[0].(map[string]any)["FileName"] = "changed.go"
	out, err = mergeHybrid(dup, delta, plan, false)
	if err != nil {
		t.Fatal(err)
	}
	if files := out.(map[string]any)["Result"].(map[string]any)["Files"].([]any); len(files) != 1 {
		t.Fatalf("duplicate path: %d files", len(files))
	}
	// Over the response budget: context lines go first.
	big := base(false, 0)
	files := []any{}
	for i := 0; i < 100; i++ {
		l := lines(10)
		for _, x := range l {
			x.(map[string]any)["Before"] = strings.Repeat("A", 4000)
		}
		files = append(files, map[string]any{"FileName": "f" + string(rune('a'+i%26)) + string(rune('a'+i/26)), "LineMatches": l})
	}
	big["Result"].(map[string]any)["Files"] = files
	out, err = mergeHybrid(big, unindexed.Result{Stats: unindexed.Stats{StopReason: "complete"}}, plan, false)
	if err != nil {
		t.Fatal(err)
	}
	if meta := out.(map[string]any)["Meta"].(map[string]any); meta["TruncationReason"] != "response_bytes" || meta["FilesOnly"] != false {
		t.Fatalf("response budget: %v", meta)
	}
}

// A change list computed for some paths does not answer a wider search.
func TestHybridChangeListIsPerPaths(t *testing.T) {
	s, _, _, target := hybridFixture(t)
	ctx := signedIn()
	if _, err := s.Search(ctx, "org/repo", contract.SearchRequest{Revision: target, Pattern: "filler", Paths: []string{"fill"}}); err != nil {
		t.Fatal(err)
	}
	out, err := s.Search(ctx, "org/repo", contract.SearchRequest{Revision: target, Pattern: "Needle"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"src/a.go:Needle in target", "src/b.go:Needle unchanged", "src/d.go:Needle added"}
	if got := answerLines(t, out); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("whole-repository answer after a narrower one: %v", got)
	}
}

// The requested branch's ready head is a candidate ahead of nearer commits.
func TestHybridCandidatesPreferReadyHead(t *testing.T) {
	now := time.Now()
	v := func(c string, gen uint32, age time.Duration) control.Version {
		return control.Version{Commit: strings.Repeat(c, 40), Generation: gen, ObservedAt: now.Add(-age)}
	}
	ready, other1, other2, other3, other4 := v("r", 1, 5*time.Hour), v("a", 2, 4*time.Hour), v("b", 3, 3*time.Hour), v("c", 4, 2*time.Hour), v("d", 5, time.Hour)
	target := v("t", 0, 0)
	target.Branch = "release"
	r := control.Repository{Name: "org/repo", DefaultBranch: "main", Heads: map[string]string{"release": target.Commit, "main": other4.Commit},
		ReadyHeads: map[string]control.ReadyHead{"release": {Commit: ready.Commit}}, Versions: []control.Version{ready, other1, other2, other3, other4, target}}
	got := hybridCandidates(r, target, "", now)
	if len(got) == 0 || got[0].Commit != ready.Commit || got[1].Commit != other4.Commit {
		t.Fatalf("candidates: %v", got)
	}
}

// A shared computation outlives a caller that gives up, and a panic does not
// leave later callers waiting.
func TestHybridFlight(t *testing.T) {
	g := &hybridGroup{calls: map[string]*hybridCall{}}
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	errs := make(chan error, 1)
	go func() {
		_, err := g.do(ctx, "k", func() (any, error) { <-release; return "v", nil })
		errs <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-errs; err == nil {
		t.Fatal("a cancelled caller kept waiting")
	}
	close(release)
	if v, err := g.do(context.Background(), "k", func() (any, error) { return "v", nil }); err != nil || v != "v" {
		t.Fatalf("shared result: %v %v", v, err)
	}
	if _, err := g.do(context.Background(), "p", func() (any, error) { panic("boom") }); err == nil {
		t.Fatal("panic not reported")
	}
	if v, err := g.do(context.Background(), "p", func() (any, error) { return 1, nil }); err != nil || v != 1 {
		t.Fatalf("after panic: %v %v", v, err)
	}
}

// Monorepo groups are indexed independently: each group answers from its own
// base, and the merged answer is the target's.
func TestHybridMonorepoGroupsUseTheirOwnBases(t *testing.T) {
	saved := hybridMinDocuments
	hybridMinDocuments = 0
	t.Cleanup(func() { hybridMinDocuments = saved })
	files := map[string]string{"a/x.go": "Needle a one\n", "b/y.go": "Needle b one\n"}
	for i := 0; i < 30; i++ {
		name := string(rune('a'+i%26)) + string(rune('a'+i/26)) + ".txt"
		files["a/fill/"+name], files["b/fill/"+name] = "filler\n", "filler\n"
	}
	s, db, bare, c1 := readManyFixture(t, files)
	files["b/y.go"] = "Needle b two\n"
	c2 := readManyGit(t, bare, "", "commit-tree", readManyTree(t, bare, files), "-p", c1, "-m", "c2")
	files["a/x.go"] = "Needle a three\n"
	files["a/new.go"] = "Needle a new\n"
	c3 := readManyGit(t, bare, "", "commit-tree", readManyTree(t, bare, files), "-p", c2, "-m", "c3")
	readManyGit(t, bare, "", "update-ref", "refs/heads/main", c3)
	for _, g := range []string{"a", "b"} {
		dir, err := gitstore.GroupRepositoryDir(s.Root, "org/repo", g)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
			t.Fatal(err)
		}
		readManyGit(t, dir, "", "clone", "--bare", bare, dir)
	}
	ctx := context.Background()
	build := func(commit, group string, id uint32) control.Version {
		a, err := (indexer.Builder{Root: s.Root}).BuildPaths(ctx, zoektclient.Target{Repo: "org/repo", Commit: commit, RepositoryID: id, Group: group}, []string{group}, indexer.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return control.Version{Commit: commit, Generation: id, Files: a.Documents, Shards: len(a.Shards), LinkFormat: 1}
	}
	now := time.Now()
	baseA, baseB := build(c1, "a", 31), build(c2, "b", 32)
	baseA.ObservedAt, baseB.ObservedAt = now.Add(-2*time.Hour), now.Add(-time.Hour)
	target := control.Version{Commit: c3, ObservedAt: now, ContentReady: true}
	r := db.repo
	r.IndexMode = control.IndexModeMonorepo
	r.PathGroups = []control.PathGroup{{Name: "a", Paths: []string{"a"}}, {Name: "b", Paths: []string{"b"}}}
	r.Scopes = map[string]control.ScopeState{
		"a": {Heads: map[string]string{"main": c3}, ObservedAt: now, Versions: []control.Version{target, baseA}},
		"b": {Heads: map[string]string{"main": c3}, ObservedAt: now, Versions: []control.Version{target, baseB}},
	}
	db.repo = r
	s.Engine = zoektclient.NewLocal(s.Root)
	t.Cleanup(s.Engine.Close)
	out, err := s.Search(signedIn(), "org/repo", contract.SearchRequest{Revision: c3, Pattern: "Needle"})
	if err != nil {
		t.Fatal(err)
	}
	meta := out.(map[string]any)["Meta"].(map[string]any)
	hybrid, _ := meta["Hybrid"].(map[string]any)
	bases, _ := hybrid["Bases"].(map[string]string)
	if hybrid == nil || bases["a"] != c1 || bases["b"] != c2 {
		t.Fatalf("not answered from each group's base: %+v", meta)
	}
	want := []string{"a/new.go:Needle a new", "a/x.go:Needle a three", "b/y.go:Needle b two"}
	if got := answerLines(t, out); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("answer %v", got)
	}
}

// A plan made without the lock is checked again before answering: a target
// that left retention or a base whose index changed is not answered.
func TestHybridRechecksPlan(t *testing.T) {
	s, db, _, target := hybridFixture(t)
	ctx := signedIn()
	plan, reason := s.planHybrid(ctx, "org/repo", target, nil)
	if plan == nil {
		t.Fatal(reason)
	}
	saved := db.repo
	r := db.repo
	r.Versions = append([]control.Version(nil), r.Versions...)
	r.Versions[1].Generation = 99
	db.repo = r
	if _, err := s.searchBases(ctx, "org/repo", plan, "Needle", zoektclient.DisplayOptions{}, nil); err == nil {
		t.Fatal("base index changed but answered")
	}
	r = saved
	r.Versions = r.Versions[1:]
	db.repo = r
	if _, err := s.searchBases(ctx, "org/repo", plan, "Needle", zoektclient.DisplayOptions{}, nil); err == nil {
		t.Fatal("target left retention but answered")
	}
}

// Overlapping groups with different bases: a shared file one base already has
// and the other lacks (an addition for it) is answered once, from the target.
func TestHybridOverlappingGroupsAnswerSharedFileOnce(t *testing.T) {
	saved := hybridMinDocuments
	hybridMinDocuments = 0
	t.Cleanup(func() { hybridMinDocuments = saved })
	files := map[string]string{"a/x.go": "a\n", "b/y.go": "b\n"}
	for i := 0; i < 30; i++ {
		name := string(rune('a'+i%26)) + string(rune('a'+i/26)) + ".txt"
		files["a/fill/"+name], files["b/fill/"+name] = "filler\n", "filler\n"
	}
	s, db, bare, c1 := readManyFixture(t, files)
	files["shared/x.go"] = "Needle shared\n"
	c2 := readManyGit(t, bare, "", "commit-tree", readManyTree(t, bare, files), "-p", c1, "-m", "c2")
	files["a/x.go"] = "a two\n"
	c3 := readManyGit(t, bare, "", "commit-tree", readManyTree(t, bare, files), "-p", c2, "-m", "c3")
	readManyGit(t, bare, "", "update-ref", "refs/heads/main", c3)
	for _, g := range []string{"g1", "g2"} {
		dir, err := gitstore.GroupRepositoryDir(s.Root, "org/repo", g)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
			t.Fatal(err)
		}
		readManyGit(t, dir, "", "clone", "--bare", bare, dir)
	}
	ctx := context.Background()
	build := func(commit, group string, paths []string, id uint32) control.Version {
		a, err := (indexer.Builder{Root: s.Root}).BuildPaths(ctx, zoektclient.Target{Repo: "org/repo", Commit: commit, RepositoryID: id, Group: group}, paths, indexer.Options{})
		if err != nil {
			t.Fatal(err)
		}
		return control.Version{Commit: commit, Generation: id, Files: a.Documents, Shards: len(a.Shards), LinkFormat: 1}
	}
	now := time.Now()
	g1, g2 := build(c2, "g1", []string{"a", "shared"}, 41), build(c1, "g2", []string{"b", "shared"}, 42)
	g1.ObservedAt, g2.ObservedAt = now.Add(-time.Hour), now.Add(-2*time.Hour)
	target := control.Version{Commit: c3, ObservedAt: now, ContentReady: true}
	r := db.repo
	r.IndexMode = control.IndexModeMonorepo
	r.PathGroups = []control.PathGroup{{Name: "g1", Paths: []string{"a", "shared"}}, {Name: "g2", Paths: []string{"b", "shared"}}}
	r.Scopes = map[string]control.ScopeState{
		"g1": {Heads: map[string]string{"main": c3}, ObservedAt: now, Versions: []control.Version{target, g1}},
		"g2": {Heads: map[string]string{"main": c3}, ObservedAt: now, Versions: []control.Version{target, g2}},
	}
	db.repo = r
	s.Engine = zoektclient.NewLocal(s.Root)
	t.Cleanup(s.Engine.Close)
	out, err := s.Search(signedIn(), "org/repo", contract.SearchRequest{Revision: c3, Pattern: "Needle"})
	if err != nil {
		t.Fatal(err)
	}
	meta := out.(map[string]any)["Meta"].(map[string]any)
	if meta["Hybrid"] == nil {
		t.Fatalf("not hybrid: %+v", meta)
	}
	if got := answerLines(t, out); strings.Join(got, "|") != "shared/x.go:Needle shared" || out.(map[string]any)["Result"].(map[string]any)["MatchCount"].(float64) != 1 {
		t.Fatalf("answer %v, meta %v", got, out.(map[string]any)["Result"].(map[string]any)["MatchCount"])
	}
}

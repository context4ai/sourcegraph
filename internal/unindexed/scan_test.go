package unindexed

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/context4ai/sourcegraph/internal/zoektclient"
)

// fixture builds a bare repository with one commit and returns its dir and commit.
func fixture(t *testing.T, files map[string]string, links map[string]string) (string, string) {
	t.Helper()
	work := t.TempDir()
	env := append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@e.st", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@e.st")
	git := func(dir string, args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir, c.Env = dir, env
		b, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	git(work, "init", "-q", "-b", "main")
	for name, body := range files {
		p := filepath.Join(work, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(work, name)); err != nil {
			t.Fatal(err)
		}
	}
	git(work, "add", ".")
	git(work, "commit", "-qm", "c")
	bare := filepath.Join(t.TempDir(), "repo.git")
	git(work, "clone", "-q", "--bare", work, bare)
	return bare, git(work, "rev-parse", "HEAD")
}

func scan(t *testing.T, dir, commit string, p zoektclient.Pattern, mod func(*Request)) Result {
	t.Helper()
	req := Request{Repo: "org/repo", Commit: commit, Groups: []Group{{Dir: dir}}, Pattern: p, Deadline: time.Now().Add(20 * time.Second), Limits: Limits{BytesPerSecond: -1}}
	if mod != nil {
		mod(&req)
	}
	out, err := Scan(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func names(r Result) []string {
	out := []string{}
	for _, f := range r.Files {
		out = append(out, f.FileName)
	}
	return out
}

func TestScanCoversWhatIndexingCovers(t *testing.T) {
	minified := "var a=1;" + strings.Repeat("x", 300) + "Needle;\n"
	dir, commit := fixture(t, map[string]string{
		"src/a.go":       "package a\nfunc Needle() {}\n// needle lower\n",
		"src/copy.go":    "package a\nfunc Needle() {}\n// needle lower\n",
		"docs/b.md":      "Needle in docs\n",
		"web/app.min.js": minified,
		"bin/data":       "Needle\x00binary",
		"big.txt":        strings.Repeat("Needle filler\n", 200),
	}, map[string]string{"link.go": "src/a.go"})
	all := scan(t, dir, commit, zoektclient.Pattern{Text: "Needle"}, func(r *Request) { r.Limits.MaxFileBytes = 1024 })
	if got := strings.Join(names(all), ","); got != "docs/b.md,src/a.go,src/copy.go" {
		t.Fatalf("files: %s", got)
	}
	st := all.Stats
	if st.StopReason != "complete" || st.SkippedBinaryFiles != 1 || st.SkippedGeneratedFiles != 1 || st.SkippedLargeFiles != 1 || st.SkippedSymlinks != 1 || st.CandidateFiles != 6 {
		t.Fatalf("stats: %+v", st)
	}
	// Same contents under two paths are read once and reported for both.
	if all.FileCount != 3 || all.MatchCount != 3 {
		t.Fatalf("counts: %d %d", all.FileCount, all.MatchCount)
	}
	// Globs and paths prune before anything is read.
	globbed := scan(t, dir, commit, zoektclient.Pattern{Text: "Needle", Globs: []string{"*.go", "!src/copy.go"}}, nil)
	if got := strings.Join(names(globbed), ","); got != "src/a.go" {
		t.Fatalf("globs: %s", got)
	}
	pathed := scan(t, dir, commit, zoektclient.Pattern{Text: "Needle"}, func(r *Request) { r.Paths = []string{"docs"} })
	if got := strings.Join(names(pathed), ","); got != "docs/b.md" {
		t.Fatalf("paths: %s", got)
	}
	// Case folding and Unicode word boundaries as in indexed search.
	folded := scan(t, dir, commit, zoektclient.Pattern{Text: `\bneedle\b`, IgnoreCase: true}, func(r *Request) { r.Paths = []string{"src/a.go"} })
	if folded.MatchCount != 2 {
		t.Fatalf("ignore case with boundaries: %d", folded.MatchCount)
	}
	line := all.Files[1].LineMatches[0]
	if line.LineNumber != 2 || string(line.Line) != "func Needle() {}\n" || len(line.LineFragments) != 1 || line.LineFragments[0].LineOffset != 5 || string(line.Before) != "package a\n" || string(line.After) != "// needle lower\n" {
		t.Fatalf("line shape: %+v", line)
	}
}

func TestScanWindowsLongLines(t *testing.T) {
	long := strings.Repeat("a", 5000) + "Needle" + strings.Repeat("b", 5000) + "\n"
	dir, commit := fixture(t, map[string]string{"long.txt": long}, nil)
	out := scan(t, dir, commit, zoektclient.Pattern{Text: "Needle"}, nil)
	lm := out.Files[0].LineMatches[0]
	if len(lm.Line) > 2049 || out.Stats.TruncatedLines != 1 || len(lm.LineFragments) != 1 {
		t.Fatalf("window: %d bytes, %+v", len(lm.Line), out.Stats)
	}
	f := lm.LineFragments[0]
	if string(lm.Line[f.LineOffset:f.LineOffset+f.MatchLength]) != "Needle" || int(f.Offset) != 5000 {
		t.Fatalf("fragment: %+v", f)
	}
}

func TestScanStopReasons(t *testing.T) {
	files := map[string]string{}
	for i := 0; i < 30; i++ {
		files[filepath.Join("d", strings.Repeat("f", i+1)+".txt")] = fmt.Sprintf("Needle one %d\nNeedle two\n", i)
	}
	dir, commit := fixture(t, files, nil)
	p := zoektclient.Pattern{Text: "Needle"}
	for _, c := range []struct {
		name string
		mod  func(*Request)
		want string
	}{
		{"complete", nil, "complete"},
		{"matches", func(r *Request) { r.Limits.MaxMatches = 10 }, "match_limit"},
		{"files", func(r *Request) { r.Limits.MaxFiles = 5 }, "file_limit"},
		{"bytes", func(r *Request) { r.Limits.MaxScanBytes = 100 }, "byte_limit"},
		{"timeout", func(r *Request) { r.Deadline = time.Now().Add(-time.Second) }, "timeout"},
	} {
		if got := scan(t, dir, commit, p, c.mod).Stats.StopReason; got != c.want {
			t.Errorf("%s: %s", c.name, got)
		}
	}
	// Display limits cap what is returned, not what is counted.
	out := scan(t, dir, commit, p, func(r *Request) { r.Limits.DisplayFiles = 3; r.Limits.DisplayLines = 4 })
	shown := 0
	for _, f := range out.Files {
		shown += len(f.LineMatches)
	}
	// Like the engine: once the line budget is spent, further files are
	// counted but not returned without lines.
	if len(out.Files) != 2 || shown != 4 || out.FileCount != 30 || out.MatchCount != 60 {
		t.Fatalf("display: %d files %d lines, counts %d %d", len(out.Files), shown, out.FileCount, out.MatchCount)
	}
}

func TestRunIsolatedMatchesInProcess(t *testing.T) {
	dir, commit := fixture(t, map[string]string{"a.txt": "Needle\nhay\nNeedle again\n"}, nil)
	req := Request{Repo: "org/repo", Commit: commit, Groups: []Group{{Dir: dir}}, Pattern: zoektclient.Pattern{Text: "Needle"}, Deadline: time.Now().Add(20 * time.Second)}
	want, err := Scan(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	got, err := RunIsolated(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(want.Files, got.Files) || want.MatchCount != got.MatchCount || got.Stats.StopReason != "complete" {
		t.Fatalf("isolated: %+v vs %+v", got, want)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = RunIsolated(ctx, req); err == nil {
		t.Fatal("canceled scan returned a result")
	}
}

func TestScanSharedContentsPerPath(t *testing.T) {
	body := "var a=1;" + strings.Repeat("x", 300) + "Needle;\n"
	// One blob under a generated and a plain name: only the generated path is skipped,
	// and the output keeps ls-tree order.
	dir, commit := fixture(t, map[string]string{"a.min.js": body, "b/plain.txt": body, "c.txt": "Needle\nNeedle\n"}, nil)
	out := scan(t, dir, commit, zoektclient.Pattern{Text: "Needle"}, nil)
	if got := strings.Join(names(out), ","); got != "b/plain.txt,c.txt" || out.Stats.SkippedGeneratedFiles != 1 {
		t.Fatalf("per path: %s %+v", got, out.Stats)
	}
	for _, f := range out.Files {
		if f.Repository != "org/repo" || f.Version != commit {
			t.Fatalf("file identity: %+v", f)
		}
	}
	// Files only: one entry per file, no lines, the first hit is enough.
	files := scan(t, dir, commit, zoektclient.Pattern{Text: "Needle"}, func(r *Request) { r.FilesOnly = true })
	if files.FileCount != 2 || files.MatchCount != 2 || len(files.Files[1].LineMatches) != 0 {
		t.Fatalf("files only: %+v", files)
	}
}

func TestScanReplacesInvalidUTF8(t *testing.T) {
	dir, commit := fixture(t, map[string]string{"a.txt": "ok\xff\xfeNeedle\xffend\nbefore\xff\n"}, nil)
	out := scan(t, dir, commit, zoektclient.Pattern{Text: "Needle"}, nil)
	lm := out.Files[0].LineMatches[0]
	f := lm.LineFragments[0]
	if !utf8.Valid(lm.Line) || string(lm.Line[f.LineOffset:f.LineOffset+f.MatchLength]) != "Needle" || int(f.Offset) != 4 {
		t.Fatalf("utf8: %q %+v", lm.Line, f)
	}
}

func TestScanMissingObjectsLeaveGroupUncovered(t *testing.T) {
	dir, commit := fixture(t, map[string]string{"a.txt": "Needle\n", "b.txt": "other Needle\n"}, nil)
	c := exec.Command("git", "--git-dir", dir, "rev-parse", commit+":b.txt")
	oid, err := c.Output()
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(string(oid))
	if err := os.Remove(filepath.Join(dir, "objects", id[:2], id[2:])); err != nil {
		t.Fatal(err)
	}
	req := func(r *Request) { r.Groups = []Group{{Name: "web", Dir: dir}} }
	out := scan(t, dir, commit, zoektclient.Pattern{Text: "Needle"}, req)
	if out.FileCount != 1 || out.Stats.MissingObjects != 1 || !reflect.DeepEqual(out.Stats.UncoveredGroups, []string{"web"}) {
		t.Fatalf("missing: %d %+v", out.FileCount, out.Stats)
	}
}

func TestScanLongLinesNeverPanic(t *testing.T) {
	invalid := strings.Repeat("\x80", 2500) + "Needle" + strings.Repeat("\x80", 2500) + "\n"
	long := "x" + strings.Repeat("a", 3000) + "y\n"
	dir, commit := fixture(t, map[string]string{"invalid.txt": invalid, "long.txt": long}, nil)
	out := scan(t, dir, commit, zoektclient.Pattern{Text: "Needle"}, nil)
	lm := out.Files[0].LineMatches[0]
	f := lm.LineFragments[0]
	if !utf8.Valid(lm.Line) || string(lm.Line[f.LineOffset:f.LineOffset+f.MatchLength]) != "Needle" {
		t.Fatalf("invalid continuation bytes: %q %+v", lm.Line, f)
	}
	// One match longer than the window is shown in part, still highlighted.
	out = scan(t, dir, commit, zoektclient.Pattern{Text: "a+"}, nil)
	lm = out.Files[0].LineMatches[0]
	if len(lm.Line) > 2049 || len(lm.LineFragments) != 1 || lm.LineFragments[0].MatchLength == 0 {
		t.Fatalf("long match: %d bytes %+v", len(lm.Line), lm.LineFragments)
	}
	if w := lm.Line[lm.LineFragments[0].LineOffset]; w != 'a' {
		t.Fatalf("fragment start %q", w)
	}
}

func TestScanSkipsUnsupportedPathsAndCountsOverlapsOnce(t *testing.T) {
	dir, commit := fixture(t, map[string]string{"a\\b.txt": "Needle\n", "ok/x.txt": "Needle\n"}, map[string]string{"ok/link": "x.txt"})
	groups := func(r *Request) {
		r.Groups = []Group{{Name: "g1", Dir: dir, Paths: []string{"ok"}}, {Name: "g2", Dir: dir}}
	}
	out := scan(t, dir, commit, zoektclient.Pattern{Text: "Needle"}, groups)
	if got := strings.Join(names(out), ","); got != "ok/x.txt" || out.Stats.SkippedUnsupportedPaths != 1 || out.Stats.SkippedSymlinks != 1 || out.FileCount != 1 {
		t.Fatalf("%s %+v", got, out.Stats)
	}
}

func TestScanFailuresAreNotEmptyResults(t *testing.T) {
	dir, commit := fixture(t, map[string]string{"a.txt": "Needle\n"}, nil)
	req := Request{Repo: "org/repo", Commit: strings.Repeat("0", 40), Groups: []Group{{Dir: dir}}, Pattern: zoektclient.Pattern{Text: "Needle"}, Deadline: time.Now().Add(10 * time.Second)}
	if out, err := Scan(context.Background(), req); err == nil {
		t.Fatalf("unknown commit scanned as %+v", out.Stats)
	}
	// Full mode: a missing object marks the answer partial without a nameless group.
	oid, err := exec.Command("git", "--git-dir", dir, "rev-parse", commit+":a.txt").Output()
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(string(oid))
	if err := os.Remove(filepath.Join(dir, "objects", id[:2], id[2:])); err != nil {
		t.Fatal(err)
	}
	out := scan(t, dir, commit, zoektclient.Pattern{Text: "Needle"}, nil)
	if out.Stats.MissingObjects != 1 || len(out.Stats.UncoveredGroups) != 0 {
		t.Fatalf("full mode missing: %+v", out.Stats)
	}
}

func TestLimitedBufferHoldsAgainstExecCopy(t *testing.T) {
	var b limitedBuffer
	b.limit = 1 << 20
	c := exec.Command("head", "-c", "8388608", "/dev/zero")
	c.Stdout = &b
	_ = c.Run()
	if !b.over || len(b.Bytes()) > b.limit {
		t.Fatalf("over=%v len=%d", b.over, len(b.Bytes()))
	}
}

// The line that reaches the match limit keeps its details: no file is
// returned without lines.
func TestScanMatchLimitKeepsLastLine(t *testing.T) {
	dir, commit := fixture(t, map[string]string{"a.txt": "Needle 1\nNeedle 2\n", "b.txt": "Needle 3\nNeedle 4\n"}, nil)
	for _, limit := range []int{1, 3} {
		out := scan(t, dir, commit, zoektclient.Pattern{Text: "Needle"}, func(r *Request) { r.Limits.MaxMatches = limit })
		shown := 0
		for _, f := range out.Files {
			if len(f.LineMatches) == 0 {
				t.Fatalf("limit %d: %s returned without lines", limit, f.FileName)
			}
			shown += len(f.LineMatches)
		}
		if out.Stats.StopReason != "match_limit" || out.MatchCount != limit || shown != limit {
			t.Fatalf("limit %d: %+v matches %d shown %d", limit, out.Stats, out.MatchCount, shown)
		}
	}
}

// Beyond MaxFiles candidates are counted, not kept: the caller still learns
// how much of the tree was left out.
func TestScanCountsCandidatesBeyondFileLimit(t *testing.T) {
	files := map[string]string{}
	for i := 0; i < 30; i++ {
		files[fmt.Sprintf("f%02d.txt", i)] = fmt.Sprintf("x %d\n", i)
	}
	dir, commit := fixture(t, files, nil)
	out := scan(t, dir, commit, zoektclient.Pattern{Text: "Needle"}, func(r *Request) { r.Limits.MaxFiles = 5 })
	if out.Stats.StopReason != "file_limit" || out.Stats.CandidateFiles != 30 || out.Stats.ScannedFiles != 5 {
		t.Fatalf("%+v", out.Stats)
	}
}

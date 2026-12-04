package gitstore

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

func diffGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=F", "GIT_AUTHOR_EMAIL=f@example.test", "GIT_COMMITTER_NAME=F", "GIT_COMMITTER_EMAIL=f@example.test")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// diffFixture commits base and head trees and serves them from a bare store.
func diffFixture(t *testing.T, base, head map[string]string, links map[string]string) (*Store, string, string) {
	t.Helper()
	work := t.TempDir()
	diffGit(t, work, "init", "-q")
	write := func(files map[string]string, links map[string]string) string {
		diffGit(t, work, "rm", "-rq", "--ignore-unmatch", ".")
		for name, content := range files {
			// A "|x" suffix marks an executable file.
			mode := os.FileMode(0o644)
			if n, ok := strings.CutSuffix(name, "|x"); ok {
				name, mode = n, 0o755
			}
			p := filepath.Join(work, name)
			_ = os.MkdirAll(filepath.Dir(p), 0o755)
			if err := os.WriteFile(p, []byte(content), mode); err != nil {
				t.Fatal(err)
			}
			_ = os.Chmod(p, mode)
		}
		for name, target := range links {
			_ = os.MkdirAll(filepath.Dir(filepath.Join(work, name)), 0o755)
			if err := os.Symlink(target, filepath.Join(work, name)); err != nil {
				t.Fatal(err)
			}
		}
		diffGit(t, work, "add", "-A")
		diffGit(t, work, "commit", "-q", "--allow-empty", "-m", "c")
		return diffGit(t, work, "rev-parse", "HEAD")
	}
	b := write(base, nil)
	h := write(head, links)
	root := t.TempDir()
	dir, err := RepositoryDir(root, "org/repo")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(filepath.Dir(dir), 0o755)
	diffGit(t, root, "clone", "-q", "--bare", work, dir)
	g, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	return g, b, h
}

// perFilePatches is the previous implementation: two git processes per file.
func perFilePatches(t *testing.T, s *Store, base, head string, selected []Change, remaining int) []Change {
	ctx := context.Background()
	p, _ := s.repoPath("org/repo")
	out := []Change{}
	for _, c := range selected {
		c.Patch, c.Binary, c.PatchTruncated, c.OldMode, c.NewMode = "", false, false, "", ""
		stat, e := s.run(ctx, p, 16384, "diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--numstat", "-z", base, head, "--", c.Path)
		if e != nil {
			t.Fatal(e)
		}
		c.Binary = bytes.HasPrefix(stat, []byte("-\t-\t"))
		if !c.Binary && remaining > 0 {
			limit := min(64<<10, remaining)
			patch, truncated, e := s.runPrefix(ctx, p, limit, append(append([]string{}, patchArgs...), base, head, "--", c.Path)...)
			if e != nil {
				t.Fatal(e)
			}
			if truncated {
				c.PatchTruncated = true
				if i := bytes.LastIndexByte(patch, '\n'); i >= 0 {
					patch = patch[:i+1]
				} else {
					patch = nil
				}
			}
			if !utf8.Valid(patch) {
				c.Binary, c.PatchTruncated = true, false
			} else {
				c.Patch = string(patch)
				remaining -= len(patch)
			}
		} else if !c.Binary {
			c.PatchTruncated = true
		}
		out = append(out, c)
	}
	return out
}

func pageFixture(t *testing.T) (*Store, string, string) {
	big := strings.Repeat("line of a large generated file\n", 4000) // > 64 KiB
	base := map[string]string{
		"a.txt": "one\ntwo\n", "b/deleted.txt": "gone\n", "bin.dat": "a\x00b", "mode.sh": "echo\n",
		"space name.txt": "x\n", "quote\"d.txt": "q\n", "ünï.txt": "u\n",
		"big.txt": "start\n", "typed": "was a file\n", "a-b.txt": "1\n", "a/x.txt": "2\n", "a.c": "3\n",
		"same.txt": "unchanged\n", "latin1.txt": "ok\n",
	}
	head := map[string]string{
		"a.txt": "one\nthree\n", "bin.dat": "a\x00c", "mode.sh|x": "echo\n", "new/added.txt": "hello\n",
		"space name.txt": "y\n", "quote\"d.txt": "r\n", "ünï.txt": "v\n",
		"big.txt": big, "a-b.txt": "10\n", "a/x.txt": "20\n", "a.c": "30\n", "same.txt": "unchanged\n",
		"latin1.txt": "caf\xe9\n",
	}
	g, b, h := diffFixture(t, base, head, map[string]string{"typed": "a.txt"})
	return g, b, h
}

func TestPagePatchesMatchPerFileProcesses(t *testing.T) {
	g, base, head := pageFixture(t)
	ctx := context.Background()
	changes, err := g.Changes(ctx, "org/repo", base, head)
	if err != nil || len(changes) < 12 {
		t.Fatalf("changes %d %v", len(changes), err)
	}
	fallbacks := pageFallbacks.Load()
	full, _, _ := g.PatchChanges(ctx, "org/repo", base, head, changes, MaxPatchBytes)
	if pageFallbacks.Load() != fallbacks {
		t.Fatal("an ordinary page fell back to per-file processes")
	}
	byPath := map[string]Change{}
	for _, c := range full {
		byPath[c.Path] = c
	}
	for path, check := range map[string]func(Change) bool{
		"big.txt":        func(c Change) bool { return c.PatchTruncated && strings.HasSuffix(c.Patch, "\n") },
		"bin.dat":        func(c Change) bool { return c.Binary && c.Patch == "" },
		"quote\"d.txt":   func(c Change) bool { return strings.Contains(c.Patch, "+r") },
		"ünï.txt":        func(c Change) bool { return strings.Contains(c.Patch, "+v") },
		"space name.txt": func(c Change) bool { return strings.Contains(c.Patch, "+y") },
		"typed":          func(c Change) bool { return strings.Count(c.Patch, "diff --git") == 2 },
		"mode.sh":        func(c Change) bool { return strings.Contains(c.Patch, "new mode 100755") },
		"b/deleted.txt":  func(c Change) bool { return strings.Contains(c.Patch, "deleted file") },
		"latin1.txt":     func(c Change) bool { return c.Binary && c.Patch == "" },
	} {
		if c, ok := byPath[path]; !ok || !check(c) {
			t.Fatalf("%q: %+v", path, c)
		}
	}
	for _, budget := range []int{MaxPatchBytes, 70 << 10, 26 << 10, 10, 0} {
		got, rest, err := g.PatchChanges(ctx, "org/repo", base, head, changes, budget)
		if err != nil {
			t.Fatal(err)
		}
		want := perFilePatches(t, g, base, head, changes, budget)
		if !reflect.DeepEqual(got, want) {
			for i := range got {
				if !reflect.DeepEqual(got[i], want[i]) {
					t.Fatalf("budget %d %q:\n got %+v\nwant %+v", budget, got[i].Path, got[i], want[i])
				}
			}
			t.Fatalf("budget %d differs", budget)
		}
		used := 0
		for _, c := range got {
			used += len(c.Patch)
		}
		if rest != budget-used {
			t.Fatalf("budget %d remaining %d used %d", budget, rest, used)
		}
	}
}

func TestPagePatchesFallBackWhenTheStreamIsTooLarge(t *testing.T) {
	g, base, head := pageFixture(t)
	ctx := context.Background()
	changes, _ := g.Changes(ctx, "org/repo", base, head)
	want := perFilePatches(t, g, base, head, changes, MaxPatchBytes)
	saved := pagePatchStreamBytes
	defer func() { pagePatchStreamBytes = saved }()
	for _, limit := range []int{1, 300, 40 << 10} {
		pagePatchStreamBytes = limit
		before := pageFallbacks.Load()
		got, _, err := g.PatchChanges(ctx, "org/repo", base, head, changes, MaxPatchBytes)
		if err != nil || !reflect.DeepEqual(got, want) || pageFallbacks.Load() == before {
			t.Fatalf("stream limit %d: %v", limit, err)
		}
	}
}

func TestHeaderPath(t *testing.T) {
	for rest, want := range map[string]string{
		"a/x b/x":                           "x",
		"a/a b/c b/a b/c":                   "a b/c",
		`"a/quote\"d" "b/quote\"d"`:         `quote"d`,
		`"a/\303\274.txt" "b/\303\274.txt"`: "ü.txt",
		`"a/tab\tx" "b/tab\tx"`:             "tab\tx",
	} {
		if got, ok := headerPath(rest); !ok || got != want {
			t.Fatalf("%s: %q %v", rest, got, ok)
		}
	}
	for _, rest := range []string{"a/x b/y", "x", `"a/unterminated`, "a/xx b/x"} {
		if _, ok := headerPath(rest); ok {
			t.Fatalf("accepted %s", rest)
		}
	}
}

func TestPagePatchesStopOnceTheBudgetIsSpent(t *testing.T) {
	base, head := map[string]string{}, map[string]string{}
	for i := 0; i < 30; i++ {
		name := "gen/" + string(rune('a'+i%26)) + strings.Repeat("x", i/26) + ".txt"
		base[name] = "old\n"
		head[name] = strings.Repeat("generated line\n", 8000)
	}
	g, b, h := diffFixture(t, base, head, nil)
	ctx := context.Background()
	changes, err := g.Changes(ctx, "org/repo", b, h)
	if err != nil || len(changes) != 30 {
		t.Fatalf("changes %d %v", len(changes), err)
	}
	stops, fallbacks := pageBudgetStops.Load(), pageFallbacks.Load()
	got, rest, err := g.PatchChanges(ctx, "org/repo", b, h, changes, MaxPatchBytes)
	if err != nil || rest >= 64<<10 || pageBudgetStops.Load() != stops+1 || pageFallbacks.Load() != fallbacks {
		t.Fatalf("stop not taken: rest=%d err=%v", rest, err)
	}
	if want := perFilePatches(t, g, b, h, changes, MaxPatchBytes); !reflect.DeepEqual(got, want) {
		t.Fatal("early stop changed the page")
	}
}

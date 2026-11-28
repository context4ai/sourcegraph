package gitstore

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestIsolateSurvivesRemovalOfOldGeneration(t *testing.T) {
	root := t.TempDir()
	repo := "team/app"
	work := t.TempDir()
	gitRun(t, work, "init", "-q")
	os.WriteFile(filepath.Join(work, "a.txt"), []byte("one\n"), 0644)
	gitRun(t, work, "add", ".")
	gitRun(t, work, "commit", "-qm", "one")
	first := gitRun(t, work, "rev-parse", "HEAD")
	os.WriteFile(filepath.Join(work, "b.txt"), []byte("two\n"), 0644)
	gitRun(t, work, "add", ".")
	gitRun(t, work, "commit", "-qm", "two")
	second := gitRun(t, work, "rev-parse", "HEAD")
	old, _ := RepositoryDirAt(root, repo, 0)
	gitRun(t, root, "init", "-q", "--bare", old)
	gitRun(t, work, "push", "-q", old, "HEAD:refs/heads/main")
	gitRun(t, old, "repack", "-q", "-a", "-d")
	// One loose object as well.
	blob := gitRun(t, work, "hash-object", "-w", "a.txt")
	_ = blob
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	n, err := s.CreateEpoch(repo, 1)
	if err != nil || n != 1 {
		t.Fatalf("epoch %d %v", n, err)
	}
	if again, _ := s.CreateEpoch(repo, 1); again != 2 {
		t.Fatalf("second reservation %d, want 2", again)
	}
	res, err := s.Isolate(context.Background(), repo, 0, 1, []string{first, second, strings.Repeat("a", 40)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Packs != 1 || len(res.Missing) != 1 {
		t.Fatalf("result %+v", res)
	}
	if err = os.RemoveAll(old); err != nil {
		t.Fatal(err)
	}
	isolated := s.AtEpoch(1)
	if _, err = isolated.Snapshot(context.Background(), repo, second); err != nil {
		t.Fatalf("read after removal: %v", err)
	}
	dir, _ := RepositoryDirAt(root, repo, 1)
	if refs := gitRun(t, dir, "for-each-ref", "--format=%(refname)"); !strings.Contains(refs, "refs/snapshots/"+first) || !strings.Contains(refs, "refs/snapshots/"+second) {
		t.Fatalf("refs %q", refs)
	}
	shallow, _ := os.ReadFile(filepath.Join(dir, "shallow"))
	if strings.Count(string(shallow), "\n") != 2 {
		t.Fatalf("shallow %q", shallow)
	}
}

func TestReapRetiredPacksAfterDelay(t *testing.T) {
	p := t.TempDir()
	os.MkdirAll(filepath.Join(p, "objects", "pack"), 0755)
	base := filepath.Join(p, "objects", "pack", "pack-0123")
	os.WriteFile(base+".pack", nil, 0644)
	os.WriteFile(base+".idx", nil, 0644)
	if err := retirePacks(p, []string{base}, "", timeNowMinusHours(3)); err != nil {
		t.Fatal(err)
	}
	records, _ := readRetired(p)
	if len(records) != 1 {
		t.Fatalf("records %v", records)
	}
}

func timeNowMinusHours(h int) (t time.Time) { return time.Now().Add(-time.Duration(h) * time.Hour) }

// A rewrite that produces a pack an earlier rewrite retired (same objects,
// same name) takes it off the retired list, so it is never removed.
func TestRetirePacksSparesActivePack(t *testing.T) {
	p := t.TempDir()
	if err := retirePacks(p, []string{filepath.Join(p, "objects", "pack", "pack-x")}, "pack-y", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := retirePacks(p, []string{filepath.Join(p, "objects", "pack", "pack-y")}, "pack-x", time.Now()); err != nil {
		t.Fatal(err)
	}
	records, err := readRetired(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := records["pack-x"]; ok || len(records) != 1 {
		t.Fatalf("active pack still retired: %v", records)
	}
}

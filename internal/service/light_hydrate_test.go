package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
)

// A monorepo group's new head that differs little from a local version gets
// only its changed files downloaded and is marked local without an index.
func TestLightHydrateMakesNewHeadLocal(t *testing.T) {
	remote := newGitRemote(t)
	remote.run("config", "uploadpack.allowFilter", "true")
	remote.run("config", "uploadpack.allowAnySHA1InWant", "true")
	write := func(path, body string) {
		full := filepath.Join(remote.work, path)
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		remote.run("add", ".")
	}
	write("a/x.txt", "one\n")
	write("a/y.txt", "unchanged\n")
	write("other/z.txt", "outside the group\n")
	c1 := remote.commit("one")
	root := t.TempDir()
	git, err := gitstore.New(root)
	if err != nil {
		t.Fatal(err)
	}
	job := control.Job{ID: "sync-1", Kind: "sync", Group: "a", State: "running", Owner: "w", LeaseUntil: time.Now().Add(time.Hour)}
	db := &managementStore{repo: control.Repository{Name: "org/repo", Enabled: true, CodeHost: "https://fixture.example", IndexMode: control.IndexModeMonorepo,
		PathGroups: []control.PathGroup{{Name: "a", Paths: []string{"a"}}}, Policy: control.Policy{Branches: []string{"main"}, Count: 10}, Jobs: []control.Job{job}}}
	s := &Service{DB: db, Root: root, Git: git, Helper: "/bin/false", Token: "fixture-token"}
	ctx := context.Background()
	if err := s.sync(ctx, db.repo, job); err != nil {
		t.Fatal(err)
	}
	// c1's contents made local as indexing does.
	store, _, err := s.groupGit(ctx, db.repo, "a")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.withGitCredential(ctx, db.repo, func(token string) error {
		return store.HydratePaths(ctx, "org/repo", c1, []string{"a"}, s.fetchOptions(db.repo, token))
	}); err != nil {
		t.Fatal(err)
	}
	if err = s.markContentReady(ctx, "org/repo", control.Job{ID: job.ID, Owner: job.Owner, Fence: job.Fence, Group: "a", Commit: c1}); err != nil {
		t.Fatal(err)
	}
	write("a/x.txt", "two\n")
	c2 := remote.commit("two")
	if err := s.sync(ctx, db.repo, job); err != nil {
		t.Fatal(err)
	}
	local := func(path string) bool {
		dir, gitBin, err := store.ObjectDir(ctx, "org/repo", c2)
		if err != nil {
			t.Fatal(err)
		}
		c := exec.Command(gitBin, "--git-dir="+dir, "cat-file", "-p", c2+":"+path)
		c.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
		return c.Run() == nil
	}
	if local("a/x.txt") {
		t.Fatal("setup: the changed file was already local after sync")
	}
	s.hydrateNewHeads(ctx, "org/repo", job)
	v, ok := db.repo.ScopedVersion("a", c2)
	if !ok || !v.ContentReady || v.Generation != 0 {
		t.Fatalf("new head not made local: %+v", v)
	}
	dir, gitBin, err := store.ObjectDir(ctx, "org/repo", c2)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"a/x.txt", "a/y.txt"} {
		c := exec.Command(gitBin, "--git-dir="+dir, "cat-file", "-p", c2+":"+path)
		c.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%s not local at the new head: %v %s", path, err, out)
		}
	}
}

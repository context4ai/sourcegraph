package gitstore

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A local copy that lost an object of a kept commit (as a large monorepo
// did) made every later fetch fail: the host skips objects of commits the copy
// advertises. Collection must refuse to drop such objects, and the next fetch
// repairs the copy by fetching without negotiation.
func TestLostObjectIsNotDroppedAndFetchRepairsIt(t *testing.T) {
	work := t.TempDir()
	env := append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=t@example.test", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=t@example.test")
	git := func(dir string, args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir, c.Env = dir, env
		b, e := c.CombinedOutput()
		if e != nil {
			t.Fatalf("%v: %v %s", args, e, b)
		}
		return strings.TrimSpace(string(b))
	}
	git(work, "init", "-q", "-b", "main")
	write := func(name, body string) {
		if e := os.WriteFile(filepath.Join(work, name), []byte(body), 0o600); e != nil {
			t.Fatal(e)
		}
	}
	write("shared.txt", "unchanged between commits\n")
	write("changing.txt", "one\n")
	git(work, "add", ".")
	git(work, "commit", "-qm", "first")
	first := git(work, "rev-parse", "HEAD")
	shared := git(work, "rev-parse", "HEAD:shared.txt")

	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(t.TempDir(), "git")
	script := "#!/bin/sh\nallow=never\nfor arg in \"$@\"; do case \"$arg\" in fetch|ls-remote) allow=always;; esac; done\nexec '" + realGit + "' -c protocol.file.allow=$allow -c 'url.file://" + work + ".insteadOf=https://fixture.example/org/repo.git' \"$@\"\n"
	if err = os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	s.git = wrapper
	ctx := context.Background()
	options := FetchOptions{Host: "https://fixture.example", Anonymous: true, CredentialHelper: "/bin/false", Branches: []string{"main"}, Snapshot: true}
	if err = s.Fetch(ctx, "org/repo", options); err != nil {
		t.Fatal(err)
	}

	// Lose the shared blob: unpack every object loose, then delete that one.
	p, err := s.repoPath("org/repo")
	if err != nil {
		t.Fatal(err)
	}
	packs, _ := filepath.Glob(filepath.Join(p, "objects", "pack", "pack-*.pack"))
	for _, pack := range packs {
		moved := pack + ".moved"
		if err = os.Rename(pack, moved); err != nil {
			t.Fatal(err)
		}
		os.Remove(strings.TrimSuffix(pack, ".pack") + ".idx")
		c := exec.Command("git", "unpack-objects", "-q")
		c.Dir, c.Env = p, env
		in, _ := os.Open(moved)
		c.Stdin = in
		if b, e := c.CombinedOutput(); e != nil {
			t.Fatalf("unpack: %v %s", e, b)
		}
		in.Close()
		os.Remove(moved)
	}
	lost := filepath.Join(p, "objects", shared[:2], shared[2:])
	if err = os.Remove(lost); err != nil {
		t.Fatal(err)
	}

	// Collection must not publish a pack without it (and delete what is left).
	if err = s.RetainSnapshots(ctx, "org/repo", []string{first}); err == nil {
		t.Fatal("collection repacked a copy missing an object of a kept commit")
	}
	if _, err = os.Stat(filepath.Join(p, "objects", first[:2], first[2:])); err != nil {
		t.Fatalf("collection removed objects after failing: %v", err)
	}

	// The host moves on; the unchanged blob is not resent to a copy that has
	// the first commit, so a normal fetch fails, and the refetch repairs it.
	write("changing.txt", "two\n")
	git(work, "commit", "-qam", "second")
	second := git(work, "rev-parse", "HEAD")
	if err = s.Fetch(ctx, "org/repo", options); err != nil {
		t.Fatalf("fetch did not repair the copy: %v", err)
	}
	c := exec.Command("git", "cat-file", "-e", second+":shared.txt")
	c.Dir, c.Env = p, env
	if b, e := c.CombinedOutput(); e != nil {
		t.Fatalf("shared blob still missing: %v %s", e, b)
	}
}

func TestMissingLocalObjectsPattern(t *testing.T) {
	for _, line := range []string{
		"fatal: missing blob object '95ecb1110aab7e2805f00344e9e44dd3bb3dd4ee'\nerror: remote did not send all necessary objects",
		"error: object 95ecb1110aab7e2805f00344e9e44dd3bb3dd4ee is missing",
	} {
		if !missingLocalObjects(line) {
			t.Errorf("not recognised: %q", line)
		}
	}
	for _, line := range []string{"fatal: unable to access 'https://x/': Could not resolve host", "fatal: Authentication failed", "error: RPC failed; curl 56"} {
		if missingLocalObjects(line) {
			t.Errorf("network failure taken for lost objects: %q", line)
		}
	}
}

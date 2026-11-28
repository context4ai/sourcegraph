package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/config"
	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
)

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=f", "GIT_AUTHOR_EMAIL=f@e", "GIT_COMMITTER_NAME=f", "GIT_COMMITTER_EMAIL=f@e")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func gitBytes(t *testing.T, dir string, args ...string) []byte {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	out, err := c.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return out
}

// remoteFixture: two commits with the files remote readers care about.
func remoteFixture(t *testing.T) (s *Service, db *readManyStore, bare, base, head string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	gitIn(t, work, "init", "-q", "-b", "main")
	write := func(name, body string, mode os.FileMode) {
		p := filepath.Join(work, name)
		os.MkdirAll(filepath.Dir(p), 0755)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	line := strings.Repeat("y", 79) + "\n"
	write("a/keep.txt", "keep\n", 0644)
	write("a/old.txt", "old\n", 0644)
	write("a/big.txt", strings.Repeat(line, 2700), 0644)
	write("a/type.txt", "file then link\n", 0644)
	write("b/deep/x.txt", "x\n", 0644)
	write("crlf.txt", "one\r\ntwo\r\n", 0644)
	write("noeol.txt", "last", 0644)
	write("empty.txt", "", 0644)
	write("bin.dat", "a\x00b\xff", 0644)
	write("latin1.txt", "caf\xe9\n", 0644)
	write("tool.sh", "#!/bin/sh\n", 0755)
	os.Symlink("a/keep.txt", filepath.Join(work, "link"))
	os.Symlink("b", filepath.Join(work, "linkdir"))
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "commit", "-qm", "base")
	base = gitIn(t, work, "rev-parse", "HEAD")
	write("a/new.txt", "new\n", 0644)
	os.Remove(filepath.Join(work, "a/old.txt"))
	write("a/big.txt", strings.Repeat(strings.Repeat("z", 79)+"\n", 2700), 0644)
	os.Remove(filepath.Join(work, "a/type.txt"))
	os.Symlink("keep.txt", filepath.Join(work, "a/type.txt"))
	gitIn(t, work, "add", "-A")
	gitIn(t, work, "update-index", "--add", "--cacheinfo", "160000,"+base+",module")
	gitIn(t, work, "commit", "-qm", "head")
	head = gitIn(t, work, "rev-parse", "HEAD")
	bare, err = gitstore.RepositoryDir(root, "org/repo")
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Dir(bare), 0750)
	gitIn(t, work, "clone", "-q", "--bare", work, bare)
	g, err := gitstore.New(root)
	if err != nil {
		t.Fatal(err)
	}
	db = &readManyStore{repo: control.Repository{Name: "org/repo", Enabled: true, CodeProvider: "github", CodeHost: "https://github.com", Policy: control.Policy{Branches: []string{"main"}}, Heads: map[string]string{"main": head}, Versions: []control.Version{{Commit: base, Generation: 1}, {Commit: head, Generation: 1}}}}
	s = &Service{Root: root, Git: g, DB: db, metrics: Metrics{queue: make(chan observation, 64)}}
	return s, db, bare, base, head
}

func codeOf(err error) string {
	var ce *contract.Error
	if errors.As(err, &ce) {
		return ce.Code
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

// The metadata diff matches git diff --name-status and diff-tree --raw.
func TestMetadataDiffMatchesGit(t *testing.T) {
	s, _, bare, base, head := remoteFixture(t)
	ctx := context.Background()
	raw := gitIn(t, bare, "diff-tree", "-r", "--raw", "--no-renames", base, head)
	want := map[string][4]string{}
	for _, row := range strings.Split(raw, "\n") {
		meta, path, _ := strings.Cut(row, "\t")
		f := strings.Fields(meta)
		want[path] = [4]string{strings.TrimPrefix(f[0], ":"), f[1], f[2], f[3]}
	}
	status := gitIn(t, bare, "diff", "--name-status", "--no-renames", base, head)
	kinds := map[string]string{}
	for _, row := range strings.Split(status, "\n") {
		k, p, _ := strings.Cut(row, "\t")
		kinds[p] = k
	}
	var got []gitstore.Change
	after := ""
	for {
		out, err := s.Diff(ctx, "org/repo", contract.DiffRequest{Base: base, Head: head, First: 2, After: after, NamesOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, out.Changes...)
		if !out.HasMoreResults {
			break
		}
		after = out.NextCursor
	}
	if len(got) != len(want) {
		t.Fatalf("%d changes, want %d", len(got), len(want))
	}
	for _, c := range got {
		w := want[c.Path]
		if c.OldMode != w[0] || c.NewMode != w[1] || c.OldOID != w[2] || c.NewOID != w[3] || c.ChangeKind != kinds[c.Path] || c.Patch != "" {
			t.Errorf("%s: %+v want %v %s", c.Path, c, w, kinds[c.Path])
		}
	}
	if w := want["a/type.txt"]; w[1] != "120000" {
		t.Fatalf("fixture: type change %v", w)
	}
	if _, err := s.Diff(ctx, "org/repo", contract.DiffRequest{Base: base, Head: head, First: 1000, NamesOnly: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Diff(ctx, "org/repo", contract.DiffRequest{Base: base, Head: head, First: 1001, NamesOnly: true}); codeOf(err) != "INVALID_LIMIT" {
		t.Fatal(err)
	}
	// Patch diffs keep their output: no modes, limit 100.
	out, err := s.Diff(ctx, "org/repo", contract.DiffRequest{Base: base, Head: head, First: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range out.Changes {
		if c.OldMode != "" || c.NewMode != "" {
			t.Fatalf("patch diff gained modes: %+v", c)
		}
	}
	b, _ := json.Marshal(out.Changes[0])
	if strings.Contains(string(b), "Mode") {
		t.Fatalf("patch diff JSON changed: %s", b)
	}
}

// A patch over 64 KiB returns its first whole lines, and only those count
// against the page budget.
func TestTruncatedPatchReturnsPrefix(t *testing.T) {
	s, _, _, base, head := remoteFixture(t)
	ctx := context.Background()
	changes, remaining, err := s.Git.PatchChanges(ctx, "org/repo", base, head, []gitstore.Change{{Path: "a/big.txt"}, {Path: "a/new.txt"}}, gitstore.MaxPatchBytes)
	if err != nil {
		t.Fatal(err)
	}
	big := changes[0]
	if !big.PatchTruncated || big.Patch == "" || len(big.Patch) > 64<<10 || !strings.HasSuffix(big.Patch, "\n") || !strings.HasPrefix(big.Patch, "diff --git") {
		t.Fatalf("truncated patch: %d bytes truncated=%v", len(big.Patch), big.PatchTruncated)
	}
	if changes[1].Patch == "" || changes[1].PatchTruncated {
		t.Fatalf("second patch: %+v", changes[1])
	}
	if used := gitstore.MaxPatchBytes - remaining; used != len(big.Patch)+len(changes[1].Patch) {
		t.Fatalf("budget charged %d for %d returned bytes", used, len(big.Patch)+len(changes[1].Patch))
	}
}

// A patch whose blob is not local fails instead of returning an empty patch.
func TestPatchOfMissingBlobFails(t *testing.T) {
	s, _, bare, base, head := remoteFixture(t)
	ctx := context.Background()
	oid := gitIn(t, bare, "rev-parse", head+":a/new.txt")
	unpackLoose(t, bare)
	if err := os.Remove(filepath.Join(bare, "objects", oid[:2], oid[2:])); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Git.PatchChanges(ctx, "org/repo", base, head, []gitstore.Change{{Path: "a/new.txt"}}, gitstore.MaxPatchBytes); err == nil {
		t.Fatal("missing blob produced a patch")
	}
}

// unpackLoose turns every packed object into a loose one.
func unpackLoose(t *testing.T, bare string) {
	t.Helper()
	packs, _ := filepath.Glob(filepath.Join(bare, "objects", "pack", "*.pack"))
	tmp := t.TempDir()
	for _, p := range packs {
		base := strings.TrimSuffix(p, ".pack")
		for _, ext := range []string{".pack", ".idx", ".rev"} {
			os.Rename(base+ext, filepath.Join(tmp, filepath.Base(base)+ext))
		}
		data, _ := os.ReadFile(filepath.Join(tmp, filepath.Base(p)))
		c := exec.Command("git", "--git-dir="+bare, "unpack-objects", "-q")
		c.Stdin = bytes.NewReader(data)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("unpack: %v %s", err, out)
		}
	}
}

// Raw reads return Git's bytes and blob IDs, never following links, and the
// fixed error codes.
func TestRawFileMatchesGitCatFile(t *testing.T) {
	for _, pooled := range []bool{false, true} {
		t.Run(fmt.Sprint("pooled=", pooled), func(t *testing.T) {
			s, _, bare, _, head := remoteFixture(t)
			if pooled {
				s.Git = s.Git.WithReaderPool()
				defer s.Git.CloseReaders()
			}
			ctx := context.Background()
			for _, path := range []string{"a/keep.txt", "crlf.txt", "noeol.txt", "empty.txt", "bin.dat", "latin1.txt", "tool.sh", "link", "linkdir", "a/type.txt"} {
				f, err := rawFile(s, ctx, "org/repo", contract.BlobRequest{Revision: head, Path: path}, 8<<20)
				if err != nil {
					t.Fatalf("%s: %v", path, err)
				}
				want := gitBytes(t, bare, "cat-file", "blob", head+":"+path)
				oid := gitIn(t, bare, "rev-parse", head+":"+path)
				kind := "file"
				if mode := strings.Fields(gitIn(t, bare, "ls-tree", head, "--", path))[0]; mode == "120000" {
					kind = "symlink"
				}
				if !bytes.Equal(f.Data, want) || f.BlobOID != oid || f.Kind != kind || f.Commit != head {
					t.Fatalf("%s: %q %s %s, want %q %s %s", path, f.Data, f.BlobOID, f.Kind, want, oid, kind)
				}
			}
			for path, code := range map[string]string{"a/old.txt": "FILE_NOT_FOUND", "missing": "FILE_NOT_FOUND", "linkdir/deep/x.txt": "FILE_NOT_FOUND", "a": "NOT_A_FILE", "b/deep": "NOT_A_FILE", "module": "NOT_A_FILE", "../x": "INVALID_PATH"} {
				if _, err := rawFile(s, ctx, "org/repo", contract.BlobRequest{Revision: head, Path: path}, 8<<20); codeOf(err) != code {
					t.Errorf("%s: %v, want %s", path, err, code)
				}
			}
			var ce *contract.Error
			_, err := rawFile(s, ctx, "org/repo", contract.BlobRequest{Revision: head, Path: "a/big.txt"}, 1000)
			if !errors.As(err, &ce) || ce.Code != "FILE_TOO_LARGE" || ce.HTTPStatus != 413 {
				t.Fatalf("too large: %v", err)
			}
			if _, err = rawFile(s, ctx, "org/repo", contract.BlobRequest{Revision: strings.Repeat("1", 40), Path: "a/keep.txt"}, 8<<20); codeOf(err) != "REVISION_NOT_ELIGIBLE" {
				t.Fatalf("not eligible: %v", err)
			}
		})
	}
}

func TestRawFileMissingBlobIsNotHydrated(t *testing.T) {
	s, _, bare, _, head := remoteFixture(t)
	oid := gitIn(t, bare, "rev-parse", head+":a/keep.txt")
	unpackLoose(t, bare)
	os.Remove(filepath.Join(bare, "objects", oid[:2], oid[2:]))
	for _, pooled := range []bool{false, true} {
		if pooled {
			s.Git = s.Git.WithReaderPool()
			defer s.Git.CloseReaders()
		}
		if _, err := rawFile(s, context.Background(), "org/repo", contract.BlobRequest{Revision: head, Path: "a/keep.txt"}, 8<<20); codeOf(err) != "GIT_OBJECT_NOT_HYDRATED" {
			t.Fatalf("pooled=%v: %v", pooled, err)
		}
	}
}

// monorepoFixture turns the fixture into a monorepo with group "a" covering
// a/ and group "b" covering b/, both synchronized at base and head.
func monorepoFixture(t *testing.T, s *Service, db *readManyStore, bare string, versions []control.Version) {
	t.Helper()
	db.repo.IndexMode = control.IndexModeMonorepo
	db.repo.PathGroups = []control.PathGroup{{Name: "a", Paths: []string{"a"}}, {Name: "b", Paths: []string{"b"}}}
	for _, name := range []string{"a", "b"} {
		path, err := gitstore.GroupRepositoryDir(s.Root, "org/repo", name)
		if err != nil {
			t.Fatal(err)
		}
		os.MkdirAll(filepath.Dir(path), 0750)
		gitIn(t, filepath.Dir(path), "clone", "-q", "--bare", bare, path)
		scope := db.repo.Scope(name)
		scope.Versions = append([]control.Version(nil), versions...)
		scope.Heads = db.repo.Heads
		db.repo.SetScope(name, scope)
	}
}

// Monorepo raw reads and metadata diffs need contents (raw) or only trees
// (metadata); old records indexed before ContentReady count as ready.
func TestMonorepoReadiness(t *testing.T) {
	s, db, bare, base, head := remoteFixture(t)
	ctx := context.Background()
	monorepoFixture(t, s, db, bare, []control.Version{{Commit: base}, {Commit: head}})
	if _, err := rawFile(s, ctx, "org/repo", contract.BlobRequest{Revision: head, Path: "a/keep.txt"}, 8<<20); codeOf(err) != "CONTENT_NOT_READY" {
		t.Fatalf("not downloaded: %v", err)
	}
	if _, err := s.Diff(ctx, "org/repo", contract.DiffRequest{Base: base, Head: head, First: 10}); codeOf(err) != "CONTENT_NOT_READY" {
		t.Fatalf("patch diff without contents: %v", err)
	}
	out, err := s.Diff(ctx, "org/repo", contract.DiffRequest{Base: base, Head: head, First: 10, NamesOnly: true})
	if err != nil || len(out.Changes) == 0 {
		t.Fatalf("metadata diff needs only trees: %+v %v", out, err)
	}
	for _, c := range out.Changes {
		if !strings.HasPrefix(c.Path, "a/") && !strings.HasPrefix(c.Path, "b/") {
			t.Fatalf("change outside the groups: %s", c.Path)
		}
	}
	if _, err := rawFile(s, ctx, "org/repo", contract.BlobRequest{Revision: head, Path: "crlf.txt"}, 8<<20); codeOf(err) != "PATH_NOT_REGISTERED" {
		t.Fatalf("outside groups: %v", err)
	}
	for _, v := range []control.Version{{Commit: head, ContentReady: true}, {Commit: head, Generation: 7}} {
		scope := db.repo.Scope("a")
		scope.Versions = []control.Version{{Commit: base}, v}
		db.repo.SetScope("a", scope)
		f, err := rawFile(s, ctx, "org/repo", contract.BlobRequest{Revision: head, Path: "a/keep.txt"}, 8<<20)
		if err != nil || string(f.Data) != "keep\n" {
			t.Fatalf("ready %+v: %v", v, err)
		}
	}
}

func readFrames(t *testing.T, body []byte) (map[string]any, []map[string]any, [][]byte) {
	t.Helper()
	r := bufio.NewReader(bytes.NewReader(body))
	headLine, _ := r.ReadBytes('\n')
	var head map[string]any
	json.Unmarshal(headLine, &head)
	var headers []map[string]any
	var datas [][]byte
	for {
		lineBytes, err := r.ReadBytes('\n')
		if err == io.EOF {
			break
		}
		var h map[string]any
		if err := json.Unmarshal(lineBytes, &h); err != nil {
			t.Fatalf("frame header %q: %v", lineBytes, err)
		}
		headers = append(headers, h)
		var data []byte
		if size, ok := h["Size"].(float64); ok {
			data = make([]byte, int(size))
			io.ReadFull(r, data)
		}
		datas = append(datas, data)
	}
	return head, headers, datas
}

func TestRawBatchFrames(t *testing.T) {
	s, _, bare, _, head := remoteFixture(t)
	ctx := context.Background()
	commit, items, err := rawFiles(s, ctx, "org/repo", contract.BlobsRequest{Revision: "main", Paths: []string{"bin.dat", "missing", "crlf.txt", "a", "link", "empty.txt"}}, 8<<20)
	if err != nil || commit != head || len(items) != 6 {
		t.Fatalf("%s %d %v", commit, len(items), err)
	}
	if items[1].Err == nil || items[1].Err.Code != "FILE_NOT_FOUND" || items[3].Err == nil || items[3].Err.Code != "NOT_A_FILE" {
		t.Fatalf("item errors: %+v %+v", items[1].Err, items[3].Err)
	}
	rec := &bufferWriter{h: map[string][]string{}}
	writeFrames(rec, commit, items)
	h, headers, datas := readFrames(t, rec.b.Bytes())
	if h["Commit"] != head || h["Count"] != float64(6) || len(headers) != 6 {
		t.Fatalf("frames: %v %d", h, len(headers))
	}
	for i, p := range []string{"bin.dat", "crlf.txt", "link", "empty.txt"} {
		idx := []int{0, 2, 4, 5}[i]
		want := gitBytes(t, bare, "cat-file", "blob", head+":"+p)
		if !bytes.Equal(datas[idx], want) || headers[idx]["BlobOID"] != gitIn(t, bare, "rev-parse", head+":"+p) {
			t.Fatalf("%s: %q", p, datas[idx])
		}
	}
	if headers[1]["Error"].(map[string]any)["Code"] != "FILE_NOT_FOUND" {
		t.Fatal(headers[1])
	}
	if _, _, err := rawFiles(s, ctx, "org/repo", contract.BlobsRequest{Revision: "main"}, 8<<20); codeOf(err) != "INVALID_READ_ITEMS" {
		t.Fatal(err)
	}
	// The batch budget turns later files into READ_BUDGET_EXCEEDED.
	paths := make([]string, 0, 100)
	for i := 0; i < 100; i++ {
		paths = append(paths, "a/big.txt")
	}
	_, items, err = rawFiles(s, ctx, "org/repo", contract.BlobsRequest{Revision: "main", Paths: paths}, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	total, exceeded := 0, 0
	for _, it := range items {
		total += len(it.Data)
		if it.Err != nil && it.Err.Code == "READ_BUDGET_EXCEEDED" {
			exceeded++
		}
	}
	if total > MaxBlobsBytes || exceeded == 0 {
		t.Fatalf("budget: %d bytes, %d exceeded", total, exceeded)
	}
}

func TestScopeAvailability(t *testing.T) {
	s, db, bare, base, head := remoteFixture(t)
	ctx := context.Background()
	db.repo.Jobs = []control.Job{{Kind: "sync", State: "succeeded", DurationSeconds: 12}, {Kind: "prepare", State: "queued", Group: "a"}}
	db.repo.LastIndexDurationSeconds = 30
	out, err := s.ScopeAvailability(ctx, "org/repo", contract.ScopeAvailabilityRequest{Revision: head, Paths: []string{"a/keep.txt"}})
	if err != nil || !out.Observed || out.Commit != head || !out.ContentReady || !out.IndexReady || out.CodeHost != "https://github.com" || out.CodeProvider != "github" || out.QueuedJobs != 1 || out.PreviousSyncSeconds != 12 || out.PreviousIndexSeconds != 30 || !out.Paths[0].Covered {
		t.Fatalf("full: %+v %v", out, err)
	}
	out, err = s.ScopeAvailability(ctx, "org/repo", contract.ScopeAvailabilityRequest{Revision: strings.Repeat("1", 40), Paths: []string{"a"}})
	if err != nil || out.Observed || out.Commit != "" {
		t.Fatalf("not observed: %+v %v", out, err)
	}
	monorepoFixture(t, s, db, bare, []control.Version{{Commit: base}, {Commit: head, ContentReady: true}})
	scope := db.repo.Scope("b")
	scope.Versions = []control.Version{{Commit: head, Generation: 3}}
	db.repo.SetScope("b", scope)
	out, err = s.ScopeAvailability(ctx, "org/repo", contract.ScopeAvailabilityRequest{Revision: head, Paths: []string{"a/keep.txt", "b/deep", "crlf.txt"}})
	if err != nil || out.GroupQueuedJobs["a"] != 1 {
		t.Fatalf("monorepo: %+v %v", out, err)
	}
	a, b, c := out.Paths[0], out.Paths[1], out.Paths[2]
	if a.Group != "a" || !a.ContentReady || a.IndexReady || b.Group != "b" || !b.ContentReady || !b.IndexReady || c.Covered || out.IndexReady || !out.ContentReady {
		t.Fatalf("paths: %+v %+v %+v overall %v %v", a, b, c, out.ContentReady, out.IndexReady)
	}
}

func TestDirectories(t *testing.T) {
	s, db, bare, base, head := remoteFixture(t)
	ctx := context.Background()
	want := strings.Split(gitIn(t, bare, "ls-tree", "-r", "-d", "--name-only", head), "\n")
	var got []string
	after := ""
	for {
		out, err := s.Directories(ctx, "org/repo", contract.DirectoriesRequest{Revision: head, First: 1, After: after})
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, out.Directories...)
		if !out.HasMoreResults {
			break
		}
		after = out.NextCursor
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%v want %v", got, want)
	}
	out, err := s.Directories(ctx, "org/repo", contract.DirectoriesRequest{Revision: head, Path: "b", First: 10})
	if err != nil || strings.Join(out.Directories, ",") != "b/deep" {
		t.Fatalf("prefix: %+v %v", out, err)
	}
	for path, code := range map[string]string{"a/keep.txt": "NOT_A_DIRECTORY", "nope": "FILE_NOT_FOUND", "linkdir": "NOT_A_DIRECTORY"} {
		if _, err := s.Directories(ctx, "org/repo", contract.DirectoriesRequest{Revision: head, Path: path, First: 10}); codeOf(err) != code {
			t.Errorf("%s: %v", path, err)
		}
	}
	monorepoFixture(t, s, db, bare, []control.Version{{Commit: base}, {Commit: head}})
	if out, err = s.Directories(ctx, "org/repo", contract.DirectoriesRequest{Revision: head, Path: "b", First: 10}); err != nil || strings.Join(out.Directories, ",") != "b/deep" {
		t.Fatalf("monorepo: %+v %v", out, err)
	}
	if _, err = s.Directories(ctx, "org/repo", contract.DirectoriesRequest{Revision: head, Path: "", First: 10}); codeOf(err) != "PATH_NOT_REGISTERED" {
		t.Fatalf("root outside groups: %v", err)
	}
}

// A full prepare never joins a content-only job; a content-only request
// joins live prepare work.
func TestContentOnlyJobs(t *testing.T) {
	r := control.Repository{Name: "org/repo", Enabled: true}
	now := control.Repository{}.ObservedAt
	content, err := r.QueueContentRequested(strings.Repeat("a", 40), "", "key-content-1", "d1", "u", now)
	if err != nil || !content.ContentOnly {
		t.Fatal(content, err)
	}
	full, err := r.QueueRequested("prepare", strings.Repeat("a", 40), "", "key-full-1", "d2", "u", now)
	if err != nil || full.ID == content.ID || full.ContentOnly {
		t.Fatalf("full joined content-only: %+v %v", full, err)
	}
	again, err := r.QueueContentRequested(strings.Repeat("a", 40), "", "key-content-2", "d3", "u", now)
	if err != nil || (again.ID != content.ID && again.ID != full.ID) {
		t.Fatalf("content-only did not join live work: %+v %v", again, err)
	}
}

type bufferWriter struct {
	h map[string][]string
	b bytes.Buffer
}

func (w *bufferWriter) Header() map[string][]string { return w.h }
func (w *bufferWriter) Write(p []byte) (int, error) { return w.b.Write(p) }
func (w *bufferWriter) WriteHeader(int)             {}

// writeFrames mirrors httpserver.writeRawFrames for this package's tests.
func writeFrames(w *bufferWriter, commit string, items []RawItem) {
	line := func(v any) { b, _ := json.Marshal(v); w.b.Write(append(b, '\n')) }
	line(map[string]any{"Commit": commit, "Count": len(items)})
	for _, it := range items {
		if it.Err != nil {
			line(map[string]any{"Path": it.Path, "Error": map[string]string{"Code": it.Err.Code}})
			continue
		}
		line(map[string]any{"Path": it.Path, "Kind": it.Kind, "BlobOID": it.BlobOID, "Size": len(it.Data)})
		w.b.Write(it.Data)
	}
	_ = strconv.Itoa
}

// A content-only prepare downloads the group's contents at an observed
// commit and marks them ready without building an index.
func TestContentOnlyPrepareHydratesWithoutIndex(t *testing.T) {
	s, db, bare, base, head := remoteFixture(t)
	ctx := context.Background()
	s.Helper, s.Token = "/bin/false", "fixture-token"
	s.DB = writableReadStore{db}
	monorepoFixture(t, s, db, bare, []control.Version{{Commit: base}, {Commit: head}})
	job, err := db.repo.QueueContentRequested(head, "a", "content-key", "digest", "tester", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	for i := range db.repo.Jobs {
		if db.repo.Jobs[i].ID == job.ID {
			db.repo.Jobs[i].State, db.repo.Jobs[i].Owner, db.repo.Jobs[i].Fence = "running", "worker", 1
			db.repo.Jobs[i].LeaseUntil = time.Now().Add(time.Hour)
			job = db.repo.Jobs[i]
		}
	}
	if _, err := rawFile(s, ctx, "org/repo", contract.BlobRequest{Revision: head, Path: "a/keep.txt"}, 8<<20); codeOf(err) != "CONTENT_NOT_READY" {
		t.Fatalf("before prepare: %v", err)
	}
	if err := s.prepareRevision(ctx, db.repo, job); err != nil {
		t.Fatal(err)
	}
	v, ok := db.repo.ScopedVersion("a", head)
	if !ok || !v.ContentReady || v.Generation != 0 {
		t.Fatalf("content-only prepare: %+v %v", v, ok)
	}
	if other, _ := db.repo.ScopedVersion("b", head); other.ContentReady {
		t.Fatal("another group was prepared")
	}
	f, err := rawFile(s, ctx, "org/repo", contract.BlobRequest{Revision: head, Path: "a/keep.txt"}, 8<<20)
	if err != nil || string(f.Data) != "keep\n" {
		t.Fatalf("after prepare: %q %v", f.Data, err)
	}
	for _, j := range db.repo.Jobs {
		if j.ID == job.ID && j.Stage != "downloading" {
			t.Fatalf("stage %q", j.Stage)
		}
	}
}

// A metadata diff whose base tree is missing from the group's Git answers
// SCOPE_NOT_READY (retryable) in monorepo mode.
func TestMonorepoMetadataDiffNotReady(t *testing.T) {
	s, db, bare, base, head := remoteFixture(t)
	ctx := context.Background()
	missing := strings.Repeat("e", 40)
	monorepoFixture(t, s, db, bare, []control.Version{{Commit: base}, {Commit: head}, {Commit: missing}})
	_, err := s.Diff(ctx, "org/repo", contract.DiffRequest{Base: missing, Head: head, First: 10, NamesOnly: true})
	var ce *contract.Error
	if !errors.As(err, &ce) || ce.Code != "SCOPE_NOT_READY" || ce.HTTPStatus != 409 || !ce.Retryable {
		t.Fatalf("missing tree: %#v", err)
	}
}

// writableReadStore lets worker steps record their state in a readManyStore.
type writableReadStore struct{ *readManyStore }

func (db writableReadStore) Replace(_ context.Context, r control.Repository, _ int64) error {
	db.repo = r
	return nil
}

// A remaining page budget smaller than one pipe read still returns the
// patch's leading whole lines.
func TestTruncatedPatchWithSmallBudget(t *testing.T) {
	s, _, _, base, head := remoteFixture(t)
	changes, remaining, err := s.Git.PatchChanges(context.Background(), "org/repo", base, head, []gitstore.Change{{Path: "a/big.txt"}}, 26<<10)
	if err != nil {
		t.Fatal(err)
	}
	big := changes[0]
	if !big.PatchTruncated || big.Binary || big.Patch == "" || len(big.Patch) > 26<<10 || !strings.HasSuffix(big.Patch, "\n") {
		t.Fatalf("small budget: %d bytes truncated=%v binary=%v", len(big.Patch), big.PatchTruncated, big.Binary)
	}
	if remaining != 26<<10-len(big.Patch) {
		t.Fatalf("remaining %d after %d bytes", remaining, len(big.Patch))
	}
}

// A file above the per-file limit is FILE_TOO_LARGE even when the batch
// budget is smaller; one within the limit but over the budget is
// READ_BUDGET_EXCEEDED. Neither reads contents.
func TestRawFileLimitVersusBudget(t *testing.T) {
	for _, pooled := range []bool{false, true} {
		t.Run(fmt.Sprint("pooled=", pooled), func(t *testing.T) {
			s, _, _, _, head := remoteFixture(t)
			if pooled {
				s.Git = s.Git.WithReaderPool()
				defer s.Git.CloseReaders()
			}
			ctx := context.Background()
			for _, tc := range []struct {
				max, budget int64
				code        string
			}{{100 << 10, 10 << 10, "FILE_TOO_LARGE"}, {1 << 20, 100 << 10, "READ_BUDGET_EXCEEDED"}, {1 << 20, 1 << 20, ""}} {
				_, err := s.Git.RawFile(ctx, "org/repo", head, "a/big.txt", tc.max, tc.budget)
				if codeOf(err) != tc.code {
					t.Errorf("max %d budget %d: %v, want %q", tc.max, tc.budget, err, tc.code)
				}
			}
		})
	}
}

// After a content-only prepare (contents, no index or manifest) read and
// read_many serve the group like any indexed version.
func TestContentReadyVersionServesReads(t *testing.T) {
	s, db, bare, base, head := remoteFixture(t)
	ctx := context.Background()
	monorepoFixture(t, s, db, bare, []control.Version{{Commit: base}, {Commit: head, ContentReady: true}})
	f, err := s.Read(ctx, "org/repo", contract.ReadRequest{Revision: head, Path: "a/keep.txt", StartLine: 1, EndLine: 1})
	if err != nil || !strings.Contains(f.Content, "keep") {
		t.Fatalf("read: %+v %v", f, err)
	}
	many, err := s.ReadMany(ctx, "org/repo", head, []contract.ReadItemRequest{{Path: "a/keep.txt", StartLine: 1, EndLine: 1}, {Path: "b/deep/x.txt", StartLine: 1, EndLine: 1}})
	if err != nil || len(many.Items) != 2 || many.Items[0].File == nil || many.Items[1].File == nil {
		t.Fatalf("read_many: %+v %v", many, err)
	}
	if list, err := s.List(ctx, "org/repo", contract.ListRequest{Revision: head, Path: "a", First: 10}); err != nil || len(list.Entries) == 0 {
		t.Fatalf("list: %+v %v", list, err)
	}
	if _, err := s.Read(ctx, "org/repo", contract.ReadRequest{Revision: base, Path: "a/keep.txt", StartLine: 1, EndLine: 1}); codeOf(err) != "CONTENT_NOT_READY" {
		t.Fatalf("not downloaded: %v", err)
	}
}

// Raw reads use registered coverage only: an indexed version whose link
// manifest cannot be loaded still serves them.
func TestRawReadsIgnoreLinkManifests(t *testing.T) {
	s, db, bare, base, head := remoteFixture(t)
	ctx := context.Background()
	monorepoFixture(t, s, db, bare, []control.Version{{Commit: base}, {Commit: head, Generation: 9, LinkFormat: 1}})
	f, err := rawFile(s, ctx, "org/repo", contract.BlobRequest{Revision: head, Path: "a/keep.txt"}, 8<<20)
	if err != nil || string(f.Data) != "keep\n" {
		t.Fatalf("raw: %q %v", f.Data, err)
	}
	page, err := s.Directories(ctx, "org/repo", contract.DirectoriesRequest{Revision: head, Path: "b", First: 10})
	if err != nil || len(page.Directories) != 1 || page.Directories[0] != "b/deep" {
		t.Fatalf("directories: %+v %v", page, err)
	}
}

// Top-level readiness needs covered paths; unobserved commits still report
// coverage.
func TestScopeAvailabilityCoverage(t *testing.T) {
	s, db, bare, base, head := remoteFixture(t)
	ctx := context.Background()
	monorepoFixture(t, s, db, bare, []control.Version{{Commit: base}, {Commit: head}})
	out, err := s.ScopeAvailability(ctx, "org/repo", contract.ScopeAvailabilityRequest{Revision: head, Paths: []string{"crlf.txt"}})
	if err != nil || out.ContentReady || out.IndexReady || out.Paths[0].Covered {
		t.Fatalf("uncovered only: %+v %v", out, err)
	}
	out, err = s.ScopeAvailability(ctx, "org/repo", contract.ScopeAvailabilityRequest{Revision: head})
	if err != nil || out.ContentReady || out.IndexReady {
		t.Fatalf("no paths, groups not ready: %+v %v", out, err)
	}
	for _, g := range []string{"a", "b"} {
		scope := db.repo.Scope(g)
		scope.Versions = []control.Version{{Commit: base}, {Commit: head, ContentReady: true}}
		db.repo.SetScope(g, scope)
	}
	out, err = s.ScopeAvailability(ctx, "org/repo", contract.ScopeAvailabilityRequest{Revision: head})
	if err != nil || !out.ContentReady || out.IndexReady {
		t.Fatalf("no paths, all groups downloaded: %+v %v", out, err)
	}
	out, err = s.ScopeAvailability(ctx, "org/repo", contract.ScopeAvailabilityRequest{Revision: strings.Repeat("2", 40), Paths: []string{"b/deep", "crlf.txt"}})
	if err != nil || out.Observed || out.Paths[0].Group != "b" || !out.Paths[0].Covered || out.Paths[1].Covered {
		t.Fatalf("unobserved: %+v %v", out, err)
	}
	db.repo.PathGroups = nil
	out, err = s.ScopeAvailability(ctx, "org/repo", contract.ScopeAvailabilityRequest{Revision: head})
	if err != nil || out.ContentReady || out.IndexReady {
		t.Fatalf("no groups: %+v %v", out, err)
	}
}

// A Git failure with both commits local stays a server error instead of
// "not ready".
func TestMetadataDiffGitFailureIsNotNotReady(t *testing.T) {
	s, _, bare, base, head := remoteFixture(t)
	unpackLoose(t, bare)
	tree := gitIn(t, bare, "rev-parse", head+":a")
	if err := os.Remove(filepath.Join(bare, "objects", tree[:2], tree[2:])); err != nil {
		t.Fatal(err)
	}
	_, err := s.Diff(context.Background(), "org/repo", contract.DiffRequest{Base: base, Head: head, First: 10, NamesOnly: true})
	var ce *contract.Error
	if !errors.As(err, &ce) || ce.Code != "GIT_OPERATION_FAILED" || ce.HTTPStatus != 500 {
		t.Fatalf("corrupt tree: %#v", err)
	}
}

func TestRawLimitDefault(t *testing.T) {
	if rawLimit(0) != config.DefaultMaxBlobBytes || rawLimit(5) != 5 {
		t.Fatal("raw limit default")
	}
}

// A path literally inside a registered group whose middle segment is a
// symlink is absent from the commit's tree: FILE_NOT_FOUND, not
// PATH_NOT_REGISTERED.
func TestMonorepoRawReadBelowSymlinkIsNotFound(t *testing.T) {
	s, db, bare, base, head := remoteFixture(t)
	ctx := context.Background()
	monorepoFixture(t, s, db, bare, []control.Version{{Commit: base}, {Commit: head, ContentReady: true}})
	db.repo.PathGroups = append(db.repo.PathGroups, control.PathGroup{Name: "l", Paths: []string{"linkdir"}})
	path, err := gitstore.GroupRepositoryDir(s.Root, "org/repo", "l")
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Dir(path), 0750)
	gitIn(t, filepath.Dir(path), "clone", "-q", "--bare", bare, path)
	scope := db.repo.Scope("l")
	scope.Versions = []control.Version{{Commit: base}, {Commit: head, ContentReady: true}}
	db.repo.SetScope("l", scope)
	for _, pooled := range []bool{false, true} {
		if pooled {
			s.Git = s.Git.WithReaderPool()
			defer s.Git.CloseReaders()
		}
		if _, err := rawFile(s, ctx, "org/repo", contract.BlobRequest{Revision: head, Path: "linkdir/deep/x.txt"}, 8<<20); codeOf(err) != "FILE_NOT_FOUND" {
			t.Fatalf("pooled=%v below symlink: %v", pooled, err)
		}
		if _, err := rawFile(s, ctx, "org/repo", contract.BlobRequest{Revision: head, Path: "other/x.txt"}, 8<<20); codeOf(err) != "PATH_NOT_REGISTERED" {
			t.Fatalf("pooled=%v outside groups: %v", pooled, err)
		}
	}
}

// rawFile and rawFiles call the service and release the read slot at once.
func rawFile(s *Service, ctx context.Context, name string, q contract.BlobRequest, max int64) (gitstore.RawFile, error) {
	f, release, err := s.RawFile(ctx, name, q, max)
	release()
	return f, err
}

func rawFiles(s *Service, ctx context.Context, name string, q contract.BlobsRequest, max int64) (string, []RawItem, error) {
	commit, items, release, err := s.RawFiles(ctx, name, q, max)
	release()
	return commit, items, err
}

// The read slot is released on errors and held on success until release.
func TestRawSlotHeldUntilRelease(t *testing.T) {
	s, _, _, _, head := remoteFixture(t)
	ctx := context.Background()
	var releases []func()
	for range rawSlots {
		_, release, err := s.RawFile(ctx, "org/repo", contract.BlobRequest{Revision: head, Path: "a/keep.txt"}, 8<<20)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, _, err := s.RawFile(short, "org/repo", contract.BlobRequest{Revision: head, Path: "a/keep.txt"}, 8<<20); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("all slots held: %v", err)
	}
	releases[0]()
	_, release, err := s.RawFile(ctx, "org/repo", contract.BlobRequest{Revision: head, Path: "missing"}, 8<<20)
	release()
	if codeOf(err) != "FILE_NOT_FOUND" {
		t.Fatal(err)
	}
	// The failed read gave its slot back.
	_, release, err = s.RawFile(ctx, "org/repo", contract.BlobRequest{Revision: head, Path: "a/keep.txt"}, 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	release()
	for _, r := range releases[1:] {
		r()
	}
}

// Patch diffs keep their 1..100 page limit although MCP accepts 1000 for
// names_only.
func TestPatchDiffLimitStays100(t *testing.T) {
	s, _, _, base, head := remoteFixture(t)
	if _, err := s.Diff(context.Background(), "org/repo", contract.DiffRequest{Base: base, Head: head, First: 500}); codeOf(err) != "INVALID_LIMIT" {
		t.Fatalf("patch diff first=500: %v", err)
	}
}

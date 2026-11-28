package service

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
)

// monorepoAtNext is a monorepo whose group a was indexed at old (a real
// commit with a/doc) and then synced to next, which is not indexed yet.
func monorepoAtNext(t *testing.T) (*Service, string, string) {
	t.Helper()
	s, db, bare, old := readManyFixture(t, map[string]string{"a/doc": "old\n"})
	// next was fetched by the sync (it adds a/new) but is not indexed yet.
	tree := readManyTree(t, bare, map[string]string{"a/doc": "new\n", "a/new": "added\n"})
	next := readManyGit(t, bare, "", "commit-tree", tree, "-p", old, "-m", "next")
	readManyGit(t, bare, "", "update-ref", "refs/heads/main", next)
	groupPath, err := gitstore.GroupRepositoryDir(s.Root, "org/repo", "a")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Dir(groupPath), 0o750); err != nil {
		t.Fatal(err)
	}
	readManyGit(t, groupPath, "", "clone", "--bare", bare, groupPath)
	r := db.repo
	r.IndexMode = control.IndexModeMonorepo
	r.PathGroups = []control.PathGroup{{Name: "a", Paths: []string{"a"}}}
	r.Scopes = map[string]control.ScopeState{"a": {Heads: map[string]string{"main": old}, ObservedAt: time.Now(), Versions: []control.Version{{Commit: old, Generation: 1}}}}
	noteReadyHeads(&r)
	scope := r.Scopes["a"]
	scope.Heads = map[string]string{"main": next}
	scope.Versions = append([]control.Version{{Commit: next}}, scope.Versions...)
	r.Scopes["a"] = scope
	noteReadyHeads(&r)
	if r.ReadyHeads["main"].Commit != old {
		t.Fatalf("ready heads: %+v", r.ReadyHeads)
	}
	db.repo = r
	return s, old, next
}

func TestReadAndReadManyFallBackToReadyHead(t *testing.T) {
	s, old, next := monorepoAtNext(t)
	ctx := context.Background()
	file, err := s.Read(ctx, "org/repo", contract.ReadRequest{Revision: "main", Path: "a/doc", StartLine: 1, EndLine: 1})
	if err != nil || file.Content != "old\n" || file.Commit != old || file.ServedHead == nil || file.ServedHead.Latest != next {
		t.Fatalf("read: %+v %v", file, err)
	}
	// A file only the newest head has: report that head is not ready, not 404.
	if _, err = s.Read(ctx, "org/repo", contract.ReadRequest{Revision: "main", Path: "a/new", StartLine: 1, EndLine: 1}); code(err) != "CONTENT_NOT_READY" {
		t.Fatalf("file only in the newest head: %v", err)
	}
	// Listing needs only Git trees, which the sync fetched: the newest head answers.
	tree, err := s.List(ctx, "org/repo", contract.ListRequest{Revision: "main", Path: "a", First: 10})
	if err != nil || tree.Commit != next || tree.ServedHead != nil || len(tree.Entries) != 2 {
		t.Fatalf("list: %+v %v", tree, err)
	}
	batch, err := s.ReadMany(ctx, "org/repo", "main", []contract.ReadItemRequest{{Path: "a/doc", StartLine: 1, EndLine: 1}})
	if err != nil || batch.Commit != old || batch.ServedHead == nil || batch.Items[0].File == nil || batch.Items[0].File.Content != "old\n" {
		t.Fatalf("read_many: %+v %v", batch, err)
	}
	// An exact commit keeps per-item failures and is never substituted.
	batch, err = s.ReadMany(ctx, "org/repo", next, []contract.ReadItemRequest{{Path: "a/doc", StartLine: 1, EndLine: 1}})
	if err != nil || batch.Commit != next || batch.ServedHead != nil {
		t.Fatalf("read_many exact: %+v %v", batch, err)
	}
	readManyAssertError(t, batch.Items[0], "CONTENT_NOT_READY")
}

// Plugin discovery reports unready roots as issues, so the decision to use the
// ready head is made up front from the same readiness check.
func TestPluginDiscoveryChoosesReadyHead(t *testing.T) {
	s, old, _ := monorepoAtNext(t)
	r, err := s.Repo(context.Background(), "org/repo")
	if err != nil {
		t.Fatal(err)
	}
	v, err := eligible(r, "main")
	if err != nil {
		t.Fatal(err)
	}
	probes := []string{}
	for _, root := range pluginRoots(r) {
		probes = append(probes, path.Join(root, "plugin-probe"))
	}
	chosen := readyFor(r, v, func(at control.Version) error {
		loaded, e := s.contentRepository(r, at.Commit)
		if e != nil {
			return e
		}
		return s.contentReady(loaded, at.Commit, probes)
	})
	if chosen.Commit != old || chosen.Served == nil {
		t.Fatalf("plugins at: %+v", chosen)
	}
}

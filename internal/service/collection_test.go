package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
	"github.com/context4ai/sourcegraph/internal/indexer"
	"github.com/context4ai/sourcegraph/internal/zoektclient"
)

type collectionStore struct {
	Store
	repos map[string]control.Repository
}

func (db *collectionStore) Get(_ context.Context, name string) (control.Repository, error) {
	r, ok := db.repos[name]
	if !ok {
		return r, contract.Fail("REPOSITORY_NOT_FOUND", "Repository is not available.", 404)
	}
	return r, nil
}
func (db *collectionStore) Replace(_ context.Context, r control.Repository, _ int64) error {
	db.repos[r.Name] = r
	return nil
}
func (db *collectionStore) List(context.Context, string, int) ([]control.Repository, error) {
	out := []control.Repository{}
	for _, r := range db.repos {
		out = append(out, r)
	}
	return out, nil
}

const collectionSHA = "1111111111111111111111111111111111111111"

// writeGeneration writes one manifest and shard; old moves both past expiredAge.
func writeGeneration(t *testing.T, root, repo string, id uint32, old bool) string {
	t.Helper()
	shard := "snapshot-" + strconv.FormatUint(uint64(id), 10) + "_0.zoekt"
	for _, dir := range []string{"manifests", "index"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	a := indexer.Artifact{Target: zoektclient.Target{Repo: repo, Commit: collectionSHA, RepositoryID: id}, Shards: []string{shard}}
	b, _ := json.Marshal(a)
	manifest := filepath.Join(root, "manifests", strconv.FormatUint(uint64(id), 10)+".json")
	if err := os.WriteFile(manifest, b, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "index", shard), make([]byte, 1000), 0600); err != nil {
		t.Fatal(err)
	}
	if old {
		past := time.Now().Add(-time.Hour)
		os.Chtimes(manifest, past, past)
	}
	return manifest
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func TestCollectRetiresUnreferencedPerRepositoryWhileAnotherIsBusy(t *testing.T) {
	root := t.TempDir()
	db := &collectionStore{repos: map[string]control.Repository{
		"org/a": {Name: "org/a", Enabled: true, Versions: []control.Version{{Commit: collectionSHA, Generation: 1}}},
		"org/b": {Name: "org/b", Enabled: true},
	}}
	s := &Service{DB: db, Root: root}
	kept := writeGeneration(t, root, "org/a", 1, true)
	expired := writeGeneration(t, root, "org/a", 2, true)
	young := writeGeneration(t, root, "org/a", 3, false)
	busy := writeGeneration(t, root, "org/b", 4, true)
	removedRepo := writeGeneration(t, root, "org/gone", 5, true)
	release, ok := s.acquireRepository("org/b")
	if !ok {
		t.Fatal("could not hold org/b")
	}
	round, err := s.Collect(context.Background())
	release()
	if err != nil {
		t.Fatal(err)
	}
	if !exists(kept) || !exists(young) || !exists(busy) || exists(expired) || exists(removedRepo) {
		t.Fatalf("kept=%v young=%v busy=%v expired=%v gone=%v", exists(kept), exists(young), exists(busy), exists(expired), exists(removedRepo))
	}
	if round.RemovedGenerations != 2 || round.ReclaimedBytes != 2000 || round.BusyRepositories != 1 || round.PendingGenerations != 1 || round.PendingBytes != 1000 {
		t.Fatalf("round = %+v", round)
	}
	if !db.repos["org/a"].DiskUsagePending {
		t.Fatal("collection must request a fresh disk sample")
	}
	if s.IndexCollection().LastReclaimAt.IsZero() {
		t.Fatal("status must record the reclaim")
	}
	if round, _ = s.Collect(context.Background()); round.RemovedGenerations != 1 || exists(busy) {
		t.Fatalf("the busy repository is collected on the next round: %+v", round)
	}
}

// The budget bounds active data only: indexes no retained version references
// (expired, or published but not recorded yet) wait for collection and do not
// count, so they can never push a repository into eviction.
func TestStorageBudgetCountsOnlyReferencedIndexes(t *testing.T) {
	root := t.TempDir()
	// The meter counts allocated 4 KiB blocks: one generation (shard and
	// manifest) fits the in-flight ceiling, two do not.
	r := control.Repository{Name: "org/a", Enabled: true, MaxStorageBytes: 8000, Versions: []control.Version{{Commit: collectionSHA, Generation: 1}}}
	db := &collectionStore{repos: map[string]control.Repository{"org/a": r}}
	s := &Service{DB: db, Root: root}
	writeGeneration(t, root, "org/a", 1, true)
	expired := writeGeneration(t, root, "org/a", 2, true)
	writeGeneration(t, root, "org/a", 3, false)
	if err := s.checkRepositoryBudget(context.Background(), r); err != nil {
		t.Fatalf("unreferenced indexes counted against the budget: %v", err)
	}
	if !exists(expired) {
		t.Fatal("the budget check removed files; collection owns that")
	}
	// A second referenced generation does count.
	r.Versions = append(r.Versions, control.Version{Commit: strings.Repeat("3", 40), Generation: 3})
	var ce *contract.Error
	if err := s.checkRepositoryBudget(context.Background(), r); !errors.As(err, &ce) || ce.Code != "REPOSITORY_STORAGE_LIMIT" {
		t.Fatalf("referenced indexes over the ceiling: %v", err)
	}
}

func TestCleanupFallsBackToExpiredIndexesWhenLatestIsNotReady(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"repos", "manifests", "index"} {
		os.MkdirAll(filepath.Join(root, dir), 0700)
	}
	head := "2222222222222222222222222222222222222222"
	r := control.Repository{Name: "org/a", Enabled: true, Revision: 3, Policy: control.Policy{Branches: []string{"main"}, Count: 10},
		Heads: map[string]string{"main": head}, Versions: []control.Version{{Commit: collectionSHA, Generation: 1}, {Commit: head}}}
	db := &collectionStore{repos: map[string]control.Repository{"org/a": r}}
	s := &Service{DB: db, Root: root}
	writeGeneration(t, root, "org/a", 1, true)
	writeGeneration(t, root, "org/a", 2, true)
	p, err := s.PreviewMaintenance(context.Background(), "org/a", "cleanup")
	if err != nil {
		t.Fatal(err)
	}
	if !p.ExpiredOnly || p.RemoveGenerations != 1 || len(p.artifacts) != 1 || p.artifacts[0].Target.RepositoryID != 2 {
		t.Fatalf("plan = %+v", p)
	}
}

func TestPrepareRequiresAdministratorOrRepositoryManager(t *testing.T) {
	db := &collectionStore{repos: map[string]control.Repository{"org/a": {Name: "org/a", Enabled: true, ManagersSet: true, Managers: []string{"u1"}}}}
	s := &Service{DB: db}
	base := context.Background()
	cases := []struct {
		name string
		ctx  context.Context
		ok   bool
	}{
		{"service credential", identity.WithAdmin(base), true},
		{"administrator token", identity.WithTokenOwnerAdmin(identity.WithActor(base, "api-key:u9:k")), true},
		{"manager session", identity.WithActor(base, "sso:u1"), true},
		{"manager token", identity.WithActor(base, "api-key:u1:k"), true},
		{"other user token", identity.WithActor(base, "api-key:u2:k"), false},
		{"anonymous", identity.WithAnonymous(base, "anon"), false},
	}
	for _, c := range cases {
		if err := s.AuthorizePrepare(c.ctx, "org/a"); (err == nil) != c.ok {
			t.Errorf("%s: err=%v", c.name, err)
		}
	}
	if ok, err := s.ManagesAnyRepository(base, "u1"); !ok || err != nil {
		t.Fatalf("u1 manages org/a: %v %v", ok, err)
	}
	if ok, _ := s.ManagesAnyRepository(base, "u2"); ok {
		t.Fatal("u2 manages nothing")
	}
}

// The manifest directory is shared: a manifest collected after the listing,
// or one a build is still writing, does not fail a measurement; an old
// invalid manifest still does.
func TestRepositoryArtifactsToleratesConcurrentManifests(t *testing.T) {
	root := t.TempDir()
	repo := "org/repo"
	writeGeneration(t, root, repo, 1, true)
	s := &Service{Root: root}
	// Being written: empty, just created.
	if err := os.WriteFile(filepath.Join(root, "manifests", "2.json"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := s.repositoryArtifacts(context.Background(), repo)
	if err != nil || len(got) != 1 || got[0].Target.RepositoryID != 1 {
		t.Fatalf("young partial manifest: %v %+v", err, got)
	}
	// Collected after the listing: simulated by a name that vanishes. The
	// listing and the read are separate steps, so remove between them is
	// exactly what a missing file looks like to the read.
	if err := os.Remove(filepath.Join(root, "manifests", "1.json")); err != nil {
		t.Fatal(err)
	}
	if got, err = s.repositoryArtifacts(context.Background(), repo); err != nil || len(got) != 0 {
		t.Fatalf("collected manifest: %v %+v", err, got)
	}
	// Old and invalid: corruption is still reported.
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(root, "manifests", "2.json"), old, old); err != nil {
		t.Fatal(err)
	}
	if _, err = s.repositoryArtifacts(context.Background(), repo); err == nil {
		t.Fatal("old invalid manifest accepted")
	}
}

// Builds write manifests in place and collection removes them while other
// repositories measure: measurements never fail on either.
func TestRepositoryArtifactsUnderConcurrentWritesAndRemovals(t *testing.T) {
	root := t.TempDir()
	repo := "org/repo"
	writeGeneration(t, root, repo, 1, true)
	s := &Service{Root: root}
	other, _ := json.Marshal(indexer.Artifact{Target: zoektclient.Target{Repo: "org/other", Commit: collectionSHA, RepositoryID: 2}, Shards: []string{"snapshot-2_0.zoekt"}})
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		p := filepath.Join(root, "manifests", "2.json")
		for {
			select {
			case <-stop:
				return
			default:
			}
			// As a build writes (create, then write) and collection removes.
			f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err == nil {
				f.Write(other[:len(other)/2])
				f.Write(other[len(other)/2:])
				f.Close()
			}
			os.Remove(p)
		}
	}()
	for i := 0; i < 3000; i++ {
		got, err := s.repositoryArtifacts(context.Background(), repo)
		if err != nil || len(got) != 1 {
			close(stop)
			<-done
			t.Fatalf("measurement %d failed: %v %+v", i, err, got)
		}
	}
	close(stop)
	<-done
}

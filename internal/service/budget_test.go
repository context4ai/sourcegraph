package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
)

// The production failure: replaced packs waiting for their retire delay made
// every eviction round look like growth, until the job failed with
// REPOSITORY_STORAGE_LIMIT. Data waiting for removal no longer counts.
func TestBudgetIgnoresDataWaitingForRemoval(t *testing.T) {
	root := t.TempDir()
	repo := "org/repo"
	base, _ := gitstore.RepositoryBase(root, repo)
	pack := filepath.Join(base, "bare.git", "objects", "pack")
	if err := os.MkdirAll(pack, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(pack, "pack-live.pack"), make([]byte, 8<<10), 0o644)
	os.WriteFile(filepath.Join(pack, "pack-old.pack"), make([]byte, 512<<10), 0o644)
	os.WriteFile(filepath.Join(base, "bare.git", "retired-packs"), []byte("pack-old 1700000000\n"), 0o600)
	os.MkdirAll(filepath.Join(base, "git-1", "bare.git"), 0o755)
	os.WriteFile(filepath.Join(base, "git-1", "bare.git", "big"), make([]byte, 512<<10), 0o644)
	v := control.Version{Commit: strings.Repeat("a", 40), Time: time.Now(), ObservedAt: time.Now().Add(-time.Hour)}
	db := &managementStore{repo: control.Repository{Name: repo, Enabled: true, MaxStorageBytes: 128 << 10, Versions: []control.Version{v}}}
	s := &Service{DB: db, Root: root}
	if err := s.ensureRepositoryBudget(context.Background(), repo, 0); err != nil {
		t.Fatalf("pending data refused the job: %v", err)
	}
	if len(db.repo.Versions) != 1 {
		t.Fatalf("pending data evicted versions: %+v", db.repo.Versions)
	}
}

// Over budget, indexes of the oldest unprotected versions go first, down to the
// low-water mark; the versions stay and record that their contents are local.
func TestBudgetDropsOldestIndexesFirst(t *testing.T) {
	root := t.TempDir()
	repo := "org/a"
	now := time.Now()
	version := func(c string, gen uint32, age time.Duration) control.Version {
		return control.Version{Commit: strings.Repeat(c, 40), Generation: gen, Files: 1, Shards: 1, Time: now, ObservedAt: now.Add(-age)}
	}
	head := version("d", 4, 0)
	r := control.Repository{Name: repo, Enabled: true, Heads: map[string]string{"main": head.Commit}, Policy: control.Policy{Branches: []string{"main"}, Days: 30},
		Versions: []control.Version{version("a", 1, 3*time.Hour), version("b", 2, 2*time.Hour), version("c", 3, time.Hour), head}}
	for id := uint32(1); id <= 4; id++ {
		manifest := writeGeneration(t, root, repo, id, true)
		_ = manifest
		os.WriteFile(filepath.Join(root, "index", "snapshot-"+string(rune('0'+id))+"_0.zoekt"), make([]byte, 40<<10), 0o600)
	}
	db := &managementStore{repo: r}
	s := &Service{DB: db, Root: root}
	used, _ := s.repositoryUsage(context.Background(), r)
	// Budget just under the current use: low water is 80% of it.
	db.repo.MaxStorageBytes = used - 1
	if err := s.ensureRepositoryBudget(context.Background(), repo, 0); err != nil {
		t.Fatal(err)
	}
	got := map[string]control.Version{}
	for _, v := range db.repo.Versions {
		got[v.Commit[:1]] = v
	}
	if len(got) != 4 || got["a"].Generation != 0 || !got["a"].ContentReady || got["d"].Generation != 4 || got["d"].ContentReady {
		t.Fatalf("versions: %+v", db.repo.Versions)
	}
	if after, _ := s.repositoryUsage(context.Background(), db.repo); after > (used-1)*budgetLowWater/100 {
		t.Fatalf("not down to low water: %d > %d", after, (used-1)*budgetLowWater/100)
	}
}

// The configured allocation bounds writes even when the file system reports a
// far larger size; the refusal is logged with its inputs.
func TestStorageAllocationGuardsWrites(t *testing.T) {
	dir := t.TempDir()
	if err := gitstore.CheckFreeAt(dir, 1<<20); err != nil {
		t.Fatalf("no allocation: %v", err)
	}
	gitstore.SetStorageCapacity(func() uint64 { return 1 << 20 })
	defer gitstore.SetStorageCapacity(nil)
	if err := gitstore.CheckFreeAt(dir, 1<<20); code(err) != "INSUFFICIENT_STORAGE" {
		t.Fatalf("allocation not applied: %v", err)
	}
}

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

// Disk usage separates what current snapshots use from what only waits for
// removal: replaced packs, retired Git directory generations and index
// generations no retained version references.
func TestRepositoryPartsSeparatePendingData(t *testing.T) {
	root := t.TempDir()
	s := &Service{Root: root}
	repo := "org/repo"
	base, _ := gitstore.RepositoryBase(root, repo)
	write := func(path string, size int) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(strings.Repeat("x", size)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pack := filepath.Join(base, "bare.git", "objects", "pack")
	write(filepath.Join(pack, "pack-live.pack"), 64<<10)
	write(filepath.Join(pack, "pack-old.pack"), 128<<10)
	if err := os.WriteFile(filepath.Join(base, "bare.git", "retired-packs"), []byte("pack-old 1700000000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(base, "groups", "g", "bare.git", "objects", "pack", "pack-g.pack"), 32<<10)
	// A retired directory generation; one file is a hard link of a live pack
	// (isolation shares finished objects), counted once as live.
	write(filepath.Join(base, "git-1", "bare.git", "objects", "pack", "pack-gen.pack"), 256<<10)
	if err := os.Link(filepath.Join(pack, "pack-live.pack"), filepath.Join(base, "git-1", "bare.git", "objects", "pack", "pack-live.pack")); err != nil {
		t.Fatal(err)
	}
	writeLinkManifest(t, root, repo, strings.Repeat("a", 40), 7)
	writeLinkManifest(t, root, repo, strings.Repeat("b", 40), 8)
	write(filepath.Join(root, "index", "snapshot-7_x.zoekt"), 512<<10)
	write(filepath.Join(root, "index", "snapshot-8_x.zoekt"), 1<<20)
	r := control.Repository{Name: repo, Versions: []control.Version{{Commit: strings.Repeat("a", 40), Generation: 7}}}
	parts, err := s.measureRepositoryParts(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	within := func(got int64, want int) bool { return got >= int64(want) && got < int64(want)+64<<10 }
	if !within(parts.git, (64+32)<<10) || !within(parts.gitPending, (128+256)<<10) || !within(parts.index, 512<<10) || !within(parts.indexPending, 1<<20) {
		t.Fatalf("parts: %+v", parts)
	}
	if parts.total() != parts.git+parts.gitPending+parts.index+parts.indexPending {
		t.Fatal("total")
	}
}

// The leader sums every repository's latest sample; samples of another
// storage directory count as unsampled.
func TestStorageSummarySumsSamples(t *testing.T) {
	db := &summaryStore{rows: []control.Repository{
		{ID: "1", Name: "a/a", DiskUsage: &control.DiskUsage{Bytes: 10, GitBytes: 4, GitPendingBytes: 1, IndexBytes: 4, IndexPendingBytes: 1}},
		{ID: "2", Name: "b/b", DiskUsage: &control.DiskUsage{Bytes: 5, GitBytes: 5}},
		{ID: "3", Name: "c/c"},
		{ID: "4", Name: "d/d", Deleted: true, DiskUsage: &control.DiskUsage{Bytes: 100}},
	}}
	s := &Service{Root: t.TempDir(), DB: db}
	s.UseStorageCapacity(func() (uint64, bool) { return 2 << 40, true })
	s.refreshStorageSummary(context.Background())
	sum := s.storageSummary.Load()
	if sum == nil || sum.RepositoryBytes != 15 || sum.GitBytes != 9 || sum.GitPendingBytes != 1 || sum.IndexBytes != 4 || sum.IndexPendingBytes != 1 || sum.Repositories != 3 || sum.Unsampled != 1 {
		t.Fatalf("summary: %+v", sum)
	}
	if sum.CapacityBytes != 2<<40 || sum.CapacitySource != "settings" || sum.VolumeTotalBytes == 0 {
		t.Fatalf("capacity: %+v", sum)
	}
	s.UseStorageCapacity(nil)
	if c, src := s.StorageCapacity(); c != 10000<<30 || src != "default" {
		t.Fatalf("default capacity: %d %s", c, src)
	}
}

type summaryStore struct {
	Store
	rows []control.Repository
}

func (db *summaryStore) List(_ context.Context, after string, limit int) ([]control.Repository, error) {
	out := []control.Repository{}
	for _, r := range db.rows {
		if r.ID > after && len(out) < limit {
			out = append(out, r)
		}
	}
	return out, nil
}

// Searches are also counted by how the revision was named, so the share of
// exact-SHA searches (and of those answered by scanning) is visible.
func TestSearchesCountedByRevisionKind(t *testing.T) {
	m := &Metrics{queue: make(chan observation, 8)}
	start := time.Now()
	m.ObserveSearch("org/a", "search", "branch", start, false, false)
	m.ObserveSearch("org/a", "search_unindexed", "sha", start, false, false)
	m.Observe("org/a", "read", start, false, false)
	for len(m.queue) > 0 {
		m.aggregate(<-m.queue)
	}
	var b *Bucket
	for _, v := range m.buckets {
		b = v
	}
	if b.ByRevision["search/branch"].Requests != 1 || b.ByRevision["search_unindexed/sha"].Requests != 1 || len(b.ByRevision) != 2 || b.ByOperation["read"].Requests != 1 {
		t.Fatalf("by revision: %+v", b.ByRevision)
	}
	stored := fromStored(toStored(*b))
	if stored.ByRevision["search/branch"].Requests != 1 {
		t.Fatalf("stored: %+v", stored.ByRevision)
	}
}

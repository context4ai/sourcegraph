package service

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
)

func tierVersion(c string, gen uint32, at time.Time) control.Version {
	return control.Version{Commit: strings.Repeat(c, 40), Generation: gen, Files: 1, Shards: 1, Time: at, ObservedAt: at}
}

// Every index built in the last 72 hours stays; older versions keep the
// newest index of each UTC 6-hour window. A version indexed recently on
// request counts as recent even if the commit itself is old.
func TestIndexTiers(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 30, 0, 0, time.UTC)
	window := time.Date(2026, 11, 20, 6, 0, 0, 0, time.UTC) // 06:00–12:00 UTC
	prepared := tierVersion("e", 5, window.Add(3*time.Hour))
	prepared.IndexedAt = now.Add(-time.Hour)
	versions := []control.Version{
		tierVersion("a", 1, now.Add(-71*time.Hour)),  // recent
		tierVersion("b", 2, window.Add(time.Hour)),   // older in the window
		tierVersion("c", 3, window.Add(5*time.Hour)), // newest in the window
		tierVersion("d", 4, window.Add(-time.Hour)),  // alone in the previous window
		prepared, // old commit, index built an hour ago
		tierVersion("f", 0, window.Add(5*time.Hour+1)), // no index: not a candidate
	}
	got := indexTiers(versions, now)
	for _, c := range []string{"a", "c", "d", "e"} {
		if !got[strings.Repeat(c, 40)] {
			t.Fatalf("%s not kept: %v", c, got)
		}
	}
	if got[strings.Repeat("b", 40)] || got[strings.Repeat("f", 40)] || len(got) != 4 {
		t.Fatalf("tiers: %v", got)
	}
}

// Trimming drops indexes outside the tiers but keeps the versions, records
// their contents as local, and never touches heads or pins.
func TestTrimIndexTiersKeepsVersionsAndProtected(t *testing.T) {
	window := time.Now().UTC().Add(-10 * 24 * time.Hour).Truncate(indexTierWindow)
	head := tierVersion("h", 1, window.Add(30*time.Minute))
	pinned := tierVersion("p", 2, window.Add(45*time.Minute))
	older := tierVersion("b", 3, window.Add(time.Hour))
	newest := tierVersion("c", 4, window.Add(2*time.Hour))
	repo := "org/tiers"
	db := &managementStore{repo: control.Repository{Name: repo, Enabled: true, Heads: map[string]string{"main": head.Commit},
		PinnedCommits: []string{pinned.Commit}, Policy: control.Policy{Branches: []string{"main"}, Days: 30},
		Versions: []control.Version{head, pinned, older, newest}}}
	s := &Service{DB: db, Root: t.TempDir()}
	if err := s.trimIndexTiers(context.Background(), repo); err != nil {
		t.Fatal(err)
	}
	got := map[string]control.Version{}
	for _, v := range db.repo.Versions {
		got[v.Commit[:1]] = v
	}
	if len(got) != 4 {
		t.Fatalf("versions removed: %+v", db.repo.Versions)
	}
	if got["b"].Generation != 0 || !got["b"].ContentReady {
		t.Fatalf("outside the tiers kept its index: %+v", got["b"])
	}
	for _, c := range []string{"h", "p", "c"} {
		if got[c].Generation == 0 || got[c].ContentReady {
			t.Fatalf("%s lost its index: %+v", c, got[c])
		}
	}
}

// Capacity eviction drops indexes outside the tiers before older tier indexes.
func TestDropIndexesPrefersOutsideTiers(t *testing.T) {
	root := t.TempDir()
	repo := "org/order"
	window := time.Now().UTC().Add(-10 * 24 * time.Hour).Truncate(indexTierWindow)
	head := tierVersion("h", 4, time.Now().UTC())
	oldest := tierVersion("a", 1, window.Add(-5*time.Hour)) // tier: alone in its window
	outside := tierVersion("b", 2, window.Add(time.Hour))   // outside: c is newer in the window
	tier := tierVersion("c", 3, window.Add(2*time.Hour))
	for id := uint32(1); id <= 4; id++ {
		writeGeneration(t, root, repo, id, true)
	}
	db := &managementStore{repo: control.Repository{Name: repo, Enabled: true, Heads: map[string]string{"main": head.Commit},
		Policy: control.Policy{Branches: []string{"main"}, Days: 30}, Versions: []control.Version{oldest, outside, tier, head}}}
	s := &Service{DB: db, Root: root}
	if _, dropped, err := s.dropIndexes(context.Background(), repo, 1); err != nil || dropped != 1 {
		t.Fatalf("dropped %d: %v", dropped, err)
	}
	for _, v := range db.repo.Versions {
		if (v.Generation == 0) != (v.Commit == outside.Commit) {
			t.Fatalf("wrong index dropped: %+v", db.repo.Versions)
		}
	}
}

// A version leaving by retention releases its index like any drop: its
// manifest is touched, so collection waits a full grace from now.
func TestRetentionTouchesReleasedManifests(t *testing.T) {
	root := t.TempDir()
	repo := "org/retained"
	now := time.Now().UTC()
	manifest := writeGeneration(t, root, repo, 7, true)
	old := now.Add(-48 * time.Hour)
	if err := os.Chtimes(manifest, old, old); err != nil {
		t.Fatal(err)
	}
	head := tierVersion("h", 0, now)
	gone := tierVersion("g", 7, now.Add(-40*24*time.Hour)) // past 30 days
	db := &managementStore{repo: control.Repository{Name: repo, Enabled: true, Heads: map[string]string{"main": head.Commit},
		Policy: control.Policy{Branches: []string{"main"}, Days: 30}, Versions: []control.Version{head, gone}}}
	git, err := gitstore.New(root)
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{DB: db, Root: root, Git: git}
	s.applyRetention(context.Background(), repo)
	if len(db.repo.Versions) != 1 {
		t.Fatalf("retention: %+v", db.repo.Versions)
	}
	info, err := os.Stat(manifest)
	if err != nil || time.Since(info.ModTime()) > time.Minute {
		t.Fatalf("manifest not touched: %v %v", info.ModTime(), err)
	}
}

// Changing a monorepo's path groups releases its indexes like any drop: the
// manifests are touched before the change is saved.
func TestPathGroupChangeTouchesReleasedManifests(t *testing.T) {
	root := t.TempDir()
	repo := "org/groups"
	manifest := writeGeneration(t, root, repo, 9, true)
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(manifest, old, old); err != nil {
		t.Fatal(err)
	}
	policy := control.Policy{Branches: []string{"main"}, Days: 30}
	db := &managementStore{repo: control.Repository{Name: repo, Enabled: true, Revision: 1, Policy: policy, IndexMode: control.IndexModeMonorepo,
		PathGroups: []control.PathGroup{{Name: "a", Paths: []string{"a"}}},
		Scopes:     map[string]control.ScopeState{"a": {Versions: []control.Version{{Commit: strings.Repeat("c", 40), Generation: 9}}}}}}
	s := &Service{DB: db, Root: root, AccessCheck: reachable}
	groups := []control.PathGroup{{Name: "b", Paths: []string{"b"}}}
	u := Update{Policy: policy, Enabled: true, PathGroups: &groups}
	u.Preview = preview(db.repo, u)
	if _, err := s.Update(context.Background(), repo, u, 1); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(manifest)
	if err != nil || time.Since(info.ModTime()) > time.Minute || db.repo.Scopes != nil {
		t.Fatalf("manifest %v %v, scopes %v", info.ModTime(), err, db.repo.Scopes)
	}
}

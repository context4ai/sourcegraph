package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/indexer"
	"github.com/context4ai/sourcegraph/internal/zoektclient"
)

// fakeEngine serves the index IDs in loaded and answers every search with one
// match in whichever loaded index was asked.
func fakeEngine(t *testing.T, loaded map[int]string) *zoektclient.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/list" {
			// Like Zoekt, list only the index named by the query.
			var q struct{ Q string }
			_ = json.NewDecoder(r.Body).Decode(&q)
			repos := []any{}
			for id, sha := range loaded {
				name := "snapshot/" + strconv.Itoa(id)
				if q.Q != "" && q.Q != "repo:^"+name+"$" {
					continue
				}
				repos = append(repos, map[string]any{"Repository": map[string]any{"ID": id, "Name": name, "Branches": []any{map[string]any{"Name": "snapshot", "Version": sha}}}, "Stats": map[string]any{"Shards": 1, "Documents": 1}})
			}
			json.NewEncoder(w).Encode(map[string]any{"List": map[string]any{"Repos": repos}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"Result": map[string]any{"Files": []any{}, "MatchCount": 0, "FileCount": 0}})
	}))
	t.Cleanup(server.Close)
	engine, err := zoektclient.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	return engine
}

// mainHistory builds a repository the way sync and publish leave it: main was
// at old (indexed), a sync moved it to next, and (when published) next was
// indexed with link manifests (LinkFormat 1) as every new index is.
func mainHistory(t *testing.T, root string, published bool, now time.Time) control.Repository {
	t.Helper()
	old, next := strings.Repeat("a", 40), strings.Repeat("b", 40)
	r := control.Repository{Name: "org/repo", Enabled: true, Policy: control.Policy{Branches: []string{"main"}, Count: 10},
		Heads: map[string]string{"main": old}, Versions: []control.Version{{Commit: old, Generation: 7, Shards: 1, Files: 1}}}
	noteReadyHeads(&r)
	r.Heads["main"] = next
	r.Versions = append([]control.Version{{Commit: next, Shards: 1, Files: 1}}, r.Versions...)
	noteReadyHeads(&r)
	if published {
		r.Versions[0].Generation, r.Versions[0].LinkFormat = 8, 1
		r.NoteReadyHeads(now, map[string]bool{"main": true})
	}
	return r
}

func TestSearchFallsBackToReadyHead(t *testing.T) {
	old, next := strings.Repeat("a", 40), strings.Repeat("b", 40)
	root := t.TempDir()
	search := func(r control.Repository, loaded map[int]string, revision string) (map[string]any, error) {
		g, err := gitstore.New(root)
		if err != nil {
			t.Fatal(err)
		}
		s := &Service{Root: root, Git: g, Engine: fakeEngine(t, loaded), DB: searchBudgetStore{repo: r}}
		value, err := s.Search(context.Background(), "org/repo", contract.SearchRequest{Revision: revision, Pattern: "x"})
		if err != nil {
			return nil, err
		}
		return value.(map[string]any)["Meta"].(map[string]any), nil
	}
	served := func(meta map[string]any) *contract.ServedHead {
		h, _ := meta["ServedHead"].(*contract.ServedHead)
		return h
	}
	now := time.Now().UTC()

	// next is still being indexed: main answers from old.
	meta, err := search(mainHistory(t, root, false, now), map[int]string{7: old}, "main")
	if err != nil || meta["Commit"] != old || served(meta) == nil || served(meta).Latest != next {
		t.Fatalf("indexing: %v %v", meta, err)
	}
	// next was published by another instance: its manifest is not visible
	// here yet and its index is not loaded. main answers from old (kept for
	// the grace period), both for "main" and the default branch.
	published := mainHistory(t, root, true, now)
	if h := published.ReadyHeads["main"]; h.Commit != next || h.Previous != old {
		t.Fatalf("ready heads after publish: %+v", h)
	}
	for _, rev := range []string{"main", ""} {
		meta, err = search(published, map[int]string{7: old}, rev)
		if err != nil || meta["Commit"] != old || served(meta) == nil {
			t.Fatalf("%q not loaded here: %v %v", rev, meta, err)
		}
	}
	// An exact commit is never substituted; without its files here it
	// cannot be searched at all.
	// The alternative offered is the one this instance has loaded (old), not
	// next, which is indexed elsewhere but not loaded here.
	if _, err = search(published, map[int]string{7: old}, next); code(err) != "REVISION_NOT_SEARCHABLE" || !strings.Contains(err.Error(), "main = "+old) {
		t.Fatalf("exact SHA: %v", err)
	}
	// After the grace period only next is offered.
	expired := mainHistory(t, root, true, now.Add(-2*control.ReadyGrace))
	if _, err = search(expired, map[int]string{7: old}, "main"); code(err) != "REVISION_NOT_SEARCHABLE" || strings.Contains(err.Error(), "main = ") {
		t.Fatalf("after grace: %v", err)
	}
	// next loaded here (manifest visible): the newest head answers, no note.
	writeLinkManifest(t, root, "org/repo", next, 8)
	meta, err = search(published, map[int]string{7: old, 8: next}, "main")
	if err != nil || meta["Commit"] != next || served(meta) != nil {
		t.Fatalf("loaded: %v %v", meta, err)
	}
}

func TestResolveReportsNewestHeadAndReadyHead(t *testing.T) {
	r := mainHistory(t, t.TempDir(), false, time.Now().UTC())
	s, err := New(&collectionStore{repos: map[string]control.Repository{r.Name: r}}, t.TempDir(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	out, err := s.Resolve(context.Background(), "org/repo", "")
	if err != nil || out.Commit != r.Heads["main"] || out.Indexed || out.ReadyHead != r.ReadyHeads["main"].Commit || out.Ref != "refs/heads/main" {
		t.Fatalf("resolve: %+v %v", out, err)
	}
}

// Retention keeps ready heads (the previous one only during the grace);
// capacity eviction does not protect them, so they never block a budget.
func TestReadyHeadsInRetentionNotEviction(t *testing.T) {
	now := time.Now().UTC()
	r := mainHistory(t, t.TempDir(), true, now)
	r.Policy.Count = 1
	old := r.ReadyHeads["main"].Previous
	// Count 1 keeps the head plus the newest ordinary version (mid); old is
	// kept only as the previous ready head.
	mid := strings.Repeat("c", 40)
	versions := []control.Version{{Commit: r.Heads["main"], ObservedAt: now}, {Commit: mid, ObservedAt: now.Add(-time.Minute)}, {Commit: old, ObservedAt: now.Add(-time.Hour), Generation: 7}}
	kept := func(at time.Time) bool {
		for _, v := range retainedSnapshots(r, versions, r.Heads, at, 7) {
			if v.Commit == old {
				return true
			}
		}
		return false
	}
	if !kept(now) {
		t.Fatal("previous ready head dropped during grace")
	}
	if kept(now.Add(control.ReadyGrace + time.Minute)) {
		t.Fatal("previous ready head kept after grace")
	}
	if protectedCommits(r)[old] {
		t.Fatal("eviction must be able to release ready heads")
	}
}

// writeLinkManifest publishes the manifest of a full-repository index, as a
// finished build leaves it on the shared index store.
func writeLinkManifest(t *testing.T, root, repo, sha string, id uint32) {
	t.Helper()
	a := indexer.Artifact{Links: &gitstore.LinkSnapshot{Format: 1}, Target: zoektclient.Target{Repo: repo, Commit: sha, RepositoryID: id}, Shards: []string{"snapshot-" + strconv.Itoa(int(id)) + "_x.zoekt"}, Documents: 1}
	b, _ := json.Marshal(a)
	if err := os.MkdirAll(filepath.Join(root, "manifests"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "manifests", strconv.Itoa(int(id))+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Monorepo: a query for groups whose new head is indexed answers from the new
// head; only a query that needs a group still indexing falls back.
func TestMonorepoFallbackFollowsSelectedGroups(t *testing.T) {
	old, next := strings.Repeat("a", 40), strings.Repeat("b", 40)
	now := time.Now().UTC()
	r := control.Repository{Name: "org/repo", Enabled: true, IndexMode: control.IndexModeMonorepo, Policy: control.Policy{Branches: []string{"main"}, Count: 10},
		PathGroups: []control.PathGroup{{Name: "a", Paths: []string{"a"}}, {Name: "b", Paths: []string{"b"}}},
		Scopes: map[string]control.ScopeState{
			"a": {Heads: map[string]string{"main": old}, ObservedAt: now, Versions: []control.Version{{Commit: old, Generation: 7, Shards: 1, Files: 1}}},
			"b": {Heads: map[string]string{"main": old}, ObservedAt: now, Versions: []control.Version{{Commit: old, Generation: 8, Shards: 1, Files: 1}}},
		}}
	noteReadyHeads(&r)
	// Both groups synced to next; only a has indexed it so far.
	for name, gen := range map[string]uint32{"a": 11, "b": 0} {
		scope := r.Scopes[name]
		scope.Heads = map[string]string{"main": next}
		scope.Versions = append([]control.Version{{Commit: next, Generation: gen, Shards: 1, Files: 1}}, scope.Versions...)
		r.Scopes[name] = scope
	}
	noteReadyHeads(&r)
	if r.ReadyHeads["main"].Commit != old {
		t.Fatalf("ready head: %+v", r.ReadyHeads)
	}
	s := &Service{Root: t.TempDir(), Engine: fakeEngine(t, map[int]string{7: old, 8: old, 11: next}), DB: searchBudgetStore{repo: r}}
	search := func(paths []string) (map[string]any, error) {
		value, err := s.Search(context.Background(), "org/repo", contract.SearchRequest{Revision: "main", Pattern: "x", Paths: paths})
		if err != nil {
			return nil, err
		}
		return value.(map[string]any)["Meta"].(map[string]any), nil
	}
	if meta, err := search([]string{"a"}); err != nil || meta["Commit"] != next || meta["ServedHead"] != nil {
		t.Fatalf("group a: %v %v", meta, err)
	}
	if meta, err := search(nil); err != nil || meta["Commit"] != old || meta["ServedHead"] == nil {
		t.Fatalf("whole repository: %v %v", meta, err)
	}
}

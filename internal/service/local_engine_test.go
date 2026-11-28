package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/indexer"
	"github.com/context4ai/sourcegraph/internal/zoektclient"
)

// The in-process engine opens a generation by its manifest and answers like
// zoekt-webserver; retiring it waits for in-flight searches.
func TestLocalEngineSearchesGenerationByManifest(t *testing.T) {
	s, db, _, sha := readManyFixture(t, map[string]string{"src/a.go": "package a\nfunc Needle() {}\n", "src/b.go": "package b\n"})
	a, err := (indexer.Builder{Root: s.Root}).Build(context.Background(), zoektclient.Target{Repo: "org/repo", Commit: sha, RepositoryID: 11}, indexer.Options{})
	if err != nil {
		t.Fatal(err)
	}
	db.repo.Versions = []control.Version{{Commit: sha, Generation: 11, Files: a.Documents, Shards: len(a.Shards)}}
	s.Engine = zoektclient.NewLocal(s.Root)
	defer s.Engine.Close()
	ok, err := s.Engine.Loaded(context.Background(), zoektclient.Target{Repo: "org/repo", Commit: sha, RepositoryID: 11}, len(a.Shards), a.Documents)
	if err != nil || !ok {
		t.Fatalf("loaded %v %v", ok, err)
	}
	value, err := s.Search(context.Background(), "org/repo", contract.SearchRequest{Revision: sha, Pattern: "Needle"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(value)
	if !strings.Contains(string(raw), "src/a.go") || strings.Contains(string(raw), "src/b.go") {
		t.Fatalf("unexpected result %s", raw)
	}
	if st := s.Engine.Local().Stats(); st.Versions != 1 || st.InUse != 0 {
		t.Fatalf("stats %+v", st)
	}
	s.Engine.Local().Retire(11)
	if st := s.Engine.Local().Stats(); st.Versions != 0 {
		t.Fatalf("retired generation still open: %+v", st)
	}
}

package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/zoektclient"
)

// A search the engine stopped at its deadline answers Partial with the reason
// and a hint, and never reports fewer files than it returns (the report's
// "ReturnedFiles 4; FileCount 0").
func TestSearchExplainsDeadlinePartial(t *testing.T) {
	sha := strings.Repeat("a", 40)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/list" {
			json.NewEncoder(w).Encode(map[string]any{"List": map[string]any{"Repos": []any{map[string]any{"Repository": map[string]any{"ID": 7, "Name": "snapshot/7", "Branches": []any{map[string]any{"Name": "snapshot", "Version": sha}}}, "Stats": map[string]any{"Shards": 1, "Documents": 1}}}}})
			return
		}
		var files []any
		for _, name := range []string{"a.md", "b.md", "c.md", "d.md"} {
			files = append(files, map[string]any{"Repository": "snapshot/7", "RepositoryID": 7, "Version": sha, "FileName": name, "LineMatches": []any{map[string]any{"LineNumber": 1, "Line": "bXVzdCBlYXQ="}}})
		}
		json.NewEncoder(w).Encode(map[string]any{"Result": map[string]any{"Files": files, "FileCount": 0, "MatchCount": 0, "FilesSkipped": 7542, "FilesSkippedDueToCancellation": 7542}})
	}))
	defer server.Close()
	engine, err := zoektclient.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	s := &Service{Engine: engine, DB: searchBudgetStore{repo: control.Repository{Name: "org/repo", Enabled: true, Versions: []control.Version{{Commit: sha, Generation: 7, Shards: 1, Files: 1}}}}}
	value, err := s.Search(context.Background(), "org/repo", contract.SearchRequest{Revision: sha, Pattern: "must.?eat", IgnoreCase: true})
	if err != nil {
		t.Fatal(err)
	}
	out := value.(map[string]any)
	meta, result := out["Meta"].(map[string]any), out["Result"].(map[string]any)
	reasons, _ := meta["PartialReasons"].([]string)
	hint, _ := meta["Hint"].(string)
	if meta["Status"] != "partial" || meta["Partial"] != true || len(reasons) != 1 || reasons[0] != PartialDeadline || !strings.Contains(hint, "7542 candidate files unchecked") {
		t.Fatalf("meta %v", meta)
	}
	if result["FileCount"] != 4.0 || len(result["Files"].([]any)) != 4 {
		t.Fatalf("FileCount %v for %d files", result["FileCount"], len(result["Files"].([]any)))
	}
}

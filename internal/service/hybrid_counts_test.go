package service

import (
	"strings"
	"testing"

	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/unindexed"
	"github.com/context4ai/sourcegraph/internal/zoektclient"
)

// The review's "ReturnedFiles: 4; FileCount: 0; MatchCount: 0": a hybrid
// answer whose base files went through symlink merging (Via) had its counts
// written as Go ints, which the hybrid merge read as 0.
func TestHybridMergeKeepsLinkMergedCounts(t *testing.T) {
	target := zoektclient.Target{Repo: "org/repo", Commit: "1111111111111111111111111111111111111111", RepositoryID: 1}
	links := &gitstore.LinkSnapshot{Format: 1, Followed: true, Links: map[string]gitstore.LinkInfo{".claude/skills/a.md": {Target: ".agents/skills/a.md", TargetKind: "file", BlobOID: "oid"}}}
	scopes := []selectedScope{{version: control.Version{Links: links}}}
	line := map[string]any{"LineNumber": float64(1), "LineFragments": []any{map[string]any{"LineOffset": float64(0), "MatchLength": float64(3)}}}
	files := []any{}
	for _, p := range []string{".claude/skills/a.md", ".agents/skills/a.md", "knowledge/b.md", "knowledge/c.md", "knowledge/d.md"} {
		files = append(files, map[string]any{"FileName": p, "Repository": target.EngineName(), "LineMatches": []any{line}})
	}
	native := map[string]any{"Files": files, "FileCount": float64(5), "MatchCount": float64(5)}
	if err := canonicalSearchFiles(native, []zoektclient.Target{target}, scopes); err != nil {
		t.Fatal(err)
	}
	base := map[string]any{"Result": native, "Meta": map[string]any{"Status": "ok", "Partial": false, "Truncated": false}}
	plan := &hybridPlan{target: control.Version{Commit: target.Commit}}
	out, err := mergeHybrid(base, unindexed.Result{Stats: unindexed.Stats{StopReason: "complete"}}, plan, false)
	if err != nil {
		t.Fatal(err)
	}
	result := out.(map[string]any)["Result"].(map[string]any)
	if n := len(result["Files"].([]any)); n != 4 || number(result["FileCount"]) != 4 || number(result["MatchCount"]) != 4 {
		t.Fatalf("%d files, FileCount %v, MatchCount %v", n, result["FileCount"], result["MatchCount"])
	}
}

func TestNumberReadsIntAndFloat(t *testing.T) {
	for _, v := range []any{4, int64(4), 4.0} {
		if number(v) != 4 {
			t.Fatalf("%T", v)
		}
	}
	if number(nil) != 0 || number("4") != 0 {
		t.Fatal("non-numbers must read 0")
	}
}

// A hybrid answer whose scan of the changed files stopped early, or whose
// merged matches reach the budget, says why (the base index answer was complete).
func TestHybridPartialReasons(t *testing.T) {
	plan := &hybridPlan{target: control.Version{Commit: "1111111111111111111111111111111111111111"}}
	for _, c := range []struct {
		stop    string
		matches float64
		want    []string
	}{
		{"deadline", 1, []string{PartialScanStopped}},
		{"complete", 10000, []string{PartialMatchLimit}},
		{"complete", 1, nil},
	} {
		base := map[string]any{"Result": map[string]any{"Files": []any{}, "FileCount": 0.0, "MatchCount": c.matches}, "Meta": map[string]any{"Status": "ok", "Partial": false}}
		out, err := mergeHybrid(base, unindexed.Result{Stats: unindexed.Stats{StopReason: c.stop}}, plan, false)
		if err != nil {
			t.Fatal(err)
		}
		meta := out.(map[string]any)["Meta"].(map[string]any)
		reasons, _ := meta["PartialReasons"].([]string)
		hint, _ := meta["Hint"].(string)
		if len(reasons) != len(c.want) || (len(c.want) > 0 && (reasons[0] != c.want[0] || meta["Partial"] != true || hint == "")) || (len(c.want) == 0 && meta["Partial"] != false) {
			t.Fatalf("%s/%v: %v", c.stop, c.matches, meta)
		}
		if c.stop == "deadline" && !strings.Contains(hint, "scan stopped early (deadline)") {
			t.Fatal(hint)
		}
	}
}

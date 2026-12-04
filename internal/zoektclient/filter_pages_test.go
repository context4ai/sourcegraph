package zoektclient

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sourcegraph/zoekt"
)

// One engine search gets 2 s (within the 5 s request deadline), not 1 s: a
// regex over a monorepo stopped after a fraction of its candidates before.
func TestEngineWallTimeIsTwoSeconds(t *testing.T) {
	target := Target{Repo: "org/repo", Commit: strings.Repeat("a", 40), RepositoryID: 7}
	c, _ := New("http://127.0.0.1:6070")
	var wall int64
	c.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body struct{ Opts struct{ MaxWallTime int64 } }
		json.NewDecoder(req.Body).Decode(&body)
		wall = body.Opts.MaxWallTime
		data, _ := json.Marshal(map[string]any{"Result": zoekt.SearchResult{Files: []zoekt.FileMatch{}}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
	})
	if _, err := c.Search(context.Background(), target, "needle"); err != nil {
		t.Fatal(err)
	}
	if time.Duration(wall) != EngineWallTime || EngineWallTime != 2*time.Second {
		t.Fatalf("engine wall time %v", time.Duration(wall))
	}
	// A caller with less time left gets what remains, not more.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if w := wallTime(ctx); w > time.Second || w < 500*time.Millisecond {
		t.Fatalf("wall time beyond the caller's deadline: %v", w)
	}
}

// engine fakes Zoekt for a broadened \bft\b query: each call answers the next
// page of candidates not excluded by the query's -f: term.
func pagedEngine(t *testing.T, target Target, candidates []string, lineFor func(string) string, pageSize int, cancelledFirst int, calls *[]string) *Client {
	c, _ := New("http://127.0.0.1:6070")
	c.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body struct{ Q string }
		json.NewDecoder(req.Body).Decode(&body)
		*calls = append(*calls, body.Q)
		files := []zoekt.FileMatch{}
		remaining := 0
		for _, name := range candidates {
			if strings.Contains(strings.ReplaceAll(body.Q, `\`, ""), name) { // excluded by an earlier page (-f:^(?:a\.ts|...)$)
				continue
			}
			remaining++
			if len(files) < pageSize {
				files = append(files, zoekt.FileMatch{Repository: target.EngineName(), RepositoryID: 7, Version: target.Commit, FileName: name, LineMatches: []zoekt.LineMatch{{Line: []byte(lineFor(name) + "\n"), LineNumber: 1}}})
			}
		}
		stats := zoekt.Stats{FileCount: remaining, MatchCount: remaining}
		if len(*calls) == 1 {
			stats.FilesSkippedDueToCancellation = cancelledFirst
			stats.FilesSkipped = cancelledFirst
		}
		data, _ := json.Marshal(map[string]any{"Result": zoekt.SearchResult{Files: files, Stats: stats}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
	})
	return c
}

// The reported bug: \bfeet\b|\bft\b|\bmiles?\b matched "left"/"shift" first,
// the boundary check dropped that whole page and the answer was 0 files with
// FileCount 149, although real matches existed in later candidates.
func TestBoundaryFilterChecksFurtherCandidates(t *testing.T) {
	target := Target{Repo: "org/repo", Commit: strings.Repeat("a", 40), RepositoryID: 7}
	var candidates []string
	for i := 0; i < 130; i++ {
		candidates = append(candidates, fmt.Sprintf("noise/%03d.ts", i))
	}
	candidates = append(candidates, "geo/distance.ts")
	line := func(name string) string {
		if name == "geo/distance.ts" {
			return "const unit = 'ft' // 3 miles"
		}
		return "shiftLeft()"
	}
	var calls []string
	c := pagedEngine(t, target, candidates, line, 100, 0, &calls)
	p := Pattern{Text: `\bfeet\b|\bft\b|\bmiles?\b`, IgnoreCase: true}
	q, err := PatternQuery(p)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := c.SearchManyWithOptions(context.Background(), []Target{target}, q, DisplayOptions{Pattern: &p})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		zoekt.SearchResult
		CandidatesChecked int
		FilterPages       int
		MoreCandidates    bool
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Files) != 1 || got.Files[0].FileName != "geo/distance.ts" || got.FileCount != 1 || got.MatchCount != 1 {
		t.Fatalf("real match lost: %s", raw)
	}
	if got.MoreCandidates || got.CandidatesChecked != 131 || got.FilterPages != 2 || len(calls) != 2 {
		t.Fatalf("paging %d calls, %s", len(calls), raw)
	}
	if !strings.Contains(calls[1], "noise/000") || strings.Contains(calls[0], "-f:") {
		t.Fatalf("second page did not exclude the checked candidates: %q", calls[1])
	}
}

// Paging stops at its limits and then says candidates remain unchecked,
// instead of presenting an empty page as the whole answer.
func TestBoundaryFilterReportsUncheckedCandidates(t *testing.T) {
	target := Target{Repo: "org/repo", Commit: strings.Repeat("a", 40), RepositoryID: 7}
	var candidates []string
	for i := 0; i < 600; i++ {
		candidates = append(candidates, fmt.Sprintf("noise/%03d.ts", i))
	}
	var calls []string
	c := pagedEngine(t, target, candidates, func(string) string { return "shiftLeft()" }, 100, 0, &calls)
	p := Pattern{Text: `\bft\b`}
	q, _ := PatternQuery(p)
	raw, err := c.SearchManyWithOptions(context.Background(), []Target{target}, q, DisplayOptions{Pattern: &p})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		zoekt.SearchResult
		CandidatesChecked int
		MoreCandidates    bool
	}
	json.Unmarshal(raw, &got)
	// A remote engine takes at most MaxRemoteExcludePaths exclusions: 100, then 200 checked, then stop.
	if len(got.Files) != 0 || !got.MoreCandidates || got.CandidatesChecked != 300 || len(calls) != 3 || got.FileCount != 0 {
		t.Fatalf("%d calls, %s", len(calls), raw)
	}
}

// A cancelled first page (deadline) also continues, and a complete later page
// clears the cancellation it carried.
func TestBoundaryFilterContinuesAfterCancelledPage(t *testing.T) {
	target := Target{Repo: "org/repo", Commit: strings.Repeat("a", 40), RepositoryID: 7}
	candidates := []string{"a.ts", "b.ts"}
	var calls []string
	c := pagedEngine(t, target, candidates, func(n string) string {
		if n == "b.ts" {
			return "x ft y"
		}
		return "left"
	}, 1, 9000, &calls)
	p := Pattern{Text: `\bft\b`}
	q, _ := PatternQuery(p)
	raw, err := c.SearchManyWithOptions(context.Background(), []Target{target}, q, DisplayOptions{Pattern: &p})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		zoekt.SearchResult
		MoreCandidates bool
	}
	json.Unmarshal(raw, &got)
	if len(got.Files) != 1 || got.Files[0].FileName != "b.ts" || got.MoreCandidates || got.Stats.FilesSkippedDueToCancellation != 0 {
		t.Fatalf("%s", raw)
	}
}

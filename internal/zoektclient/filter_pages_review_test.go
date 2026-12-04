package zoektclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/sourcegraph/zoekt"
)

type pageFile struct {
	name  string
	lines []string
}

// scriptedEngine answers each call with the next scripted page; files a
// query excludes (-f:) are dropped from it, like the engine would.
func scriptedEngine(target Target, pages []func() ([]pageFile, zoekt.Stats), calls *[]string) *Client {
	c, _ := New("http://127.0.0.1:6070")
	c.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body struct{ Q string }
		json.NewDecoder(req.Body).Decode(&body)
		*calls = append(*calls, body.Q)
		i := len(*calls) - 1
		if i >= len(pages) {
			i = len(pages) - 1
		}
		files, stats := pages[i]()
		q := strings.ReplaceAll(body.Q, `\`, "")
		out := []zoekt.FileMatch{}
		for _, f := range files {
			if strings.Contains(q, "-f:") && strings.Contains(q, f.name) {
				continue
			}
			fm := zoekt.FileMatch{Repository: target.EngineName(), RepositoryID: 7, Version: target.Commit, FileName: f.name}
			for n, l := range f.lines {
				fm.LineMatches = append(fm.LineMatches, zoekt.LineMatch{Line: []byte(l + "\n"), LineNumber: n + 1})
			}
			out = append(out, fm)
		}
		data, _ := json.Marshal(map[string]any{"Result": zoekt.SearchResult{Files: out, Stats: stats}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
	})
	return c
}

type filtered struct {
	zoekt.SearchResult
	CandidatesChecked int
	FilterPages       int
	MoreCandidates    bool
	ResponseTruncated bool
}

func runFiltered(t *testing.T, c *Client, target Target, p Pattern, filesOnly bool) (filtered, json.RawMessage) {
	t.Helper()
	q, err := PatternQuery(p)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := c.SearchManyWithOptions(context.Background(), []Target{target}, q, DisplayOptions{Pattern: &p, FilesOnly: filesOnly})
	if err != nil {
		t.Fatal(err)
	}
	var got filtered
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	return got, raw
}

func files(prefix string, n int, line string) []pageFile {
	out := []pageFile{}
	for i := 0; i < n; i++ {
		out = append(out, pageFile{fmt.Sprintf("%s/%03d.ts", prefix, i), []string{line}})
	}
	return out
}

var testTarget = Target{Repo: "org/repo", Commit: strings.Repeat("a", 40), RepositoryID: 7}

// All candidates checked, more verified files than shown: truncated, not
// partial; FileCount and MatchCount count every verified file and line.
func TestFilterCompleteButTruncatedIsNotPartial(t *testing.T) {
	page1 := append(files("hit", 99, "x ft y"), pageFile{"miss/0.ts", []string{"left"}})
	page2 := files("more", 20, "x ft y")
	var calls []string
	c := scriptedEngine(testTarget, []func() ([]pageFile, zoekt.Stats){
		func() ([]pageFile, zoekt.Stats) { return page1, zoekt.Stats{FileCount: 120, MatchCount: 120} },
		func() ([]pageFile, zoekt.Stats) { return page2, zoekt.Stats{FileCount: 20, MatchCount: 20} },
	}, &calls)
	got, raw := runFiltered(t, c, testTarget, Pattern{Text: `\bft\b`}, false)
	if len(got.Files) != 100 || got.FileCount != 119 || got.MatchCount != 119 || got.MoreCandidates || len(calls) != 2 {
		t.Fatalf("%d calls: files %d FileCount %d MatchCount %d more %v\n%.300s", len(calls), len(got.Files), got.FileCount, got.MatchCount, got.MoreCandidates, raw)
	}
}

// Shown lines stay within the line budget across pages (the engine's own
// budget applies per page only); counts still cover every verified line.
func TestFilterPagesKeepTheLineBudget(t *testing.T) {
	fifty := []string{}
	for i := 0; i < 50; i++ {
		fifty = append(fifty, "x ft y")
	}
	page2 := []pageFile{}
	for i := 0; i < 30; i++ {
		page2 = append(page2, pageFile{fmt.Sprintf("hit/%02d.ts", i), fifty})
	}
	var calls []string
	c := scriptedEngine(testTarget, []func() ([]pageFile, zoekt.Stats){
		func() ([]pageFile, zoekt.Stats) {
			return []pageFile{{"a.ts", []string{"left"}}}, zoekt.Stats{FileCount: 31, MatchCount: 1501}
		},
		func() ([]pageFile, zoekt.Stats) { return page2, zoekt.Stats{FileCount: 30, MatchCount: 1500} },
	}, &calls)
	got, raw := runFiltered(t, c, testTarget, Pattern{Text: `\bft\b`}, false)
	lines := 0
	for _, f := range got.Files {
		lines += len(f.LineMatches)
	}
	if lines > 1000 || lines == 0 || got.MatchCount != 1500 || got.FileCount != 30 || len(raw) > MaxResponseBytes {
		t.Fatalf("shown %d lines in %d files, MatchCount %d FileCount %d", lines, len(got.Files), got.MatchCount, got.FileCount)
	}
}

// A later page whose verified answer is too large ends paging; the files
// already found are kept instead of failing the search.
func TestFilterOversizedLaterPageKeepsEarlierResults(t *testing.T) {
	long := strings.Repeat("ft ", 1300)
	big := []pageFile{}
	for i := 0; i < 40; i++ {
		big = append(big, pageFile{fmt.Sprintf("big/%02d.ts", i), []string{long}})
	}
	page1 := append(files("miss", 10, "left"), pageFile{"hit.ts", []string{"x ft y"}})
	var calls []string
	c := scriptedEngine(testTarget, []func() ([]pageFile, zoekt.Stats){
		func() ([]pageFile, zoekt.Stats) { return page1, zoekt.Stats{FileCount: 51, MatchCount: 51} },
		func() ([]pageFile, zoekt.Stats) { return big, zoekt.Stats{FileCount: 40, MatchCount: 40} },
	}, &calls)
	got, raw := runFiltered(t, c, testTarget, Pattern{Text: `\bft\b`}, false)
	if len(got.Files) != 1 || got.Files[0].FileName != "hit.ts" || !got.MoreCandidates {
		t.Fatalf("%d calls: %.400s", len(calls), raw)
	}
}

// Engine counters of later pages are merged: a crash on page 2 is reported,
// and the last page's skipped counts describe what remains.
func TestFilterMergesLaterPageCounters(t *testing.T) {
	var calls []string
	c := scriptedEngine(testTarget, []func() ([]pageFile, zoekt.Stats){
		func() ([]pageFile, zoekt.Stats) {
			return files("miss", 3, "left"), zoekt.Stats{FileCount: 6, MatchCount: 6}
		},
		func() ([]pageFile, zoekt.Stats) {
			return files("hit", 3, "x ft y"), zoekt.Stats{FileCount: 3, MatchCount: 3, Crashes: 1}
		},
	}, &calls)
	got, raw := runFiltered(t, c, testTarget, Pattern{Text: `\bft\b`}, false)
	if got.Crashes != 1 || got.FileCount != 3 || got.MoreCandidates {
		t.Fatalf("%.400s", raw)
	}
}

// Files skipped for the match budget (no cancellation) are more candidates.
func TestFilterPagesPastMatchBudgetSkips(t *testing.T) {
	var calls []string
	c := scriptedEngine(testTarget, []func() ([]pageFile, zoekt.Stats){
		func() ([]pageFile, zoekt.Stats) {
			return files("miss", 3, "left"), zoekt.Stats{FileCount: 3, MatchCount: 3, FilesSkipped: 50}
		},
		func() ([]pageFile, zoekt.Stats) {
			return files("hit", 2, "x ft y"), zoekt.Stats{FileCount: 2, MatchCount: 2}
		},
	}, &calls)
	got, raw := runFiltered(t, c, testTarget, Pattern{Text: `\bft\b`}, false)
	if len(calls) != 2 || got.FileCount != 2 || got.FilesSkipped != 0 {
		t.Fatalf("%d calls %.400s", len(calls), raw)
	}
}

// A first page that timed out with no files is not repeated with the same
// query; it stays partial for the caller.
func TestFilterDoesNotRepeatAnEmptyTimedOutPage(t *testing.T) {
	var calls []string
	c := scriptedEngine(testTarget, []func() ([]pageFile, zoekt.Stats){
		func() ([]pageFile, zoekt.Stats) {
			return nil, zoekt.Stats{FilesSkipped: 9000, FilesSkippedDueToCancellation: 9000}
		},
	}, &calls)
	got, _ := runFiltered(t, c, testTarget, Pattern{Text: `\bft\b`}, false)
	if len(calls) != 1 || got.FilesSkippedDueToCancellation != 9000 {
		t.Fatalf("%d calls", len(calls))
	}
}

// A file the engine returns again on a later page is not shown twice.
func TestFilterDeduplicatesFiles(t *testing.T) {
	var calls []string
	c := scriptedEngine(testTarget, []func() ([]pageFile, zoekt.Stats){
		func() ([]pageFile, zoekt.Stats) {
			return []pageFile{{"hit.ts", []string{"x ft y"}}, {"miss.ts", []string{"left"}}}, zoekt.Stats{FileCount: 4, MatchCount: 4}
		},
		// The engine ignores the exclusion and repeats hit.ts with one new file.
		func() ([]pageFile, zoekt.Stats) {
			return []pageFile{{"hit.ts", []string{"x ft y"}}, {"new.ts", []string{"ft"}}}, zoekt.Stats{FileCount: 2, MatchCount: 2}
		},
	}, &calls)
	c.http.Transport = dedupTransport(c.http.Transport)
	got, raw := runFiltered(t, c, testTarget, Pattern{Text: `\bft\b`}, false)
	names := map[string]int{}
	for _, f := range got.Files {
		names[f.FileName]++
	}
	if names["hit.ts"] != 1 || names["new.ts"] != 1 || got.FileCount != 2 {
		t.Fatalf("%.400s", raw)
	}
}

// dedupTransport strips the exclusion so the scripted engine repeats files.
func dedupTransport(next http.RoundTripper) http.RoundTripper {
	return roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body map[string]any
		json.NewDecoder(req.Body).Decode(&body)
		if q, ok := body["Q"].(string); ok {
			if i := strings.Index(q, " -f:"); i > 0 {
				body["Q"] = strings.TrimSuffix(strings.TrimPrefix(q[:i], "( "), " )")
			}
		}
		data, _ := json.Marshal(body)
		req.Body = io.NopCloser(strings.NewReader(string(data)))
		return next.RoundTrip(req)
	})
}

// Byte-glob filtering of a file-only search leaves no stale engine MatchCount.
func TestFilterFilesOnlyGlobDropsStaleMatchCount(t *testing.T) {
	var calls []string
	c := scriptedEngine(testTarget, []func() ([]pageFile, zoekt.Stats){
		func() ([]pageFile, zoekt.Stats) {
			return []pageFile{{"src/b.ts", nil}, {"src/ab.ts", nil}}, zoekt.Stats{FileCount: 4, MatchCount: 5000}
		},
		func() ([]pageFile, zoekt.Stats) {
			return []pageFile{{"src/ac.ts", nil}}, zoekt.Stats{FileCount: 1, MatchCount: 7}
		},
	}, &calls)
	got, raw := runFiltered(t, c, testTarget, Pattern{Text: "x", Globs: []string{"src/a?.ts"}}, true)
	if got.MatchCount == 5000 || got.FileCount != 2 || len(got.Files) != 2 {
		t.Fatalf("%d calls %.400s", len(calls), raw)
	}
}

// A single file-only page filtered by a byte glob reports the files it shows,
// not the engine's unfiltered FileCount or its MatchCount.
func TestFilterSinglePageFilesOnlyGlobCounts(t *testing.T) {
	var calls []string
	c := scriptedEngine(testTarget, []func() ([]pageFile, zoekt.Stats){
		func() ([]pageFile, zoekt.Stats) {
			return []pageFile{{"src/b.ts", nil}, {"src/ab.ts", nil}}, zoekt.Stats{FileCount: 2, MatchCount: 5000}
		},
	}, &calls)
	got, raw := runFiltered(t, c, testTarget, Pattern{Text: "x", Globs: []string{"src/a?.ts"}}, true)
	if len(calls) != 1 || len(got.Files) != 1 || got.FileCount != 1 || strings.Contains(string(raw), `"MatchCount"`) {
		t.Fatalf("%d calls %.400s", len(calls), raw)
	}
}

// A first page full by files follows the same rule as one full by lines:
// verified counts, and MoreCandidates while engine candidates remain.
func TestFilterFullFirstPageReportsUncheckedCandidates(t *testing.T) {
	var calls []string
	c := scriptedEngine(testTarget, []func() ([]pageFile, zoekt.Stats){
		func() ([]pageFile, zoekt.Stats) {
			return files("hit", 100, "x ft y"), zoekt.Stats{FileCount: 250, MatchCount: 250}
		},
	}, &calls)
	got, raw := runFiltered(t, c, testTarget, Pattern{Text: `\bft\b`}, false)
	if len(calls) != 1 || len(got.Files) != 100 || got.FileCount != 100 || !got.MoreCandidates || got.CandidatesChecked != 100 {
		t.Fatalf("%d calls %.400s", len(calls), raw)
	}
}

// The in-process engine stops at its match budget without counting what it
// left; that page still has more candidates, so the answer stays partial.
func TestFilterMatchBudgetMeansMoreCandidates(t *testing.T) {
	var calls []string
	c := scriptedEngine(testTarget, []func() ([]pageFile, zoekt.Stats){
		func() ([]pageFile, zoekt.Stats) {
			return []pageFile{{"miss.ts", []string{"left"}}}, zoekt.Stats{FileCount: 1, MatchCount: 10000}
		},
	}, &calls)
	c.http.Transport = dedupTransport(c.http.Transport) // the engine answers the same page again
	got, raw := runFiltered(t, c, testTarget, Pattern{Text: `\bft\b`}, false)
	if len(got.Files) != 0 || !got.MoreCandidates {
		t.Fatalf("%d calls %.400s", len(calls), raw)
	}
}

// A caller that cancels while later pages are fetched gets its cancellation,
// not a partial answer presented as success.
func TestFilterReturnsCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls []string
	c := scriptedEngine(testTarget, []func() ([]pageFile, zoekt.Stats){
		func() ([]pageFile, zoekt.Stats) {
			return files("miss", 3, "left"), zoekt.Stats{FileCount: 6, MatchCount: 6}
		},
		func() ([]pageFile, zoekt.Stats) {
			cancel()
			return files("hit", 3, "x ft y"), zoekt.Stats{FileCount: 3, MatchCount: 3}
		},
	}, &calls)
	p := Pattern{Text: `\bft\b`}
	q, _ := PatternQuery(p)
	if _, err := c.SearchManyWithOptions(ctx, []Target{testTarget}, q, DisplayOptions{Pattern: &p}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation swallowed: %v", err)
	}
}

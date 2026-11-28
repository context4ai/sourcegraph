package zoektclient

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// lineMatcherHits is what unindexed search reports for the corpus: path
// globs first, then every line (without its newline) through the matcher.
func lineMatcherHits(t *testing.T, p Pattern) []string {
	t.Helper()
	m, err := NewLineMatcher(p)
	if err != nil {
		t.Fatalf("NewLineMatcher: %v", err)
	}
	hits := []string{}
	for _, name := range slices.Sorted(maps.Keys(equivalenceCorpus)) {
		if !m.AllowsPath(name) {
			continue
		}
		content := equivalenceCorpus[name]
		if lit := m.Literal(); lit != "" && !strings.Contains(content, lit) {
			continue
		}
		lines := strings.SplitAfter(content, "\n")
		for i, line := range lines {
			if line == "" {
				continue
			}
			ranges, err := m.Match(context.Background(), strings.TrimSuffix(line, "\n"))
			if err != nil {
				t.Fatal(err)
			}
			if len(ranges) > 0 {
				hits = append(hits, name+":"+strconv.Itoa(i+1))
			}
		}
	}
	slices.Sort(hits)
	return hits
}

// Unindexed search must find exactly what indexed search finds.
func TestLineMatcherEqualsIndexedSearch(t *testing.T) {
	s := equivalenceSearcher(t)
	for _, tc := range equivalenceCases {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := lineMatcherHits(t, tc.p), engineHits(t, s, tc.p); !slices.Equal(got, want) {
				t.Errorf("%+v\n unindexed: %v\n indexed:   %v", tc.p, got, want)
			}
		})
	}
}

// Invalid patterns fail the same way in both modes.
func TestLineMatcherRejectsWhatPatternQueryRejects(t *testing.T) {
	for _, p := range []Pattern{{Text: "("}, {Text: ""}, {Text: "a", Globs: []string{"["}}, {Text: strings.Repeat("a", 9000)}} {
		_, want := PatternQuery(p)
		_, got := NewLineMatcher(p)
		if (want == nil) != (got == nil) || (want != nil && want.Error() != got.Error()) {
			t.Errorf("%+v: PatternQuery %v, NewLineMatcher %v", p, want, got)
		}
	}
}

package service

import (
	"reflect"
	"strings"
	"testing"
)

// An incomplete answer names why and what to do; a complete one names nothing.
func TestPartialReasonsAndHints(t *testing.T) {
	for _, c := range []struct {
		name   string
		native map[string]any
		want   []string
		hint   string
	}{
		{"complete", map[string]any{"FileCount": 3.0, "MatchCount": 5.0}, nil, ""},
		{"deadline", map[string]any{"FilesSkippedDueToCancellation": 9465.0, "FilesSkipped": 9465.0}, []string{PartialDeadline}, "9465 candidate files unchecked"},
		{"filter", map[string]any{"MoreCandidates": true, "CandidatesChecked": 300.0}, []string{PartialFilterCandidates}, "checked 300 candidate files"},
		{"match limit", map[string]any{"MatchCount": 10000.0}, []string{PartialMatchLimit}, "internal budget 10000"},
		// The engine counts a shard it never started because time ran out as
		// ShardsSkipped: that is the deadline, not the match budget.
		{"shards skipped at the deadline", map[string]any{"ShardsSkipped": 2.0}, []string{PartialDeadline}, "2 index shards unchecked"},
		{"shard error", map[string]any{"Crashes": 1.0}, []string{PartialEngineError}, "shard failed"},
		{"other skip", map[string]any{"FilesSkipped": 4.0}, []string{PartialSkipped}, "skipped some files"},
		{"deadline and filter", map[string]any{"FilesSkippedDueToCancellation": 10.0, "MoreCandidates": true}, []string{PartialDeadline, PartialFilterCandidates}, "time limit"},
	} {
		got := partialReasons(c.native)
		if !reflect.DeepEqual(got, c.want) {
			t.Fatalf("%s: reasons %v want %v", c.name, got, c.want)
		}
		if len(got) > 0 && !strings.Contains(partialHint(got, c.native), c.hint) {
			t.Fatalf("%s: hint %q lacks %q", c.name, partialHint(got, c.native), c.hint)
		}
	}
}

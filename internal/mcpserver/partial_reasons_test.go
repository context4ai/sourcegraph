package mcpserver

import (
	"strings"
	"testing"
)

// The search text carries why a result is partial and what to do next.
func TestSearchTextExplainsPartial(t *testing.T) {
	response := map[string]any{
		"Meta":   map[string]any{"Status": "partial", "Partial": true, "PartialReasons": []string{"deadline"}, "Hint": "The search reached its time limit with 9465 candidate files unchecked.", "Coverage": map[string]any{}},
		"Result": map[string]any{"Files": []any{}, "FileCount": 0},
	}
	got := searchText(response)
	for _, want := range []string{`PartialReasons: ["deadline"]`, "Hint: The search reached its time limit with 9465 candidate files unchecked."} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
	complete := map[string]any{"Meta": map[string]any{"Status": "ok", "Partial": false, "Coverage": map[string]any{}}, "Result": map[string]any{"Files": []any{}}}
	if strings.Contains(searchText(complete), "PartialReasons") {
		t.Fatal("complete result shows partial reasons")
	}
}

package mcpserver

import (
	"strings"
	"testing"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/service"
)

func TestServedHeadIsShownToAgents(t *testing.T) {
	h := &contract.ServedHead{Branch: "main", Latest: "bbb", Served: "aaa"}
	if text := readText(readHint{repo: "org/repo"}, gitstore.File{Path: "a", Commit: "aaa", ServedHead: h}); !strings.Contains(text, "ServedHead: branch main moved to bbb") || !strings.Contains(text, "newest indexed head aaa") {
		t.Fatalf("read: %s", text)
	}
	search := map[string]any{"Meta": map[string]any{"Commit": "aaa", "ServedHead": h, "Coverage": map[string]any{}}, "Result": map[string]any{}}
	if text := searchText(search); !strings.Contains(text, "ServedHead: branch main moved to bbb") {
		t.Fatalf("search: %s", text)
	}
	if text := readText(readHint{repo: "org/repo"}, gitstore.File{Path: "a", Commit: "aaa"}); strings.Contains(text, "ServedHead") {
		t.Fatalf("newest head needs no note: %s", text)
	}
}

func TestReadyHeadDataInMCPOutputs(t *testing.T) {
	h := &contract.ServedHead{Branch: "main", Latest: "bbb", Served: "aaa"}
	if out := compactList(gitstore.Tree{Commit: "aaa", ServedHead: h}); out["served_head"] == nil {
		t.Fatalf("list: %v", out)
	}
	if out := compactList(gitstore.Tree{Commit: "aaa"}); out["served_head"] != nil {
		t.Fatalf("list without fallback: %v", out)
	}
	batch := service.ReadManyResult{Repository: "org/repo", Commit: "aaa", ServedHead: h, Items: []service.ReadManyItem{{File: &gitstore.File{Path: "a", Commit: "aaa"}}}}
	if text := strings.Join(readManyBlocks(batch, nil), "\n"); !strings.Contains(text, "ServedHead: branch main moved to bbb") {
		t.Fatalf("read_many: %s", text)
	}
	resolved := compactOutput("resolve", service.ResolveResult{Version: control.Version{Commit: "bbb"}, ReadyHead: "aaa"}, nil).(map[string]any)
	if resolved["ready_head"] != "aaa" || resolved["commit"] != "bbb" {
		t.Fatalf("resolve: %v", resolved)
	}
	availability := compactAvailability(control.Repository{Name: "org/repo", ReadyHeads: map[string]control.ReadyHead{"main": {Commit: "aaa"}}}, "")
	if availability["ready_heads"] == nil {
		t.Fatalf("availability: %v", availability)
	}
}

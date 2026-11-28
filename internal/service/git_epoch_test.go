package service

import (
	"context"
	"errors"
	"testing"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
)

// A job pinned to generation 0 re-reads the repository between path groups
// after another instance isolated it into generation 1: selecting a Git
// directory (sync, fetch, hydrate, collection) fails instead of writing there.
func TestPinnedWriterCannotSelectANewerGeneration(t *testing.T) {
	s := &Service{}
	pinned := withGitEpoch(context.Background(), 0)
	moved := control.Repository{Name: "org/app", GitEpoch: 1, IndexMode: "monorepo", PathGroups: []control.PathGroup{{Name: "g", Paths: []string{"x"}}}}
	var ce *contract.Error
	for _, group := range []string{"", "g"} {
		if _, _, err := s.groupGit(pinned, moved, group); !errors.As(err, &ce) || ce.Code != "GIT_GENERATION_CHANGED" {
			t.Fatalf("group %q: %v", group, err)
		}
	}
	if err := s.invalidateRetention(pinned, moved, "g"); err == nil {
		t.Fatal("retention marker written into the newer generation")
	}
}

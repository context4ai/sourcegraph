package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
)

func writeGitBytes(t *testing.T, s *Service, repo string, n int) {
	t.Helper()
	dir, err := gitstore.RepositoryDir(s.gitRoot(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "pack"), make([]byte, n), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFetchGrowthCheckRefusesAboveCeiling(t *testing.T) {
	s := &Service{Root: t.TempDir()}
	r := control.Repository{Name: "org/repo", MaxStorageBytes: 4096}
	writeGitBytes(t, s, r.Name, 16384)
	var ce *contract.Error
	if err := s.fetchGrowthCheck(r)(); !errors.As(err, &ce) || ce.Code != "REPOSITORY_STORAGE_LIMIT" {
		t.Fatalf("growth check: %v", err)
	}
}

// Index manifests are read once per fetch; later checks walk only Git.
func TestFetchGrowthCheckMeasuresIndexesOnce(t *testing.T) {
	s := &Service{Root: t.TempDir()}
	r := control.Repository{Name: "org/repo"}
	writeGitBytes(t, s, r.Name, 1024)
	check := s.fetchGrowthCheck(r)
	if err := check(); err != nil {
		t.Fatal(err)
	}
	// A manifest that cannot be read fails any check that reads manifests.
	if err := os.MkdirAll(filepath.Join(s.Root, "manifests"), 0o700); err != nil {
		t.Fatal(err)
	}
	// An old invalid manifest (a young one may still be being written).
	if err := os.WriteFile(filepath.Join(s.Root, "manifests", "1.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(filepath.Join(s.Root, "manifests", "1.json"), old, old); err != nil {
		t.Fatal(err)
	}
	if err := check(); err != nil {
		t.Fatalf("second check re-read manifests: %v", err)
	}
	if err := s.fetchGrowthCheck(r)(); err == nil {
		t.Fatal("a new fetch did not read manifests")
	}
}

// A check that runs out of time does not fail the sync.
func TestFetchGrowthCheckSkipsSlowMeasurement(t *testing.T) {
	saved := fetchGrowthBudget
	fetchGrowthBudget = 0
	defer func() { fetchGrowthBudget = saved }()
	s := &Service{Root: t.TempDir()}
	r := control.Repository{Name: "org/repo", MaxStorageBytes: 4096}
	writeGitBytes(t, s, r.Name, 16384)
	if used, err := s.repositoryUsage(context.Background(), r); err != nil || used < 4096+4096/5 {
		t.Fatalf("setup: expected the repository to be above its budget: %d %v", used, err)
	}
	if err := s.fetchGrowthCheck(r)(); err != nil {
		t.Fatalf("timed-out check failed the fetch: %v", err)
	}
}

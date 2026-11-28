package gitstore

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Queries keep the short per-command limit; a job context raises it, never lowers it.
func TestJobCommandTimeout(t *testing.T) {
	s := &Store{timeout: 10 * time.Second}
	ctx := context.Background()
	if got := s.commandTimeout(ctx); got != 10*time.Second {
		t.Fatalf("query limit: %v", got)
	}
	if got := s.commandTimeout(WithJobCommandTimeout(ctx, 15*time.Minute)); got != 15*time.Minute {
		t.Fatalf("job limit: %v", got)
	}
	if got := s.commandTimeout(WithJobCommandTimeout(ctx, time.Second)); got != 10*time.Second {
		t.Fatalf("job limit lowered the default: %v", got)
	}
}

// A metadata command slower than the query limit fails a query but completes
// inside a job (what failed a large monorepo's sync).
func TestSlowMetadataCommandCompletesInJob(t *testing.T) {
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	slow := filepath.Join(t.TempDir(), "git")
	if err = os.WriteFile(slow, []byte("#!/bin/sh\nsleep 1\nexec '"+realGit+"' \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	s.git, s.timeout = slow, 300*time.Millisecond
	dir := t.TempDir()
	if _, err = s.run(context.Background(), dir, 1024, "init", "-q", "--bare", dir); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("query context: want deadline, got %v", err)
	}
	if _, err = s.run(WithJobCommandTimeout(context.Background(), 10*time.Second), dir, 1024, "init", "-q", "--bare", dir); err != nil {
		t.Fatalf("job context: %v", err)
	}
}

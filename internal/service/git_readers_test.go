package service

import (
	"context"
	"testing"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/gitstore"
)

// Reads through the service use the Git reader pool when the store has one,
// with the same answers, and the statistics report it.
func TestServiceReadsThroughGitReaderPool(t *testing.T) {
	s, _, _, _ := readManyFixture(t, map[string]string{"ok.txt": "hello\nworld\n", "two.txt": "a\nb\n"})
	ctx := context.Background()
	want, err := s.Read(ctx, "org/repo", contract.ReadRequest{Revision: "main", Path: "ok.txt", StartLine: 1, EndLine: 2})
	if err != nil {
		t.Fatal(err)
	}
	s.Git = s.Git.WithReaderPool()
	s.readerStats.Store(s.Git)
	defer s.Git.CloseReaders()
	got, err := s.Read(ctx, "org/repo", contract.ReadRequest{Revision: "main", Path: "ok.txt", StartLine: 1, EndLine: 2})
	if err != nil || got.Content != want.Content || got.BlobOID != want.BlobOID {
		t.Fatalf("read: %+v %v", got, err)
	}
	batch, err := s.ReadMany(ctx, "org/repo", "main", []contract.ReadItemRequest{{Path: "ok.txt", StartLine: 1, EndLine: 1}, {Path: "two.txt", StartLine: 2, EndLine: 2}, {Path: "missing.txt", StartLine: 1, EndLine: 1}})
	if err != nil || batch.Items[0].File.Content != "hello\n" || batch.Items[1].File.Content != "b\n" || batch.Items[2].Error == nil || batch.Items[2].Error.Code != "FILE_NOT_FOUND" {
		t.Fatalf("batch: %+v %v", batch, err)
	}
	if s.gitReaders() == nil {
		t.Fatal("statistics lack git_readers")
	}
	stats, _ := s.Git.ReaderStats()
	if stats.Started == 0 || stats.Discarded != 0 {
		t.Fatalf("pool not used: %+v", stats)
	}
	s.Git.CloseRepositoryReaders("org/repo")
	if stats, _ = s.Git.ReaderStats(); stats.Processes != 0 {
		t.Fatalf("repository readers left: %+v", stats)
	}
}

func TestReaderPoolSwitch(t *testing.T) {
	root := t.TempDir()
	g, err := gitstore.New(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOURCEGRAPH_GIT_READER_POOL", "off")
	if _, ok := withReaderPool(g).ReaderStats(); ok {
		t.Fatal("pool started although switched off")
	}
	t.Setenv("SOURCEGRAPH_GIT_READER_POOL", "")
	pooled := withReaderPool(g)
	defer pooled.CloseReaders()
	if _, ok := pooled.ReaderStats(); !ok {
		t.Fatal("pool missing by default")
	}
}

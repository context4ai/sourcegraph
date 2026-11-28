package service

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
)

type testAuthority struct{}

func (testAuthority) CanWrite(string) bool { return true }
func (testAuthority) Now() time.Time       { return time.Now() }

// Background Git maintenance never takes over another instance's mark or an
// unconfirmed running job; the next job isolates Git instead.
func TestMarkGitWriterKeepsOtherWriters(t *testing.T) {
	uri := os.Getenv("SOURCEGRAPH_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("SOURCEGRAPH_TEST_MONGO_URI not set")
	}
	ctx := context.Background()
	// The configured server and options, with a database of its own.
	target, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	target.Path = fmt.Sprintf("/gw_%d", time.Now().UnixNano())
	db, err := control.Connect(ctx, target.String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { db.AuthDatabase().Drop(ctx); db.Close(ctx) }()
	s := &Service{DB: db, boot: "pod-b/1", authority: testAuthority{}}
	for name, r := range map[string]control.Repository{
		"org/marked":   {GitWriter: "pod-a/1"},
		"org/residual": {Jobs: []control.Job{{ID: "j", State: "running", Owner: "pod-a/1", LeaseUntil: time.Now().Add(-time.Hour)}}},
		"org/clean":    {},
	} {
		r.ID, r.Name, r.Enabled, r.Revision = control.ID(name), name, true, 1
		if err = db.Create(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"org/marked", "org/residual"} {
		if _, _, err := s.markGitWriter(ctx, name); err == nil {
			t.Fatalf("%s: background maintenance started over another writer", name)
		}
	}
	if r, _ := db.Get(ctx, "org/marked"); r.GitWriter != "pod-a/1" {
		t.Fatalf("other instance's mark overwritten: %q", r.GitWriter)
	}
	_, done, err := s.markGitWriter(ctx, "org/clean")
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := db.Get(ctx, "org/clean"); r.GitWriter != "pod-b/1" {
		t.Fatalf("mark not set: %q", r.GitWriter)
	}
	done()
	if r, _ := db.Get(ctx, "org/clean"); r.GitWriter != "" {
		t.Fatalf("mark not cleared: %q", r.GitWriter)
	}
	// A writer resumes after another instance isolated Git into a new
	// generation: it stops instead of collecting in the new directory.
	pinned, done, err := s.markGitWriter(ctx, "org/clean")
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if _, err = control.Mutate(ctx, db, "org/clean", func(r *control.Repository) error { r.GitEpoch, r.GitWriter = 1, ""; return nil }); err != nil {
		t.Fatal(err)
	}
	var ce *contract.Error
	if err = s.collectRepositorySnapshots(pinned, "org/clean"); !errors.As(err, &ce) || ce.Code != "GIT_GENERATION_CHANGED" {
		t.Fatalf("resumed writer followed the new generation: %v", err)
	}
}

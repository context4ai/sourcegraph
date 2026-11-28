package gitstore

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRemoveStaleLocks(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-time.Hour)
	write := func(name string, stale bool) string {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0700)
		os.WriteFile(p, []byte("x"), 0600)
		if stale {
			os.Chtimes(p, old, old)
		}
		return p
	}
	staleShallow := write("shallow.lock", true)
	staleRef := write("refs/heads/main.lock", true)
	fresh := write("packed-refs.lock", false)
	objects := write("objects/pack/tmp.lock", true) // not one of Git's ref/shallow locks
	kept := write("shallow", true)
	removeStaleLocks(dir, 16*time.Minute)
	for _, p := range []string{staleShallow, staleRef} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s was kept", p)
		}
	}
	for _, p := range []string{fresh, objects, kept} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s was removed: %v", p, err)
		}
	}
}

func TestDiagnosticTail(t *testing.T) {
	got := diagnosticTail("fatal: Unable to create '/x/shallow.lock': File exists.\nAuthorization: Basic abc\n\nerror: token xyz\nfatal: unable to access 'https://u@host/r.git/'\n")
	if got != "fatal: Unable to create '/x/shallow.lock': File exists." {
		t.Fatalf("got %q", got)
	}
}

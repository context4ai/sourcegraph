package naslog

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPruneKeepsLiveDirectoriesAndRemovesExpiredFiles(t *testing.T) {
	root := t.TempDir()
	live, err := NewWriter(root, Metrics, "pod-a/1") // no file written yet
	if err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(Dir(root, Metrics), "pod-b_1")
	os.MkdirAll(old, 0755)
	os.WriteFile(filepath.Join(old, Day(time.Now().Add(-5*24*time.Hour))), []byte("{}\n"), 0644)
	if n, err := Prune(root, Metrics, time.Now()); err != nil || n != 1 {
		t.Fatalf("prune: %d %v", n, err)
	}
	if _, err := os.Stat(live.dir); err != nil {
		t.Fatalf("live directory removed: %v", err)
	}
	live.Write([]byte(`{"minute":1}`))
	live.Close()
	data, _ := os.ReadFile(filepath.Join(live.dir, Day(time.Now())))
	if string(data) != "{\"minute\":1}\n" {
		t.Fatalf("file: %q", data)
	}
	// An empty directory unchanged for the retention goes.
	os.Chtimes(old, time.Now().Add(-4*24*time.Hour), time.Now().Add(-4*24*time.Hour))
	Prune(root, Metrics, time.Now())
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("stale directory kept: %v", err)
	}
}

func TestSplitRoutesAccessLines(t *testing.T) {
	root := t.TempDir()
	svc, _ := NewWriter(root, Service, "a")
	acc, _ := NewWriter(root, Access, "a")
	var out bytes.Buffer
	s := Split{Out: &out, Service: svc, Access: acc}
	s.Write([]byte(`{"msg":"request","status":200}` + "\n"))
	s.Write([]byte(`{"msg":"became leader"}` + "\n"))
	svc.Close()
	acc.Close()
	a, _ := os.ReadFile(filepath.Join(acc.dir, Day(time.Now())))
	v, _ := os.ReadFile(filepath.Join(svc.dir, Day(time.Now())))
	if !bytes.Contains(a, []byte("request")) || bytes.Contains(a, []byte("leader")) || !bytes.Contains(v, []byte("leader")) || bytes.Count(out.Bytes(), []byte("\n")) != 2 {
		t.Fatalf("access %q service %q out %q", a, v, out.String())
	}
}

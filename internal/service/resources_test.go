package service

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCgroupMemoryUsesOwnCgroupAndSkipsUnlimitedRoot(t *testing.T) {
	write := func(path, body string) {
		os.MkdirAll(filepath.Dir(path), 0755)
		os.WriteFile(path, []byte(body), 0644)
	}
	// cgroup v1 with the node hierarchy mounted: the root is unlimited and
	// counts the whole node; the container's own directory has the limit.
	root := t.TempDir()
	write(filepath.Join(root, "memory/memory.usage_in_bytes"), "1200000000000\n")
	write(filepath.Join(root, "memory/memory.limit_in_bytes"), "9223372036854771712\n")
	own := filepath.Join(root, "memory/kubepods/pod1/c1")
	write(filepath.Join(own, "memory.usage_in_bytes"), "8000000000\n")
	write(filepath.Join(own, "memory.limit_in_bytes"), "34359738368\n")
	write(filepath.Join(own, "memory.stat"), "cache 100\ntotal_inactive_file 3000000000\n")
	used, limit := cgroupMemoryAt(root, "12:memory:/kubepods/pod1/c1\n1:cpu,cpuacct:/kubepods/pod1/c1\n")
	if used == nil || limit == nil || *used != 5000000000 || *limit != 34359738368 {
		t.Fatalf("v1: %v %v", used, limit)
	}
	// Only an unlimited root: nothing reported.
	if used, limit := cgroupMemoryAt(root, "12:memory:/elsewhere\n"); used != nil || limit != nil {
		t.Fatalf("unlimited root reported: %v %v", used, limit)
	}
	// cgroup v2 namespace: the mount is the container's own cgroup.
	v2 := t.TempDir()
	write(filepath.Join(v2, "memory.current"), "2000\n")
	write(filepath.Join(v2, "memory.max"), "4000\n")
	write(filepath.Join(v2, "memory.stat"), "inactive_file 500\n")
	if used, limit := cgroupMemoryAt(v2, "0::/\n"); used == nil || *used != 1500 || *limit != 4000 {
		t.Fatalf("v2: %v %v", used, limit)
	}
}

// Some platforms leave the container's own cgroup unlimited and enforce the
// limit on a parent; usage is still the container's own working set.
func TestCgroupMemoryFindsParentLimitAndReportsUnlimitedOwnUsage(t *testing.T) {
	write := func(path, body string) {
		os.MkdirAll(filepath.Dir(path), 0755)
		os.WriteFile(path, []byte(body), 0644)
	}
	root := t.TempDir()
	write(filepath.Join(root, "memory.current"), "900000000000\n")
	write(filepath.Join(root, "kubepods/pod1/memory.max"), "34359738368\n")
	own := filepath.Join(root, "kubepods/pod1/c1")
	write(filepath.Join(own, "memory.current"), "6000\n")
	write(filepath.Join(own, "memory.max"), "max\n")
	write(filepath.Join(own, "memory.stat"), "inactive_file 1000\n")
	used, limit := cgroupMemoryAt(root, "0::/kubepods/pod1/c1\n")
	if used == nil || limit == nil || *used != 5000 || *limit != 34359738368 {
		t.Fatalf("parent limit: %v %v", used, limit)
	}
	// A namespace whose own cgroup shows no limit: usage without a limit
	// (the configured limit applies), still not the process RSS.
	ns := t.TempDir()
	write(filepath.Join(ns, "memory.current"), "7000\n")
	write(filepath.Join(ns, "memory.max"), "max\n")
	used, limit = cgroupMemoryAt(ns, "0::/\n")
	if used == nil || *used != 7000 || limit != nil {
		t.Fatalf("namespace without limit: %v %v", used, limit)
	}
	s := &Service{MemoryLimitBytes: 1 << 30}
	rss := uint64(42)
	if used, l, source := s.memory(&rss); l == nil || *l != 1<<30 || (source == "process") != (*used == 42) {
		t.Fatalf("configured limit: %v %v %q", used, l, source)
	}
}

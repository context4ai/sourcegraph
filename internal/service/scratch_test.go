package service

import (
	"os"
	"path/filepath"
	"testing"
)

// Each process start has its own scratch directory: removing an expired start
// never touches the directory of the Pod's current start.
func TestRemoveInstanceScratchIsPerStart(t *testing.T) {
	root := t.TempDir()
	s := &Service{Root: root, boot: "pod-0/bbb"}
	for _, d := range []string{"pod-0_aaa", "pod-0_bbb"} {
		os.MkdirAll(filepath.Join(root, "instances", d, ".index-stage-1"), 0755)
	}
	s.RemoveInstanceScratch("pod-0/aaa")
	s.RemoveInstanceScratch("pod-0/bbb") // own start: kept
	if _, err := os.Stat(filepath.Join(root, "instances", "pod-0_aaa")); !os.IsNotExist(err) {
		t.Fatal("expired start's scratch kept")
	}
	if _, err := os.Stat(filepath.Join(root, "instances", "pod-0_bbb", ".index-stage-1")); err != nil {
		t.Fatal("current start's scratch removed")
	}
}

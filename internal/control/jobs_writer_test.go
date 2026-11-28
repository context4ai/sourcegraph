package control

import (
	"testing"
	"time"
)

// Background Git maintenance that never cleared its mark counts as an
// unconfirmed writer: another instance's next job isolates Git.
func TestClaimTreatsUnclearedGitWriterAsResidual(t *testing.T) {
	now := time.Now()
	r := Repository{Enabled: true, GitWriter: "pod-a/1", Jobs: []Job{{ID: "j", State: "queued"}}}
	j, ok := r.ClaimSource("pod-b/1", "", now)
	if !ok || j.TakeoverFrom != "pod-a/1" {
		t.Fatalf("claim by another instance: %+v %v", j, ok)
	}
	r = Repository{Enabled: true, GitWriter: "pod-b/1", Jobs: []Job{{ID: "j", State: "queued"}}}
	if j, _ = r.ClaimSource("pod-b/1", "", now); j.TakeoverFrom != "" {
		t.Fatalf("own mark caused isolation: %+v", j)
	}
}

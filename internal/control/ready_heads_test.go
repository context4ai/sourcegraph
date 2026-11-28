package control

import (
	"strings"
	"testing"
	"time"
)

var mainOnly = map[string]bool{"main": true}

func TestReadyHeadsFollowPublishAndKeepPreviousForGrace(t *testing.T) {
	c1, c2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	now := time.Now().UTC()
	r := Repository{Heads: map[string]string{"main": c1}, Versions: []Version{{Commit: c1, Generation: 1}}}
	r.NoteReadyHeads(now, mainOnly)
	if r.ReadyHeads["main"].Commit != c1 {
		t.Fatalf("first ready head: %+v", r.ReadyHeads)
	}
	// Sync moves main to c2 (not indexed): the ready head stays c1.
	r.Heads["main"] = c2
	r.Versions = append([]Version{{Commit: c2}}, r.Versions...)
	r.NoteReadyHeads(now, mainOnly)
	if h := r.ReadyHeads["main"]; h.Commit != c1 || h.Previous != "" {
		t.Fatalf("after sync: %+v", h)
	}
	// c2 is published: it becomes ready and c1 stays usable for the grace.
	r.Versions[0].Generation = 2
	r.NoteReadyHeads(now, mainOnly)
	h := r.ReadyHeads["main"]
	if h.Commit != c2 || h.Previous != c1 || strings.Join(h.Candidates(now), ",") != c2+","+c1 {
		t.Fatalf("after publish: %+v", h)
	}
	if got := h.Candidates(now.Add(ReadyGrace + time.Second)); len(got) != 1 || got[0] != c2 {
		t.Fatalf("after grace: %v", got)
	}
	r.NoteReadyHeads(now.Add(ReadyGrace+time.Second), mainOnly)
	if r.ReadyHeads["main"].Previous != "" {
		t.Fatal("expired previous kept")
	}
}

func TestReadyHeadsPruneUnmonitoredAndUnindexed(t *testing.T) {
	c1, c2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	now := time.Now().UTC()
	r := Repository{Heads: map[string]string{"main": c1, "release": c2}, Versions: []Version{{Commit: c1, Generation: 1}, {Commit: c2, Generation: 2}}}
	r.NoteReadyHeads(now, map[string]bool{"main": true, "release": true})
	if len(r.ReadyHeads) != 2 {
		t.Fatalf("ready heads: %+v", r.ReadyHeads)
	}
	// release is no longer monitored; c1's index is cleaned up.
	r.Versions[0].Generation = 0
	r.NoteReadyHeads(now, mainOnly)
	if len(r.ReadyHeads) != 0 {
		t.Fatalf("stale entries kept: %+v", r.ReadyHeads)
	}
}

// A branch moved to a commit that was already indexed becomes ready at once.
func TestReadyHeadsMoveToIndexedCommit(t *testing.T) {
	c1, c2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	now := time.Now().UTC()
	r := Repository{Heads: map[string]string{"main": c1}, Versions: []Version{{Commit: c1, Generation: 1}, {Commit: c2, Generation: 2}}}
	r.NoteReadyHeads(now, mainOnly)
	r.Heads["main"] = c2
	r.NoteReadyHeads(now, mainOnly)
	if h := r.ReadyHeads["main"]; h.Commit != c2 || h.Previous != c1 {
		t.Fatalf("moved to indexed commit: %+v", h)
	}
}

// Monorepo: the branch's head is the most recently observed group's, whatever
// the group names; an older group head never replaces a newer ready head.
func TestReadyHeadsMonorepoUseNewestObservedHead(t *testing.T) {
	c1, c2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	t1, t2 := time.Now().Add(-time.Hour), time.Now()
	both := func(sha string, gen uint32) []Version { return []Version{{Commit: sha, Generation: gen}} }
	r := Repository{IndexMode: IndexModeMonorepo, PathGroups: []PathGroup{{Name: "a", Paths: []string{"a"}}, {Name: "z", Paths: []string{"z"}}},
		Scopes: map[string]ScopeState{
			"a": {Heads: map[string]string{"main": c2}, ObservedAt: t2, Versions: append(both(c2, 3), both(c1, 1)...)},
			"z": {Heads: map[string]string{"main": c1}, ObservedAt: t1, Versions: append(both(c2, 4), both(c1, 2)...)},
		}}
	r.NoteReadyHeads(time.Now(), mainOnly)
	if r.ReadyHeads["main"].Commit != c2 {
		t.Fatalf("monorepo ready head: %+v", r.ReadyHeads)
	}
	// Not ready until every group is indexed.
	z := r.Scopes["z"]
	z.Versions[0].Generation = 0
	r.Scopes["z"] = z
	r.ReadyHeads = nil
	r.NoteReadyHeads(time.Now(), mainOnly)
	if r.ReadyHeads["main"].Commit != "" {
		t.Fatalf("partly indexed head is ready: %+v", r.ReadyHeads)
	}
}

// No empty or half-empty entries: a lost current head is replaced by a still
// usable previous one, and an entry with nothing usable is removed.
func TestReadyHeadsNeverEmpty(t *testing.T) {
	c1, c2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	now := time.Now().UTC()
	r := Repository{Heads: map[string]string{"main": c2}, Versions: []Version{{Commit: c2, Generation: 2}, {Commit: c1, Generation: 1}},
		ReadyHeads: map[string]ReadyHead{"main": {Commit: c2, Previous: c1, PreviousUntil: now.Add(time.Minute)}}}
	r.Versions[0].Generation = 0 // c2's index was cleaned up
	r.NoteReadyHeads(now, mainOnly)
	if h := r.ReadyHeads["main"]; h.Commit != c1 || h.Previous != "" {
		t.Fatalf("promoted previous: %+v", h)
	}
	r.Versions[1].Generation = 0
	r.NoteReadyHeads(now, mainOnly)
	if _, ok := r.ReadyHeads["main"]; ok {
		t.Fatalf("empty entry kept: %+v", r.ReadyHeads)
	}
	r.Heads["main"] = ""
	r.ReadyHeads = map[string]ReadyHead{"main": {Commit: c1}}
	r.NoteReadyHeads(now, mainOnly)
	if len(r.ReadyHeads) != 0 {
		t.Fatalf("branch without a head kept: %+v", r.ReadyHeads)
	}
}

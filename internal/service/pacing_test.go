package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/control"
)

func pacedRepo(now time.Time) control.Repository {
	main, rel := strings.Repeat("a", 40), strings.Repeat("b", 40)
	return control.Repository{Name: "org/repo", Enabled: true, Policy: control.Policy{Branches: []string{"main", "release"}, Days: 30},
		Heads:    map[string]string{"main": main, "release": rel},
		Versions: []control.Version{{Commit: main, Time: now}, {Commit: rel, Time: now}}}
}

func queuedIndexes(r control.Repository) []string {
	var out []string
	for _, j := range r.Jobs {
		if j.Kind == "index" && j.State == "queued" {
			out = append(out, j.Commit[:1])
		}
	}
	return out
}

func TestIndexCooldownBounds(t *testing.T) {
	for _, c := range []struct {
		build float64
		want  time.Duration
	}{{5, time.Minute}, {60, 3 * time.Minute}, {360, 18 * time.Minute}, {3600, 30 * time.Minute}} {
		if got := indexCooldown(c.build); got != c.want {
			t.Fatalf("%v s: %v", c.build, got)
		}
	}
}

// Automatic indexing runs in rounds of one branch; a repository indexed
// recently waits for its cooldown, then the scan starts the next round.
func TestIndexPacing(t *testing.T) {
	now := time.Now().UTC()
	s := &Service{}
	r := pacedRepo(now)
	s.queueHeads(&r, control.SourceAutomatic, now)
	if got := strings.Join(queuedIndexes(r), ","); got != "a" {
		t.Fatalf("one branch per round: %q", got)
	}
	// While a round is queued or running, no other starts.
	s.queueHeads(&r, control.SourceAutomatic, now)
	if got := strings.Join(queuedIndexes(r), ","); got != "a" {
		t.Fatalf("second round during the first: %q", got)
	}
	// A build of 120 s finished now: cooldown 6 minutes from its start.
	r = pacedRepo(now)
	r.LastIndexedAt, r.LastIndexDurationSeconds = now, 120
	s.queueHeads(&r, control.SourceAutomatic, now)
	if len(queuedIndexes(r)) != 0 {
		t.Fatalf("queued within the cooldown: %v", queuedIndexes(r))
	}
	// Manually requested pipelines are not paced and cover every branch.
	s.queueHeads(&r, control.SourceManual, now)
	if len(queuedIndexes(r)) != 2 {
		t.Fatalf("manual work paced: %v", queuedIndexes(r))
	}
	// After the cooldown the scan starts the next round.
	r = pacedRepo(now)
	r.LastIndexedAt, r.LastIndexDurationSeconds = now, 120
	db := &managementStore{repo: r}
	s = &Service{DB: db}
	s.scheduleHeads(context.Background(), db.repo, now.Add(time.Minute))
	if len(queuedIndexes(db.repo)) != 0 {
		t.Fatal("scan queued within the cooldown")
	}
	s.scheduleHeads(context.Background(), db.repo, now.Add(5*time.Minute))
	if got := strings.Join(queuedIndexes(db.repo), ","); got != "a" {
		t.Fatalf("scan after the cooldown: %q", got)
	}
}

// The branch whose last complete index is oldest goes first, so a busy
// branch cannot starve the others.
func TestIndexRoundsDoNotStarveBranches(t *testing.T) {
	now := time.Now().UTC()
	r := pacedRepo(now)
	oldMain, oldRel := strings.Repeat("d", 40), strings.Repeat("e", 40)
	r.Versions = append(r.Versions,
		control.Version{Commit: oldMain, Generation: 1, IndexedAt: now.Add(-10 * time.Minute)},
		control.Version{Commit: oldRel, Generation: 2, IndexedAt: now.Add(-5 * time.Hour)})
	r.ReadyHeads = map[string]control.ReadyHead{"main": {Commit: oldMain}, "release": {Commit: oldRel}}
	(&Service{}).queueHeads(&r, control.SourceAutomatic, now)
	if got := strings.Join(queuedIndexes(r), ","); got != "b" {
		t.Fatalf("oldest branch first: %q", got)
	}
}

// A failed attempt does not start a cooldown; the cooldown follows the last
// successful build's own duration.
func TestIndexCooldownFollowsSuccessfulBuilds(t *testing.T) {
	now := time.Now().UTC()
	r := control.Repository{Name: "org/repo", IndexMode: control.IndexModeMonorepo,
		PathGroups: []control.PathGroup{{Name: "a", Paths: []string{"a"}}, {Name: "b", Paths: []string{"b"}}},
		Scopes: map[string]control.ScopeState{
			"a": {LastIndexedAt: now.Add(-time.Hour), LastIndexDurationSeconds: 600},
			"b": {LastIndexedAt: now.Add(-2 * time.Minute), LastIndexDurationSeconds: 5},
		},
		Jobs: []control.Job{{Kind: "index", State: "failed", Source: control.SourceAutomatic, StartedAt: now.Add(-time.Second)}}}
	// b's 5 s build started about 2 minutes ago: its 1-minute cooldown is over.
	if indexPaced(r, now) {
		t.Fatal("paced by another group's duration or by a failed attempt")
	}
}

// Queued automatic work for a commit that is no longer a head is cancelled,
// and the newest head is queued once the round is free.
func TestIndexLatestHeadWins(t *testing.T) {
	now := time.Now().UTC()
	s := &Service{}
	r := pacedRepo(now)
	s.queueHeads(&r, control.SourceAutomatic, now)
	next := strings.Repeat("c", 40)
	r.Heads["main"] = next
	r.Versions = append(r.Versions, control.Version{Commit: next, Time: now})
	s.queueHeads(&r, control.SourceAutomatic, now.Add(time.Second))
	states := map[string]string{}
	for _, j := range r.Jobs {
		states[j.Commit[:1]] = j.State + "/" + j.Error
	}
	if states["a"] != "cancelled/SUPERSEDED" || states["c"] != "queued/" || states["b"] != "" {
		t.Fatalf("jobs: %v", states)
	}
}

// The periodic scan saves a supersession even when it queues nothing new, and
// queues automatic work even after a manual synchronization.
func TestScheduleHeadsKeepsSupersessionAndSource(t *testing.T) {
	now := time.Now().UTC()
	r := pacedRepo(now)
	r.Policy.Branches = []string{"main"}
	r.Jobs = []control.Job{{ID: "old", Kind: "index", State: "queued", Source: control.SourceAutomatic, Commit: strings.Repeat("f", 40), Created: now}}
	r.LastIndexedAt, r.LastIndexDurationSeconds = now, 600 // in the cooldown
	db := &copyingStore{managementStore{repo: r}}
	(&Service{DB: db}).scheduleHeads(context.Background(), db.repo, now)
	if db.repo.Jobs[0].State != "cancelled" {
		t.Fatalf("supersession rolled back: %+v", db.repo.Jobs[0])
	}
	r = pacedRepo(now)
	r.Jobs = []control.Job{{ID: "s", Kind: "sync", State: "succeeded", Source: control.SourceManual, Created: now.Add(-time.Hour)}}
	db = &copyingStore{managementStore{repo: r}}
	(&Service{DB: db}).scheduleHeads(context.Background(), db.repo, now)
	for _, j := range db.repo.Jobs {
		if j.Kind == "index" && j.EffectiveSource() != control.SourceAutomatic {
			t.Fatalf("periodic work took the manual sync's source: %+v", j)
		}
	}
}

// Pushes in quick succession are collected into one synchronization: the
// queued sync waits 15 s after the last push, at most a minute after the first.
func TestPushDebounce(t *testing.T) {
	now := time.Now().UTC()
	r := control.Repository{Name: "org/repo", Enabled: true, Policy: control.Policy{Branches: []string{"main"}, Days: 30}}
	j, err := r.QueueAfterPush("", "k1", "webhook", now)
	if err != nil || !j.NotBefore.Equal(now.Add(control.PushDebounce)) {
		t.Fatalf("first push: %+v %v", j, err)
	}
	if _, ok := r.ClaimSource("w", "", now.Add(10*time.Second)); ok {
		t.Fatal("claimed during the debounce")
	}
	j, _ = r.QueueAfterPush("", "k2", "webhook", now.Add(50*time.Second))
	if !j.NotBefore.Equal(now.Add(control.MaxPushDelay)) {
		t.Fatalf("delay not bounded: %v", j.NotBefore.Sub(now))
	}
	if claimed, ok := r.ClaimSource("w", "", now.Add(control.MaxPushDelay)); !ok || claimed.Kind != "sync" {
		t.Fatal("not claimed after the delay")
	}
}

// A queued manual sync is never delayed by pushes, and automatic index work of
// a group waits while its push-delayed sync is pending.
func TestPushDebounceSparesManualAndStaleIndexes(t *testing.T) {
	now := time.Now().UTC()
	r := control.Repository{Name: "org/repo", Enabled: true, Policy: control.Policy{Branches: []string{"main"}, Days: 30},
		Jobs: []control.Job{{ID: "m", Kind: "sync", State: "queued", Source: control.SourceManual, Created: now}}}
	if j, _ := r.QueueAfterPush("", "k", "webhook", now); !j.NotBefore.IsZero() {
		t.Fatalf("manual sync delayed: %+v", j)
	}
	r = control.Repository{Name: "org/repo", Enabled: true, Policy: control.Policy{Branches: []string{"main"}, Days: 30},
		Jobs: []control.Job{{ID: "i", Kind: "index", State: "queued", Source: control.SourceAutomatic, Commit: strings.Repeat("a", 40), Created: now}}}
	if _, err := r.QueueAfterPush("", "k", "webhook", now); err != nil {
		t.Fatal(err)
	}
	if j, ok := r.ClaimSource("w", "", now.Add(time.Second)); ok {
		t.Fatalf("claimed %s while its group's sync waits", j.Kind)
	}
	if j, ok := r.ClaimSource("w", "", now.Add(control.PushDebounce)); !ok || j.Kind != "sync" {
		t.Fatalf("after the delay: %+v %v", j, ok)
	}
}

// Queueing prunes expired records; a new job that replaces one of them still
// counts as new work and is saved.
func TestScheduleHeadsSavesWorkWhenPruneKeepsCount(t *testing.T) {
	now := time.Now().UTC()
	r := pacedRepo(now)
	r.Policy.Branches = []string{"main"}
	r.Jobs = []control.Job{{ID: "old", Kind: "sync", State: "succeeded", Source: control.SourceAutomatic, Created: now.Add(-48 * time.Hour), Updated: now.Add(-48 * time.Hour)}}
	db := &copyingStore{managementStore{repo: r}}
	(&Service{DB: db}).scheduleHeads(context.Background(), db.repo, now)
	if got := strings.Join(queuedIndexes(db.repo), ","); got != "a" {
		t.Fatalf("queued work lost: %q (%d jobs)", got, len(db.repo.Jobs))
	}
}

// copyingStore hands out copies of the job list, as a database does, so a
// change that is not committed leaves no trace.
type copyingStore struct{ managementStore }

func (db *copyingStore) Get(context.Context, string) (control.Repository, error) {
	r := db.repo
	r.Jobs = append([]control.Job(nil), r.Jobs...)
	return r, nil
}

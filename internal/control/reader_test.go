package control

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
)

func readerSHA(i int) string {
	return strings.Repeat(string(rune('a'+i%6)), 39) + string(rune('0'+i%10))
}

var defaultLimits = ReaderLimits{RepositoryPerHour: 10, RepositoryActive: 10, UserActive: 5}

func limitScope(t *testing.T, err error) (string, int) {
	t.Helper()
	var ce *contract.Error
	if !errors.As(err, &ce) || ce.Code != "RATE_LIMITED" || ce.HTTPStatus != 429 {
		t.Fatalf("want RATE_LIMITED, got %v", err)
	}
	return ce.Detail["scope"], ce.RetryAfterSeconds
}

// New reader tasks are bounded per user and per repository; joining live
// work or replaying a key is never limited and never moves ManualQueuedAt.
func TestQueueReaderContentLimits(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	// Twelve groups: the queue admits 12 active jobs, above the reader limit.
	r := Repository{Name: "org/repo", Enabled: true, IndexMode: IndexModeMonorepo}
	for i := 0; i < 12; i++ {
		r.PathGroups = append(r.PathGroups, PathGroup{Name: string(rune('a' + i)), Paths: []string{string(rune('a' + i))}})
	}
	alice, bob := "sso:alice", "api-key:bob:k1"
	for i := 0; i < 5; i++ {
		j, result, err := r.QueueReaderContent(readerSHA(i), "", "key-alice-"+readerSHA(i), "d"+readerSHA(i), alice, now, defaultLimits)
		if err != nil || result != ReaderAccepted || j.Origin != OriginReader || j.RequestedBy != alice || !j.ContentOnly || j.Kind != "prepare" {
			t.Fatalf("task %d: %+v %s %v", i, j, result, err)
		}
	}
	if !r.ManualQueuedAt.IsZero() {
		t.Fatal("reader tasks moved the manager cooldown")
	}
	// The user's sixth concurrent task: user scope, 30 s.
	_, result, err := r.QueueReaderContent(readerSHA(5), "", "key-alice-6", "d6", alice, now, defaultLimits)
	if scope, wait := limitScope(t, err); result != ReaderLimited || scope != "user" || wait != 30 {
		t.Fatalf("user concurrency: %s %s %d", result, scope, wait)
	}
	// Tasks elsewhere count toward the same user.
	_, _, err = r.QueueReaderContent(readerSHA(6), "", "key-bob-1", "d7", bob, now, ReaderLimits{RepositoryPerHour: 10, RepositoryActive: 10, UserActive: 5, UserActiveElsewhere: 5})
	if scope, _ := limitScope(t, err); scope != "user" {
		t.Fatalf("elsewhere: %s", scope)
	}
	// The user's hourly rate (decided by the caller) is refused with its wait.
	_, _, err = r.QueueReaderContent(readerSHA(6), "", "key-bob-2", "d8", bob, now, ReaderLimits{RepositoryPerHour: 10, RepositoryActive: 10, UserActive: 5, UserRetryAfter: 90 * time.Second})
	if scope, wait := limitScope(t, err); scope != "user" || wait != 90 {
		t.Fatalf("user rate: %s %d", scope, wait)
	}
	// Joining a live task of another user and replaying a key are free.
	joined, result, err := r.QueueReaderContent(readerSHA(0), "", "key-bob-join", "d"+readerSHA(0), bob, now, ReaderLimits{UserRetryAfter: time.Hour})
	if err != nil || result != ReaderJoined || joined.RequestedBy != alice {
		t.Fatalf("join: %+v %s %v", joined, result, err)
	}
	replay, result, err := r.QueueReaderContent(readerSHA(1), "", "key-alice-"+readerSHA(1), "d"+readerSHA(1), alice, now, ReaderLimits{UserRetryAfter: time.Hour})
	if err != nil || result != ReaderJoined || replay.RequestedRevision != readerSHA(1) {
		t.Fatalf("replay: %+v %s %v", replay, result, err)
	}
	if _, _, err = r.QueueReaderContent(readerSHA(2), "", "key-alice-"+readerSHA(1), "other", alice, now, defaultLimits); errorCode(err) != "IDEMPOTENCY_CONFLICT" {
		t.Fatalf("key reuse: %v", err)
	}
	// The repository's concurrency: 10 queued or running reader tasks.
	for i := 0; i < 5; i++ {
		if _, _, err := r.QueueReaderContent(strings.Repeat("9", 39)+string(rune('0'+i)), "", "key-bob-c"+string(rune('0'+i)), "c"+string(rune('0'+i)), "sso:carol"+string(rune('0'+i)), now, defaultLimits); err != nil {
			t.Fatal(i, err)
		}
	}
	_, _, err = r.QueueReaderContent(strings.Repeat("8", 40), "", "key-dave-1", "e1", "sso:dave", now, ReaderLimits{RepositoryPerHour: 100, RepositoryActive: 10, UserActive: 5})
	if scope, wait := limitScope(t, err); scope != "repository" || wait != 30 {
		t.Fatalf("repository concurrency: %s %d", scope, wait)
	}
	// The repository's hourly rate: the tenth task an hour fills it; its
	// wait runs to when the oldest leaves the window.
	for i := range r.Jobs {
		r.Jobs[i].State = "succeeded"
	}
	_, _, err = r.QueueReaderContent(strings.Repeat("8", 40), "", "key-dave-2", "e2", "sso:dave", now.Add(10*time.Minute), defaultLimits)
	if scope, wait := limitScope(t, err); scope != "repository" || wait != 50*60 {
		t.Fatalf("repository rate: %s %d", scope, wait)
	}
	if _, result, err := r.QueueReaderContent(strings.Repeat("8", 40), "", "key-dave-3", "e3", "sso:dave", now.Add(time.Hour), defaultLimits); err != nil || result != ReaderAccepted {
		t.Fatalf("after the window: %s %v", result, err)
	}
	// A manager still queues new work at once: readers did not pace it.
	if _, err := r.QueueRequested("prepare", strings.Repeat("7", 40), "", "key-admin", "a", "sso:admin", now.Add(time.Hour)); err != nil {
		t.Fatalf("manager blocked by readers: %v", err)
	}
}

func errorCode(err error) string {
	var ce *contract.Error
	if errors.As(err, &ce) {
		return ce.Code
	}
	return ""
}

// A reader task is claimed after the repository's other manual work and is
// tried once: an expired lease fails it instead of queueing it again.
func TestReaderTasksRunLastAndOnce(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	r := Repository{Name: "org/repo", Enabled: true}
	reader, _, err := r.QueueReaderContent(readerSHA(1), "", "key-reader", "d1", "sso:bob", now, defaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := r.QueueContentRequested(readerSHA(2), "", "key-manager", "d2", "sso:alice", now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if manager.RequestedBy != "sso:alice" || manager.Origin != "" {
		t.Fatalf("manager job: %+v", manager)
	}
	first, ok := r.ClaimSource("w", SourceManual, now.Add(2*time.Second))
	if !ok || first.ID != manager.ID {
		t.Fatalf("claimed %+v before the manager job", first)
	}
	if err := r.Complete(first, "", now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	second, ok := r.ClaimSource("w", SourceManual, now.Add(4*time.Second))
	if !ok || second.ID != reader.ID || second.MaxAttempts() != 1 {
		t.Fatalf("reader claim: %+v %v", second, ok)
	}
	// The lease expires: no second attempt.
	if _, ok := r.ClaimSource("w2", SourceManual, now.Add(4*time.Second+LeaseDuration+time.Second)); ok {
		t.Fatal("a reader task was claimed again")
	}
	for _, j := range r.Jobs {
		if j.ID == reader.ID && (j.State != "failed" || j.Error != "RECOVERY_EXHAUSTED") {
			t.Fatalf("expired reader task: %+v", j)
		}
	}
}

// Failed fetches are remembered per commit for an hour, at most 256.
func TestFetchFailures(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	var r Repository
	r.RecordFetchFailure(readerSHA(1), "GIT_FETCH_FAILED", now)
	if f, ok := r.FetchFailed(readerSHA(1), now.Add(59*time.Minute)); !ok || f.Code != "GIT_FETCH_FAILED" {
		t.Fatalf("within the hour: %+v %v", f, ok)
	}
	if _, ok := r.FetchFailed(readerSHA(1), now.Add(time.Hour)); ok {
		t.Fatal("remembered past the hour")
	}
	r.RecordFetchFailure(readerSHA(1), "REVISION_NOT_FOUND", now.Add(time.Minute))
	if len(r.FetchFailures) != 1 || r.FetchFailures[0].Code != "REVISION_NOT_FOUND" {
		t.Fatalf("one entry per commit: %+v", r.FetchFailures)
	}
	for i := 0; i < 300; i++ {
		r.RecordFetchFailure(strings.Repeat("f", 36)+string(rune('a'+i/26%26))+string(rune('a'+i%26))+"00", "GIT_FETCH_FAILED", now.Add(2*time.Minute))
	}
	if len(r.FetchFailures) != 256 {
		t.Fatalf("bounded: %d", len(r.FetchFailures))
	}
	for i := 0; i < 300; i++ {
		r.AddPrepareAudit(PrepareAudit{Actor: "sso:a", Result: ReaderAccepted, At: now})
	}
	if len(r.PrepareAudit) != 256 {
		t.Fatalf("audit bounded: %d", len(r.PrepareAudit))
	}
}

// A manager's content preparation never joins a reader task: it gets its own
// task on the manager path. A reader may join a manager's task.
func TestManagersDoNotJoinReaderTasks(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	r := Repository{Name: "org/repo", Enabled: true}
	reader, _, err := r.QueueReaderContent(readerSHA(1), "", "key-reader", "d1", "sso:bob", now, defaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := r.QueueContentRequested(readerSHA(1), "", "key-manager", "d2", "sso:alice", now)
	if err != nil || manager.ID == reader.ID || manager.Origin != "" {
		t.Fatalf("manager joined the reader task: %+v %v", manager, err)
	}
	other, result, err := r.QueueReaderContent(readerSHA(2), "", "key-reader-2", "d3", "sso:carol", now, defaultLimits)
	if err != nil || result != ReaderAccepted {
		t.Fatal(other, err)
	}
	full, err := r.QueueRequested("prepare", readerSHA(3), "", "key-full", "d4", "sso:alice", now)
	if err != nil {
		t.Fatal(err)
	}
	joined, result, err := r.QueueReaderContent(readerSHA(3), "", "key-reader-3", "d5", "sso:carol", now, defaultLimits)
	if err != nil || result != ReaderJoined || joined.ID != full.ID {
		t.Fatalf("reader did not join the manager's task: %+v %s %v", joined, result, err)
	}
}

// Over the user's hourly rate a remembered failed fetch answers the limit.
func TestFetchFailureAfterUserRate(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	r := Repository{Name: "org/repo", Enabled: true}
	r.RecordFetchFailure(readerSHA(1), "GIT_FETCH_FAILED", now)
	if _, result, err := r.QueueReaderContent(readerSHA(1), "", "key-a", "d1", "sso:bob", now, ReaderLimits{RepositoryPerHour: 10, RepositoryActive: 10, UserActive: 5, UserRetryAfter: time.Minute}); result != ReaderLimited || errorCode(err) != "RATE_LIMITED" {
		t.Fatalf("over the rate: %s %v", result, err)
	}
	if _, result, err := r.QueueReaderContent(readerSHA(1), "", "key-b", "d1", "sso:bob", now, defaultLimits); result != ReaderFetchFailed || errorCode(err) != "GIT_FETCH_FAILED" {
		t.Fatalf("within the rate: %s %v", result, err)
	}
}

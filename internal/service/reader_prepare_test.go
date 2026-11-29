package service

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/identity"
)

// readerStore holds one writable repository and lists it.
type readerStore struct {
	Store
	repo   control.Repository
	writes int
	// gets counts reads; afterGet runs after each one (tests of races).
	gets     int
	afterGet func(*readerStore)
}

func (db *readerStore) Get(context.Context, string) (control.Repository, error) {
	r := db.repo
	db.gets++
	if db.afterGet != nil {
		db.afterGet(db)
	}
	return r, nil
}
func (db *readerStore) Replace(_ context.Context, r control.Repository, _ int64) error {
	db.writes++
	db.repo = r
	return nil
}
func (db *readerStore) List(_ context.Context, after string, _ int) ([]control.Repository, error) {
	if after != "" {
		return nil, nil
	}
	return []control.Repository{db.repo}, nil
}

func sha(c byte) string { return strings.Repeat(string(c), 40) }

func asUser(user string) context.Context {
	return identity.WithActor(context.Background(), "sso:"+user)
}

func fails(t *testing.T, err error, code string, status int) *contract.Error {
	t.Helper()
	var ce *contract.Error
	if !errors.As(err, &ce) || ce.Code != code || ce.HTTPStatus != status {
		t.Fatalf("want %s %d, got %v", code, status, err)
	}
	return ce
}

func captureLogs(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

func readerService(repo control.Repository) (*Service, *readerStore, *contract.ReaderPrepare) {
	db := &readerStore{repo: repo}
	settings := contract.DefaultReaderPrepare
	s := &Service{DB: db, metrics: Metrics{queue: make(chan observation, 256)}}
	s.UseReaderPrepare(func() contract.ReaderPrepare { return settings })
	return s, db, &settings
}

// Who may prepare: managers keep their path; signed-in readers may prepare
// content only; nobody else, and nobody while the setting is off.
func TestPrepareAccess(t *testing.T) {
	public := true
	repo := control.Repository{Name: "org/repo", Enabled: true, PublicRead: &public, CreatorID: "alice", Heads: map[string]string{}}
	s, _, settings := readerService(repo)
	settings.Enabled = false
	if _, err := s.PrepareAccess(asUser("bob"), "org/repo", true); errorCode(err) != "REPOSITORY_MANAGEMENT_DENIED" {
		t.Fatalf("off: %v", err)
	}
	if _, err := s.ReaderPrepareContent(asUser("bob"), "org/repo", sha('b'), "", ":prepare-content", "key-12345"); errorCode(err) != "REPOSITORY_MANAGEMENT_DENIED" {
		t.Fatalf("off, direct: %v", err)
	}
	settings.Enabled = true
	cases := []struct {
		name        string
		ctx         context.Context
		contentOnly bool
		access      string
		code        string
	}{
		{"reader content", asUser("bob"), true, PrepareReader, ""},
		{"reader full", asUser("bob"), false, "", "REPOSITORY_MANAGEMENT_DENIED"},
		{"manager content", asUser("alice"), true, PrepareManager, ""},
		{"manager full", asUser("alice"), false, PrepareManager, ""},
		{"administrator", identity.WithAdmin(asUser("root")), false, PrepareManager, ""},
		{"service credential", identity.WithAdmin(context.Background()), true, PrepareManager, ""},
		{"anonymous", identity.WithAnonymous(context.Background(), "anonymous:1"), true, "", "ACCESS_DENIED"},
		{"token outside scope", identity.WithScope(identity.WithActor(context.Background(), "api-key:bob:k1"), identity.Scope{Tags: []string{"other"}}), true, "", "REPOSITORY_OUTSIDE_TOKEN_SCOPE"},
		{"token in scope", identity.WithActor(context.Background(), "api-key:bob:k1"), true, PrepareReader, ""},
	}
	for _, c := range cases {
		access, err := s.PrepareAccess(c.ctx, "org/repo", c.contentOnly)
		if code := ""; err != nil {
			code = errorCode(err)
			if access != c.access || code != c.code {
				t.Errorf("%s: %q %v", c.name, access, err)
			}
		} else if access != c.access || c.code != "" {
			t.Errorf("%s: %q %v", c.name, access, err)
		}
	}
	// A token that leaves public repositories out cannot prepare this one.
	scoped := identity.WithScope(identity.WithActor(context.Background(), "api-key:bob:k2"), identity.Scope{ExcludePublic: true})
	if _, err := s.PrepareAccess(scoped, "org/repo", true); err == nil {
		t.Fatal("a reader prepared a repository outside the token scope")
	}
}

// Reader requests: ready and joined requests are free; new tasks use the
// rates; a remembered failed fetch answers its code and uses the user's rate;
// a share taken within the hour is refused at once.
func TestReaderPrepareContentRequests(t *testing.T) {
	logs := captureLogs(t)
	ready := sha('a')
	repo := control.Repository{Name: "org/repo", Enabled: true, CreatorID: "alice", Heads: map[string]string{"main": ready}, Policy: control.Policy{Branches: []string{"main"}, Count: 10}, Versions: []control.Version{{Commit: ready, Generation: 1}}}
	s, db, settings := readerService(repo)
	settings.UserPerHour = 2
	bob := asUser("bob")
	now := time.Now()

	job, err := s.ReaderPrepareContent(bob, "org/repo", ready, "", ":prepare-content", "key-ready-1")
	if err != nil || job.State != "succeeded" || job.Stage != "ready" || job.ID != "" || len(db.repo.Jobs) != 0 {
		t.Fatalf("ready: %+v %v", job, err)
	}
	if _, err := s.ReaderPrepareContent(bob, "org/repo", "main", "", ":prepare-content", "key-branch-1"); errorCode(err) != "READER_PREPARE_REQUIRES_SHA" {
		t.Fatalf("branch: %v", err)
	}
	if _, err := s.ReaderPrepareContent(bob, "org/repo", sha('b'), "nope", ":prepare-content", "key-group-1"); errorCode(err) != "UNKNOWN_PATH_GROUP" {
		t.Fatalf("group: %v", err)
	}
	job, err = s.ReaderPrepareContent(bob, "org/repo", sha('b'), "", ":prepare-content", "key-new-1")
	if err != nil || job.ID == "" || job.Origin != control.OriginReader || job.RequestedBy != "sso:bob" {
		t.Fatalf("accepted: %+v %v", job, err)
	}
	if !db.repo.ManualQueuedAt.IsZero() || len(db.repo.ReaderRequests) != 1 {
		t.Fatalf("pacing state: %v %v", db.repo.ManualQueuedAt, db.repo.ReaderRequests)
	}
	// Carol joins bob's task without using her rate.
	if joined, err := s.ReaderPrepareContent(asUser("carol"), "org/repo", sha('b'), "", ":prepare-content", "key-join-1"); err != nil || joined.ID != job.ID {
		t.Fatalf("join: %+v %v", joined, err)
	}
	if s.readerLimit.wait("carol", 1, now) != 0 {
		t.Fatal("joining used the rate")
	}
	// Joining another user's task does not show who asked.
	if joined, _ := s.ReaderPrepareContent(asUser("erin"), "org/repo", sha('b'), "", ":prepare-content", "key-join-2"); joined.RequestedBy != "" {
		t.Fatalf("join shows the requester: %+v", joined)
	}
	// A retried key is answered from the record without a write.
	writes := db.writes
	if replay, err := s.ReaderPrepareContent(bob, "org/repo", sha('b'), "", ":prepare-content", "key-new-1"); err != nil || replay.ID != job.ID || replay.RequestedBy != "sso:bob" || db.writes != writes {
		t.Fatalf("replay: %+v %v writes %d", replay, err, db.writes-writes)
	}
	// A commit whose fetch failed within the hour is not fetched again.
	db.repo.RecordFetchFailure(sha('c'), "GIT_FETCH_FAILED", time.Now().UTC())
	_, err = s.ReaderPrepareContent(bob, "org/repo", sha('c'), "", ":prepare-content", "key-failed-1")
	fails(t, err, "GIT_FETCH_FAILED", 503)
	// bob used his two tasks this hour (the new one and the failed fetch);
	// over the rate, a failed commit answers the limit, not its failure.
	for _, c := range []byte{'d', 'c'} {
		_, err = s.ReaderPrepareContent(bob, "org/repo", sha(c), "", ":prepare-content", "key-rate-"+string(c)+"-1")
		if ce := fails(t, err, "RATE_LIMITED", 429); ce.Detail["scope"] != "user" || ce.RetryAfterSeconds < 3500 {
			t.Fatalf("user rate: %+v", ce)
		}
	}
	// Ready answers and refusals write nothing.
	if db.writes != writes {
		t.Fatalf("refusals wrote %d times", db.writes-writes)
	}
	// The repository's reader share: one version, requested 10 minutes ago.
	settings.UserPerHour, settings.Snapshots = 50, 1
	db.repo.Versions = append(db.repo.Versions, control.Version{Commit: sha('e'), PreparedBy: control.PreparedByReader, ReaderAt: time.Now().UTC().Add(-10 * time.Minute)})
	_, err = s.ReaderPrepareContent(asUser("dave"), "org/repo", sha('f'), "", ":prepare-content", "key-full-1")
	if ce := fails(t, err, "READER_PREPARE_FULL", 409); ce.RetryAfterSeconds < 2900 || ce.RetryAfterSeconds > 3000 {
		t.Fatalf("share: %+v", ce)
	}
	db.repo.Versions[1].ReaderAt = time.Now().UTC().Add(-2 * time.Hour)
	if _, err := s.ReaderPrepareContent(asUser("dave"), "org/repo", sha('f'), "", ":prepare-content", "key-full-2"); err != nil {
		t.Fatalf("after the hour: %v", err)
	}
	// Every request is audited; the log names the actor and result.
	results := []string{}
	for _, a := range db.repo.PrepareAudit {
		if a.Mode != "content" || a.Origin != PrepareReader || a.Actor == "" {
			t.Fatalf("audit entry: %+v", a)
		}
		results = append(results, a.Result+"/"+a.Code)
	}
	// Only accepted and joined requests are written and audited.
	if got := strings.Join(results, ","); got != "accepted/,joined/,joined/,accepted/" {
		t.Fatalf("audit: %s", got)
	}
	for _, want := range []string{"msg=reader_prepare_requested actor=sso:bob repo=org/repo group=\"\" commit=" + ready + " result=ready", "result=limited code=RATE_LIMITED", "result=rejected code=READER_PREPARE_REQUIRES_SHA"} {
		if !strings.Contains(logs.String(), want) {
			t.Fatalf("log misses %q:\n%s", want, logs.String())
		}
	}
}

// The share takes room only from reader versions, oldest first, never from
// ordinary ones, and keeps reader versions requested within the hour.
func TestReaderRoom(t *testing.T) {
	now := time.Now().UTC()
	r := control.Repository{Name: "org/repo", Enabled: true, Heads: map[string]string{"main": sha('h')}}
	r.Versions = []control.Version{
		{Commit: sha('h'), ObservedAt: now.Add(-100 * time.Hour)},
		{Commit: sha('o'), ObservedAt: now.Add(-90 * time.Hour)},
		{Commit: sha('1'), PreparedBy: control.PreparedByReader, ReaderAt: now.Add(-3 * time.Hour)},
		{Commit: sha('2'), PreparedBy: control.PreparedByReader, ReaderAt: now.Add(-2 * time.Hour)},
	}
	drop, _, ok := readerRoom(r, "", 2, now)
	if !ok || len(drop) != 1 || !drop[sha('1')] {
		t.Fatalf("quota: %v %v", drop, ok)
	}
	if drop, _, ok = readerRoom(r, "", 3, now); !ok || len(drop) != 0 {
		t.Fatalf("room left: %v", drop)
	}
	r.Versions[2].ReaderAt = now.Add(-30 * time.Minute)
	r.Versions[3].ReaderAt = now.Add(-20 * time.Minute)
	if _, wait, ok := readerRoom(r, "", 2, now); ok || wait != 30*time.Minute {
		t.Fatalf("protection: %v %v", wait, ok)
	}
	// A full group with no reader version to release refuses.
	r.Versions = nil
	for i := 0; i < snapshotLimit; i++ {
		r.Versions = append(r.Versions, control.Version{Commit: strings.Repeat("0", 36) + string(rune('a'+i/676%26)) + string(rune('a'+i/26%26)) + string(rune('a'+i%26)) + "0"})
	}
	if _, _, ok := readerRoom(r, "", 50, now); ok {
		t.Fatal("an ordinary version was released for a reader")
	}
}

// Reader versions are kept for their own days, outside the Count window.
func TestReaderRetention(t *testing.T) {
	now := time.Now().UTC()
	r := control.Repository{Policy: control.Policy{Count: 1}}
	versions := []control.Version{
		{Commit: sha('n'), ObservedAt: now.Add(-time.Hour)},
		{Commit: sha('o'), ObservedAt: now.Add(-2 * time.Hour)},
		{Commit: sha('r'), ObservedAt: now, PreparedBy: control.PreparedByReader, ReaderAt: now.Add(-6 * 24 * time.Hour)},
		{Commit: sha('x'), ObservedAt: now, PreparedBy: control.PreparedByReader, ReaderAt: now.Add(-8 * 24 * time.Hour)},
	}
	got := []string{}
	for _, v := range retainedSnapshots(r, versions, nil, now, 7) {
		got = append(got, v.Commit[:1])
	}
	// The newest ordinary version stays (Count 1, not taken by the newer
	// reader versions); the 8-day-old reader version leaves.
	if strings.Join(got, "") != "rn" {
		t.Fatalf("retained %v", got)
	}
}

// At the low-water mark a reader task releases reader versions only: no
// index is dropped and no ordinary version leaves; if that is not enough it
// refuses with REPOSITORY_STORAGE_BUSY.
func TestReaderBudget(t *testing.T) {
	s, db, _, base, head := remoteFixture(t)
	ctx := context.Background()
	s.DB = writableReadStore{db}
	s.UseReaderPrepare(func() contract.ReaderPrepare { return contract.DefaultReaderPrepare })
	db.repo.Versions = []control.Version{{Commit: base, PreparedBy: control.PreparedByReader, ReaderAt: time.Now().UTC()}, {Commit: head, Generation: 1}}
	if err := s.readerBudget(ctx, "org/repo"); err != nil {
		t.Fatalf("below the mark: %v", err)
	}
	if len(db.repo.Versions) != 2 {
		t.Fatal("released below the mark")
	}
	db.repo.MaxStorageBytes = 1
	err := s.readerBudget(ctx, "org/repo")
	fails(t, err, "REPOSITORY_STORAGE_BUSY", 409)
	if len(db.repo.Versions) != 1 || db.repo.Versions[0].Commit != head || db.repo.Versions[0].Generation != 1 {
		t.Fatalf("versions after the reader budget: %+v", db.repo.Versions)
	}
	if e := db.repo.ReaderEviction; e == nil || e.Versions != 1 || e.Reason != "storage" {
		t.Fatalf("eviction record: %+v", e)
	}
}

// A reader task adds a reader version (no ManualQueuedAt, no index); a
// manager's preparation and a synchronization that observes the commit make
// it ordinary; a refused fetch is remembered.
func TestReaderVersionsMarkedAndCleared(t *testing.T) {
	remote := newGitRemote(t)
	remote.run("config", "uploadpack.allowAnySHA1InWant", "true")
	remote.run("commit", "-q", "--allow-empty", "-m", "one")
	c1 := strings.TrimSpace(remote.run("rev-parse", "HEAD"))
	remote.run("commit", "-q", "--allow-empty", "-m", "two")
	c2 := strings.TrimSpace(remote.run("rev-parse", "HEAD"))
	root := t.TempDir()
	git, err := gitstore.New(root)
	if err != nil {
		t.Fatal(err)
	}
	running := func(j control.Job) control.Job {
		j.State, j.Owner, j.Fence, j.LeaseUntil = "running", "w", 1, time.Now().Add(time.Hour)
		return j
	}
	syncJob := running(control.Job{ID: "sync-1", Kind: "sync"})
	db := &readerStore{repo: control.Repository{Name: "org/repo", Enabled: true, CodeHost: "https://fixture.example", Policy: control.Policy{Branches: []string{"main"}, Count: 10}, Jobs: []control.Job{syncJob}}}
	s := &Service{DB: db, Root: root, Git: git, Helper: "/bin/false", Token: "fixture-token", metrics: Metrics{queue: make(chan observation, 64)}}
	s.UseReaderPrepare(func() contract.ReaderPrepare { return contract.DefaultReaderPrepare })
	ctx := context.Background()
	if err := s.sync(ctx, db.repo, syncJob); err != nil {
		t.Fatal(err)
	}
	reader := running(control.Job{ID: "reader-1", Kind: "prepare", RequestedRevision: c1, ContentOnly: true, Origin: control.OriginReader, RequestedBy: "sso:bob"})
	db.repo.Jobs = append(db.repo.Jobs, reader)
	if err := s.prepareRevision(ctx, db.repo, reader); err != nil {
		t.Fatal(err)
	}
	v, ok := db.repo.Version(c1)
	if !ok || !v.IsReader() || v.ReaderAt.IsZero() || v.Generation != 0 || !db.repo.ManualQueuedAt.IsZero() {
		t.Fatalf("reader version: %+v %v", v, ok)
	}
	manager := running(control.Job{ID: "manager-1", Kind: "prepare", RequestedRevision: c1, ContentOnly: true, RequestedBy: "sso:alice"})
	db.repo.Jobs = append(db.repo.Jobs, manager)
	if err := s.prepareRevision(ctx, db.repo, manager); err != nil {
		t.Fatal(err)
	}
	if v, _ := db.repo.Version(c1); v.IsReader() {
		t.Fatal("a manager's preparation kept the reader mark")
	}
	// The branch head, marked as a reader version, is observed by sync.
	for i := range db.repo.Versions {
		if db.repo.Versions[i].Commit == c2 {
			db.repo.Versions[i].PreparedBy = control.PreparedByReader
		}
	}
	if err := s.sync(ctx, db.repo, syncJob); err != nil {
		t.Fatal(err)
	}
	if v, _ := db.repo.Version(c2); v.IsReader() {
		t.Fatal("synchronization kept the reader mark")
	}
	missing := strings.Repeat("d", 40)
	failing := running(control.Job{ID: "reader-2", Kind: "prepare", RequestedRevision: missing, ContentOnly: true, Origin: control.OriginReader, RequestedBy: "sso:bob"})
	db.repo.Jobs = append(db.repo.Jobs, failing)
	if err := s.prepareRevision(ctx, db.repo, failing); err == nil {
		t.Fatal("fetched a missing commit")
	}
	if f, ok := db.repo.FetchFailed(missing, time.Now().UTC()); !ok || f.Code == "" {
		t.Fatalf("failure not remembered: %+v", db.repo.FetchFailures)
	}
}

// The completion log carries content_only and origin; prepare_content is
// counted apart from query totals.
func TestReaderObservability(t *testing.T) {
	logs := captureLogs(t)
	logJobCompletion("org/repo", control.Job{ID: "j", Kind: "prepare", State: "succeeded", ContentOnly: true, Origin: control.OriginReader})
	if !strings.Contains(logs.String(), "content_only=true origin=reader") {
		t.Fatalf("completion log: %s", logs.String())
	}
	m := Metrics{}
	m.aggregate(observation{op: "prepare_content", revision: "reader/limited", finished: time.Now(), countOnly: true})
	for _, b := range m.buckets {
		if _, ok := b.ByOperation["prepare_content"]; ok || len(b.ByRepo) != 0 || b.ByRevision["prepare_content/reader/limited"].Requests != 1 {
			t.Fatalf("bucket: %+v", b)
		}
	}
}

// A ready commit's reader version is renewed only when its last request is
// older than readerTouch, so polling does not rewrite the repository.
func TestReaderReadyTouch(t *testing.T) {
	ready := sha('a')
	old := time.Now().UTC().Add(-time.Hour)
	repo := control.Repository{Name: "org/repo", Enabled: true, Heads: map[string]string{}, Versions: []control.Version{{Commit: ready, PreparedBy: control.PreparedByReader, ReaderAt: old}}}
	s, db, _ := readerService(repo)
	for i := 0; i < 3; i++ {
		if job, err := s.ReaderPrepareContent(asUser("bob"), "org/repo", ready, "", ":prepare-content", "key-ready-"+string(rune('a'+i))+"1234"); err != nil || job.Stage != "ready" {
			t.Fatal(job, err)
		}
	}
	if db.writes != 1 || !db.repo.Versions[0].ReaderAt.After(old) {
		t.Fatalf("writes %d, reader_at %v", db.writes, db.repo.Versions[0].ReaderAt)
	}
}

// A disabled or deleted repository answers REPOSITORY_DISABLED before any
// ready, replay or limit answer, and uses no rate.
func TestReaderPrepareDisabledRepository(t *testing.T) {
	ready := sha('a')
	for _, deleted := range []bool{false, true} {
		repo := control.Repository{Name: "org/repo", Enabled: deleted, Deleted: deleted, Heads: map[string]string{}, Versions: []control.Version{{Commit: ready, PreparedBy: control.PreparedByReader}}}
		repo.RecordFetchFailure(sha('c'), "GIT_FETCH_FAILED", time.Now().UTC())
		s, db, _ := readerService(repo)
		for _, commit := range []string{ready, sha('c'), sha('d')} {
			_, err := s.ReaderPrepareContent(asUser("bob"), "org/repo", commit, "", ":prepare-content", "key-off-"+commit[:4])
			fails(t, err, "REPOSITORY_DISABLED", 403)
		}
		if db.writes != 0 || s.readerLimit.wait("bob", 1, time.Now()) != 0 {
			t.Fatalf("deleted=%v: writes %d or rate used", deleted, db.writes)
		}
	}
}

// Live work seen in the record may finish before the update: the request is
// then answered ready, not queued again.
func TestReaderPrepareJoinRace(t *testing.T) {
	target := sha('b')
	live := control.Job{ID: "live", Kind: "prepare", RequestedRevision: target, ContentOnly: true, State: "running", Updated: time.Now().UTC()}
	repo := control.Repository{Name: "org/repo", Enabled: true, Heads: map[string]string{}, Jobs: []control.Job{live}}
	s, db, _ := readerService(repo)
	db.afterGet = func(db *readerStore) {
		if db.gets == 1 {
			// The live task finishes right after the first read.
			db.repo.Jobs[0].State = "succeeded"
			db.repo.Versions = []control.Version{{Commit: target}}
		}
	}
	job, err := s.ReaderPrepareContent(asUser("bob"), "org/repo", target, "", ":prepare-content", "key-race-1")
	if err != nil || job.Stage != "ready" || len(db.repo.Jobs) != 1 || db.writes != 0 {
		t.Fatalf("race: %+v %v jobs %d writes %d", job, err, len(db.repo.Jobs), db.writes)
	}
	// The live task failed instead: the request queues new work after
	// counting the user's tasks elsewhere.
	db.repo = control.Repository{Name: "org/repo", Enabled: true, Heads: map[string]string{}, Jobs: []control.Job{live}}
	db.gets, db.afterGet = 0, func(db *readerStore) {
		if db.gets == 1 {
			db.repo.Jobs[0].State = "failed"
		}
	}
	job, err = s.ReaderPrepareContent(asUser("bob"), "org/repo", target, "", ":prepare-content", "key-race-2")
	if err != nil || job.ID == "live" || job.Origin != control.OriginReader || len(db.repo.Jobs) != 2 {
		t.Fatalf("after a failed live task: %+v %v", job, err)
	}
}

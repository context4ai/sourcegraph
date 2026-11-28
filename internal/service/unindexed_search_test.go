package service

import (
	"context"
	"encoding/base64"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
	"github.com/context4ai/sourcegraph/internal/unindexed"
	"github.com/context4ai/sourcegraph/internal/zoektclient"
)

// unindexedFixture is a full-mode repository synchronized at one commit
// that has no index yet.
func unindexedFixture(t *testing.T, files map[string]string) (*Service, *readManyStore, string, string) {
	t.Helper()
	s, db, path, sha := readManyFixture(t, files)
	r := db.repo
	r.Versions = []control.Version{{Commit: sha}}
	db.repo = r
	return s, db, path, sha
}

func signedIn() context.Context {
	return identity.WithActor(context.Background(), "sso:u1")
}

func unindexedFiles(t *testing.T, out any) (map[string]any, []map[string]any) {
	t.Helper()
	body := out.(map[string]any)
	meta := body["Meta"].(map[string]any)
	var files []map[string]any
	for _, f := range body["Result"].(map[string]any)["Files"].([]any) {
		files = append(files, f.(map[string]any))
	}
	return meta, files
}

func firstLine(t *testing.T, f map[string]any) string {
	t.Helper()
	lines := f["LineMatches"].([]any)
	data, err := base64.StdEncoding.DecodeString(lines[0].(map[string]any)["Line"].(string))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestUnindexedSearchFullRepositoryWithoutIndex(t *testing.T) {
	s, _, _, sha := unindexedFixture(t, map[string]string{"src/a.go": "package a\nfunc Needle() {}\n", "src/b.go": "package a\n", "README": "Needle docs\n"})
	// Anonymous callers of a public repository get the same answer.
	ctx := identity.WithAnonymous(context.Background(), "anonymous:1.2.3.4")
	out, err := s.Search(ctx, "org/repo", contract.SearchRequest{Pattern: "Needle", Paths: []string{"src"}})
	if err != nil {
		t.Fatal(err)
	}
	meta, files := unindexedFiles(t, out)
	if meta["Unindexed"] != true || meta["Commit"] != sha || meta["StopReason"] != "complete" || meta["Partial"] != false || meta["Status"] != "ok" {
		t.Fatalf("meta: %+v", meta)
	}
	if len(files) != 1 || files[0]["FileName"] != "src/a.go" || files[0]["Repository"] != "org/repo" || files[0]["Version"] != sha || firstLine(t, files[0]) != "func Needle() {}\n" {
		t.Fatalf("files: %+v", files)
	}
	if meta["Coverage"].(map[string]any)["Symlinks"] != "not_followed" {
		t.Fatalf("coverage: %+v", meta["Coverage"])
	}
	// output=files: paths only.
	out, err = s.Search(ctx, "org/repo", contract.SearchRequest{Pattern: "Needle", Output: "files"})
	if err != nil {
		t.Fatal(err)
	}
	meta, files = unindexedFiles(t, out)
	if len(files) != 2 || meta["FilesOnly"] != true || files[0]["LineMatches"] != nil {
		t.Fatalf("files only: %+v %+v", meta, files)
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && (s[:len(sub)] == sub || contains(s[1:], sub)))
}

// The scan validates like indexed search: the same refusals, no new ones.
func TestUnindexedSearchKeepsIndexedRefusals(t *testing.T) {
	s, _, _, _ := unindexedFixture(t, map[string]string{"a": "x\n"})
	for _, c := range []struct {
		req  contract.SearchRequest
		code string
	}{
		{contract.SearchRequest{Pattern: "("}, "INVALID_PATTERN"},
		{contract.SearchRequest{Pattern: "x", Output: "lines"}, "INVALID_OUTPUT"},
		{contract.SearchRequest{Pattern: "x", Paths: []string{"../a"}}, "INVALID_PATHS"},
	} {
		if _, err := s.Search(signedIn(), "org/repo", c.req); code(err) != c.code {
			t.Fatalf("%+v: %v", c.req, err)
		}
	}
}

func asError(err error, target **contract.Error) bool {
	ce, ok := err.(*contract.Error)
	*target = ce
	return ok
}

// A branch request scans the newest synchronized head (no ready-head
// fallback); a monorepo group is scanned once its contents are local.
func TestUnindexedSearchMonorepoContentReadiness(t *testing.T) {
	s, old, next := monorepoAtNext(t)
	db := s.DB.(*readManyStore)
	ctx := signedIn()
	// An exact commit has no ready head to fall back to.
	req := contract.SearchRequest{Revision: next, Pattern: "new|added"}
	_, err := s.Search(ctx, "org/repo", req)
	var ce *contract.Error
	if !asError(err, &ce) || ce.Code != "REVISION_NOT_SEARCHABLE" || ce.HTTPStatus != 409 || !contains(ce.Message, "main = "+old) || !contains(ce.Message, "CONTENT_NOT_READY") {
		t.Fatalf("group not hydrated at next: %v", err)
	}
	r := db.repo
	scope := r.Scopes["a"]
	scope.Versions[0].ContentReady = true
	r.Scopes["a"] = scope
	db.repo = r
	out, err := s.Search(ctx, "org/repo", req)
	if err != nil {
		t.Fatal(err)
	}
	meta, files := unindexedFiles(t, out)
	if meta["Commit"] != next || meta["ServedHead"] != nil || len(files) != 2 {
		t.Fatalf("newest head: %+v %+v", meta, files)
	}
	// Records from before ContentReady: an indexed version counts as local.
	out, err = s.searchUnindexed(ctx, "org/repo", contract.SearchRequest{Revision: old}, zoektclient.Pattern{Text: "old"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if meta, files = unindexedFiles(t, out); meta["Commit"] != old || len(files) != 1 {
		t.Fatalf("old: %+v %+v", meta, files)
	}
}

func TestUnindexedSearchUncoveredGroups(t *testing.T) {
	s, _, next := monorepoAtNext(t)
	db := s.DB.(*readManyStore)
	r := db.repo
	r.PathGroups = append(r.PathGroups, control.PathGroup{Name: "b", Paths: []string{"b"}}, control.PathGroup{Name: "c", Paths: []string{"c"}})
	scope := r.Scopes["a"]
	scope.Versions[0].ContentReady = true
	r.Scopes["a"] = scope
	// c synchronized next but its contents are not local; b never synchronized it.
	r.Scopes["c"] = control.ScopeState{Heads: map[string]string{"main": next}, Versions: []control.Version{{Commit: next}}}
	db.repo = r
	ctx := signedIn()
	out, err := s.Search(ctx, "org/repo", contract.SearchRequest{Revision: next, Pattern: "new"})
	if err != nil {
		t.Fatal(err)
	}
	meta, _ := unindexedFiles(t, out)
	uncovered := meta["UncoveredGroups"].([]any)
	if meta["Partial"] != true || meta["Status"] != "partial" || len(uncovered) != 2 || uncovered[0] != "b" || uncovered[1] != "c" {
		t.Fatalf("partial: %+v", meta)
	}
	if _, err = s.Search(ctx, "org/repo", contract.SearchRequest{Revision: next, Pattern: "x", Paths: []string{"b"}}); code(err) != "REVISION_NOT_SEARCHABLE" || !contains(err.Error(), "SCOPE_NOT_READY") {
		t.Fatalf("only unsynchronized groups: %v", err)
	}
	if _, err = s.Search(ctx, "org/repo", contract.SearchRequest{Revision: next, Pattern: "x", Paths: []string{"c"}}); code(err) != "REVISION_NOT_SEARCHABLE" || !contains(err.Error(), "CONTENT_NOT_READY") {
		t.Fatalf("only unready groups: %v", err)
	}
	if _, err = s.Search(ctx, "org/repo", contract.SearchRequest{Revision: next, Pattern: "x", Paths: []string{"zzz"}}); code(err) != "PATH_NOT_REGISTERED" {
		t.Fatalf("unregistered path: %v", err)
	}
}

// The scan holds no service lock: writers (job records, maintenance) proceed
// while it runs.
func TestUnindexedSearchDoesNotHoldServiceLock(t *testing.T) {
	s, _, _, _ := unindexedFixture(t, map[string]string{"a": "x\n"})
	locked := make(chan time.Duration, 1)
	s.unindexedScan = func(ctx context.Context, req unindexed.Request) (unindexed.Result, error) {
		start := time.Now()
		s.mu.Lock()
		s.mu.Unlock()
		locked <- time.Since(start)
		return unindexed.Result{Stats: unindexed.Stats{StopReason: "complete"}}, nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.Search(signedIn(), "org/repo", contract.SearchRequest{Pattern: "x"})
		done <- err
	}()
	select {
	case d := <-locked:
		if d > time.Second {
			t.Fatalf("write lock waited %v", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("scan blocked the service write lock")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The real isolated worker stops at its deadline with a partial answer.
func TestUnindexedSearchStopsAtRequestDeadline(t *testing.T) {
	files := map[string]string{}
	for i := 0; i < 200; i++ {
		files["f"+string(rune('a'+i%26))+string(rune('a'+i/26))] = "x\n" + string(rune(i))
	}
	s, _, _, _ := unindexedFixture(t, files)
	var seen time.Time
	s.unindexedScan = func(ctx context.Context, req unindexed.Request) (unindexed.Result, error) {
		seen = req.Deadline
		return unindexed.RunIsolated(ctx, req)
	}
	ctx, cancel := context.WithTimeout(signedIn(), 30*time.Second)
	defer cancel()
	if _, err := s.Search(ctx, "org/repo", contract.SearchRequest{Pattern: "x"}); err != nil {
		t.Fatal(err)
	}
	if d := time.Until(seen); d > unindexedScanBudget || d < unindexedScanBudget-5*time.Second {
		t.Fatalf("scan budget: %v", d)
	}
	short, cancel2 := context.WithTimeout(signedIn(), 2500*time.Millisecond)
	defer cancel2()
	if _, err := s.Search(short, "org/repo", contract.SearchRequest{Pattern: "x"}); err != nil {
		t.Fatal(err)
	}
	if d := time.Until(seen); d > time.Second {
		t.Fatalf("deadline reserve not kept: %v", d)
	}
}

func TestUnindexedSearchDeletedRepository(t *testing.T) {
	s, _, path, _ := unindexedFixture(t, map[string]string{"a": "x\n"})
	s.unindexedScan = func(ctx context.Context, req unindexed.Request) (unindexed.Result, error) {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
		return unindexed.RunIsolated(ctx, req)
	}
	_, err := s.Search(signedIn(), "org/repo", contract.SearchRequest{Pattern: "x"})
	var ce *contract.Error
	if !asError(err, &ce) || ce.Code != "REPOSITORY_UNAVAILABLE" || !ce.Warning {
		t.Fatalf("deleted meanwhile: %v", err)
	}
}

func TestUnindexedGateLimits(t *testing.T) {
	now := time.Unix(1000, 0)
	var mu sync.Mutex
	g := &unindexedGate{wait: 200 * time.Millisecond, now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now }}
	ctx := context.Background()
	r1, _, err := g.acquire(ctx, "org/a", "u1")
	if err != nil {
		t.Fatal(err)
	}
	// Same repository, or same caller: queued, then busy after the wait.
	for _, c := range [][2]string{{"org/a", "u2"}, {"org/b", "u1"}} {
		start := time.Now()
		_, _, err = g.acquire(ctx, c[0], c[1])
		var ce *contract.Error
		if !asError(err, &ce) || ce.Code != "SEARCH_BUSY" || !ce.Warning || ce.RetryAfterSeconds <= 0 && g.wait >= time.Second || time.Since(start) < 150*time.Millisecond {
			t.Fatalf("%v: %v", c, err)
		}
	}
	r2, _, err := g.acquire(ctx, "org/b", "u2")
	if err != nil {
		t.Fatal(err)
	}
	// Two slots per instance: a third scan waits for a release.
	go func() { time.Sleep(50 * time.Millisecond); r1() }()
	r3, waited, err := g.acquire(ctx, "org/c", "u3")
	if err != nil || waited < 40*time.Millisecond {
		t.Fatalf("queued slot: %v %v", waited, err)
	}
	// Both slots are taken: four requests queue, a fifth is refused at once.
	var queued sync.WaitGroup
	for i := 0; i < unindexedQueue; i++ {
		queued.Add(1)
		go func(i int) {
			defer queued.Done()
			if release, _, err := g.acquire(ctx, "org/q"+string(rune('a'+i)), "q"+string(rune('a'+i))); err == nil {
				release()
			}
		}(i)
	}
	waitFor(t, func() bool { g.mu.Lock(); defer g.mu.Unlock(); return g.waiting == unindexedQueue })
	start := time.Now()
	if _, _, err = g.acquire(ctx, "org/d", "u4"); code(err) != "SEARCH_BUSY" || time.Since(start) > 50*time.Millisecond {
		t.Fatalf("full queue: %v", err)
	}
	r2()
	r3()
	queued.Wait()
	g.mu.Lock()
	if g.waiting != 0 || g.running != 0 {
		t.Fatalf("gate state after queue: waiting %d running %d", g.waiting, g.running)
	}
	g.mu.Unlock()
	// Six starts per caller per minute, not split by instance count.
	for i := 0; i < 5; i++ {
		release, _, err := g.acquire(ctx, "org/e", "u1")
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
		release()
	}
	_, _, err = g.acquire(ctx, "org/e", "u1")
	var ce *contract.Error
	if !asError(err, &ce) || ce.Code != "SEARCH_BUSY" || ce.HTTPStatus != 503 || !ce.Warning || ce.RetryAfterSeconds <= 0 {
		t.Fatalf("rate: %v", err)
	}
	if release, _, err := g.acquire(ctx, "org/e", "u2"); err != nil {
		t.Fatalf("other caller: %v", err)
	} else {
		release()
	}
	mu.Lock()
	now = now.Add(time.Minute)
	mu.Unlock()
	if release, _, err := g.acquire(ctx, "org/e", "u1"); err != nil {
		t.Fatalf("after a minute: %v", err)
	} else {
		release()
	}
}

type contentReadyStore struct {
	readManyStore
}

func (db *contentReadyStore) Replace(_ context.Context, r control.Repository, _ int64) error {
	db.repo = r
	return nil
}

func TestContentReadyRecordedAndClearedOnStorageChange(t *testing.T) {
	s, old, next := monorepoAtNext(t)
	db := &contentReadyStore{readManyStore: *s.DB.(*readManyStore)}
	s.DB = db
	now := time.Now()
	j := control.Job{ID: "j1", Group: "a", Commit: next, State: "running", Owner: "w", Fence: 1, LeaseUntil: now.Add(time.Hour)}
	r := db.repo
	r.Enabled = true
	r.Jobs = []control.Job{j}
	db.repo = r
	if err := s.markContentReady(context.Background(), "org/repo", j); err != nil {
		t.Fatal(err)
	}
	if v, _ := db.repo.ScopedVersion("a", next); !v.ContentReady {
		t.Fatalf("not recorded: %+v", v)
	}
	if v, _ := db.repo.ScopedVersion("a", old); v.ContentReady {
		t.Fatalf("other version marked: %+v", v)
	}
	// A storage change invalidates local contents with the indexes.
	r = db.repo
	r.StorageID = "elsewhere"
	s.storage.current.Store(&StorageSettings{ID: "here"})
	marked := s.markStorage(r)
	if v, _ := marked.ScopedVersion("a", next); v.ContentReady || !marked.StorageMissing {
		t.Fatalf("storage change kept ContentReady: %+v", v)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Requests queued together are rate checked again when they would start.
func TestUnindexedGateRateCheckedAfterQueue(t *testing.T) {
	g := &unindexedGate{wait: 2 * time.Second}
	ctx := context.Background()
	for i := 0; i < unindexedPerMin-1; i++ {
		release, _, err := g.acquire(ctx, "org/a", "u1")
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	hold, _, err := g.acquire(ctx, "org/x", "u2")
	if err != nil {
		t.Fatal(err)
	}
	_ = hold
	other, _, err := g.acquire(ctx, "org/y", "u3")
	if err != nil {
		t.Fatal(err)
	}
	// Both slots taken: three requests of u1 queue, each passed the rate check.
	results := make(chan error, 3)
	for i := 0; i < 3; i++ {
		go func() {
			release, _, err := g.acquire(ctx, "org/a", "u1")
			if err == nil {
				time.Sleep(20 * time.Millisecond)
				release()
			}
			results <- err
		}()
	}
	waitFor(t, func() bool { g.mu.Lock(); defer g.mu.Unlock(); return g.waiting == 3 })
	hold()
	other()
	started, busy := 0, 0
	for i := 0; i < 3; i++ {
		switch err := <-results; code(err) {
		case "":
			started++
		case "SEARCH_BUSY":
			busy++
		default:
			t.Fatalf("unexpected: %v", err)
		}
	}
	if started != 1 || busy != 2 {
		t.Fatalf("started %d, busy %d: the rate limit was exceeded", started, busy)
	}
}

func TestUnindexedGateCancelAndPrune(t *testing.T) {
	now := time.Unix(1000, 0)
	var mu sync.Mutex
	g := &unindexedGate{wait: 2 * time.Second, now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now }}
	release, _, err := g.acquire(context.Background(), "org/a", "u1")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, _, err := g.acquire(ctx, "org/a", "u2"); done <- err }()
	waitFor(t, func() bool { g.mu.Lock(); defer g.mu.Unlock(); return g.waiting == 1 })
	cancel()
	if err := <-done; err != context.Canceled {
		t.Fatalf("canceled while queued: %v", err)
	}
	release()
	g.mu.Lock()
	if g.waiting != 0 || g.running != 0 {
		t.Fatalf("after cancel: waiting %d running %d", g.waiting, g.running)
	}
	g.mu.Unlock()
	for i := 0; i < 50; i++ {
		r, _, err := g.acquire(context.Background(), "org/a", "anonymous:"+string(rune('A'+i)))
		if err != nil {
			t.Fatal(err)
		}
		r()
	}
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	r, _, err := g.acquire(context.Background(), "org/a", "u9")
	if err != nil {
		t.Fatal(err)
	}
	r()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.starts) != 1 {
		t.Fatalf("idle callers kept: %d", len(g.starts))
	}
}

func TestUnindexedSearchCountedApart(t *testing.T) {
	s, _, _, _ := unindexedFixture(t, map[string]string{"a": "x\n"})
	if _, err := s.Search(signedIn(), "org/repo", contract.SearchRequest{Pattern: "x"}); err != nil {
		t.Fatal(err)
	}
	select {
	case o := <-s.metrics.queue:
		if o.op != "search_unindexed" || o.failed {
			t.Fatalf("observation: %+v", o)
		}
	default:
		t.Fatal("no observation")
	}
	select {
	case o := <-s.metrics.queue:
		t.Fatalf("counted twice: %+v", o)
	default:
	}
}

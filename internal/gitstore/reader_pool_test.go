package gitstore

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
)

// poolFixture is linkFixture plus files the pool treats specially, an
// annotated tag, and a pooled copy of the store.
func poolFixture(t *testing.T) (plain, pooled *Store, commit, tag string) {
	t.Helper()
	s, _ := linkFixture(t)
	bare := mustRepoPath(t, s)
	work := t.TempDir()
	gitRun(t, work, "clone", "-q", bare, ".")
	write := func(name string, body []byte, mode os.FileMode) {
		p := filepath.Join(work, name)
		os.MkdirAll(filepath.Dir(p), 0700)
		if err := os.WriteFile(p, body, mode); err != nil {
			t.Fatal(err)
		}
	}
	line := strings.Repeat("x", 99) + "\n"
	write("tool.sh", []byte("#!/bin/sh\necho hi\n"), 0755)
	write("empty.txt", nil, 0644)
	write("under.txt", []byte(strings.Repeat(line, readerMaxBlob/100-1)), 0644)
	write("over.txt", []byte(strings.Repeat(line, readerMaxBlob/100+1)), 0644)
	write("mid.txt", []byte(strings.Repeat(line, 6000)), 0644)
	write("small.txt", []byte(strings.Repeat(line, 2000)), 0644)
	write("sp ace/file name.txt", []byte("spaced\n"), 0644)
	write("latin1.txt", []byte("caf\xe9\n"), 0644)
	write("crlf.txt", []byte("a\r\nb\r\n"), 0644)
	write("noeol.txt", []byte("last"), 0644)
	gitRun(t, work, "add", ".")
	gitRun(t, work, "-c", "user.name=t", "-c", "user.email=t@e", "commit", "-qm", "pool fixture")
	gitRun(t, work, "-c", "user.name=t", "-c", "user.email=t@e", "tag", "-a", "v1", "-m", "tag")
	gitRun(t, work, "push", "-q", bare, "HEAD:refs/heads/pool", "refs/tags/v1")
	commit = gitRun(t, work, "rev-parse", "HEAD")
	tag = gitRun(t, work, "rev-parse", "v1")
	pooled = s.WithReaderPool()
	t.Cleanup(pooled.CloseReaders)
	return s, pooled, commit, tag
}

type readCase struct {
	path       string
	start, end int
}

func readCases() []readCase {
	paths := []string{"docs/a.md", "docs/介绍 文档.md", "a/b/file", "..notes", "docs/data.bin", "alias", "dir-link/file", "complex", "bad", "outside", "absolute", "gitmeta", "loop-a", "module", "submodule-link", "docs", "missing.txt", "docs/missing", "chain0", "valid", "中文链接", "tool.sh", "empty.txt", "under.txt", "over.txt", "mid.txt", "small.txt", "sp ace/file name.txt", "latin1.txt", "crlf.txt", "noeol.txt", "context/view/a.md", "docs/ancestor/x"}
	var out []readCase
	for _, p := range paths {
		out = append(out, readCase{p, 1, 500}, readCase{p, 2, 3}, readCase{p, 1999, 2100}, readCase{p, 9000, 9001})
	}
	return out
}

func errCode(err error) string {
	if err == nil {
		return ""
	}
	var ce *contract.Error
	if errors.As(err, &ce) {
		return ce.Code
	}
	return err.Error()
}

func same(t *testing.T, what string, a, b any, ea, eb error) {
	t.Helper()
	if errCode(ea) != errCode(eb) {
		t.Errorf("%s: errors differ: one-shot %v, pooled %v", what, ea, eb)
		return
	}
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if string(ja) != string(jb) {
		t.Errorf("%s: results differ:\none-shot %s\npooled   %s", what, ja, jb)
	}
}

// Every read, batch read, listing and plugin read gives the same result and
// error with and without the pool.
func TestReaderPoolMatchesOneShotReads(t *testing.T) {
	plain, pooled, commit, tag := poolFixture(t)
	ctx := context.Background()
	for _, rev := range []string{commit, tag, strings.Repeat("0", 40)} {
		for _, c := range readCases() {
			a, ea := plain.Read(ctx, "org/repo", rev, c.path, c.start, c.end)
			b, eb := pooled.Read(ctx, "org/repo", rev, c.path, c.start, c.end)
			same(t, fmt.Sprintf("read %s %s %d-%d", rev[:7], c.path, c.start, c.end), a, b, ea, eb)
		}
		ra, ea := plain.OpenReader(ctx, "org/repo", rev)
		rb, eb := pooled.OpenReader(ctx, "org/repo", rev)
		if errCode(ea) != errCode(eb) {
			t.Fatalf("open reader %s: %v / %v", rev[:7], ea, eb)
		}
		if ea == nil {
			for _, c := range readCases() {
				for _, budget := range []int{MaxReadBytes, 150, 1} {
					a, ea := ra.Read(ctx, c.path, c.start, c.end, budget)
					b, eb := rb.Read(ctx, c.path, c.start, c.end, budget)
					same(t, fmt.Sprintf("batch %s %s %d-%d budget %d", rev[:7], c.path, c.start, c.end, budget), a, b, ea, eb)
				}
			}
		}
		for _, dir := range []string{"", "docs", "a/b", "context/view", "dir-link", "alias", "missing", "docs/a.md", "module", "sp ace"} {
			a, ea := plain.List(ctx, "org/repo", rev, dir, 1000, "")
			b, eb := pooled.List(ctx, "org/repo", rev, dir, 1000, "")
			same(t, fmt.Sprintf("list %s %q", rev[:7], dir), a, b, ea, eb)
			a, ea = plain.List(ctx, "org/repo", rev, dir, 2, "")
			b, eb = pooled.List(ctx, "org/repo", rev, dir, 2, "")
			same(t, fmt.Sprintf("list page %s %q", rev[:7], dir), a, b, ea, eb)
		}
		for _, c := range readCases() {
			for _, limit := range []int{1 << 20, 10, 2 << 20} {
				a, ea := plain.ReadBlobPath(ctx, "org/repo", rev, c.path, limit)
				b, eb := pooled.ReadBlobPath(ctx, "org/repo", rev, c.path, limit)
				same(t, fmt.Sprintf("blob %s %s %d", rev[:7], c.path, limit), a, b, ea, eb)
			}
		}
	}
}

// A blob missing from the object store (a partial clone's unhydrated file)
// keeps the one-shot error.
func TestReaderPoolKeepsUnhydratedErrors(t *testing.T) {
	plain, pooled, commit, _ := poolFixture(t)
	ctx := context.Background()
	dir := mustRepoPath(t, plain)
	gitRun(t, dir, "repack", "-q", "-a", "-d")
	entry, err := plain.treeEntry(ctx, dir, commit, "small.txt")
	if err != nil {
		t.Fatal(err)
	}
	// Move the blob out: unpack everything else loose.
	packs, _ := filepath.Glob(filepath.Join(dir, "objects", "pack", "*.pack"))
	tmp := t.TempDir()
	for _, p := range packs {
		base := strings.TrimSuffix(p, ".pack")
		for _, ext := range []string{".pack", ".idx", ".rev"} {
			os.Rename(base+ext, filepath.Join(tmp, filepath.Base(base)+ext))
		}
		data, _ := os.ReadFile(filepath.Join(tmp, filepath.Base(p)))
		c := plain.command(ctx, dir, "unpack-objects", "-q")
		c.Stdin = strings.NewReader(string(data))
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("unpack: %v %s", err, out)
		}
	}
	if err = os.Remove(filepath.Join(dir, "objects", entry.BlobOID[:2], entry.BlobOID[2:])); err != nil {
		t.Fatal(err)
	}
	a, ea := plain.Read(ctx, "org/repo", commit, "small.txt", 1, 2)
	b, eb := pooled.Read(ctx, "org/repo", commit, "small.txt", 1, 2)
	same(t, "unhydrated read", a, b, ea, eb)
	if errCode(ea) == "" {
		t.Fatal("fixture still has the blob")
	}
	la, ea := plain.List(ctx, "org/repo", commit, "", 1000, "")
	lb, eb := pooled.List(ctx, "org/repo", commit, "", 1000, "")
	same(t, "unhydrated list", la, lb, ea, eb)
}

// Steady-state reads start no further processes; the per-directory limit
// holds under concurrency.
func TestReaderPoolReusesProcessesUnderConcurrency(t *testing.T) {
	plain, pooled, commit, _ := poolFixture(t)
	ctx := context.Background()
	want, err := plain.Read(ctx, "org/repo", commit, "small.txt", 10, 20)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 200)
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := pooled.Read(ctx, "org/repo", commit, "small.txt", 10, 20)
			if err == nil && got.Content != want.Content {
				err = fmt.Errorf("content differs")
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	st, _ := pooled.ReaderStats()
	if st.Processes > readerPerDir || st.Started > uint64(readerPerDir) || st.Fallbacks != 0 || st.Discarded != 0 {
		t.Fatalf("stats after 200 reads: %+v", st)
	}
	before := st.Started
	for i := 0; i < 20; i++ {
		if _, err := pooled.Read(ctx, "org/repo", commit, "docs/a.md", 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	if st, _ = pooled.ReaderStats(); st.Started != before {
		t.Fatalf("sequential reads started processes: %+v", st)
	}
}

// An early stop drains the rest of the object (at most 1 MiB) and keeps the
// process; the answers stay correct.
func TestReaderPoolEarlyStopDrainsAndKeeps(t *testing.T) {
	plain, pooled, commit, _ := poolFixture(t)
	ctx := context.Background()
	for _, path := range []string{"small.txt", "mid.txt", "under.txt"} {
		before, _ := pooled.ReaderStats()
		a, ea := plain.Read(ctx, "org/repo", commit, path, 1, 1)
		b, eb := pooled.Read(ctx, "org/repo", commit, path, 1, 1)
		same(t, path, a, b, ea, eb)
		after, _ := pooled.ReaderStats()
		if after.Discarded != before.Discarded || after.Fallbacks != before.Fallbacks || after.Started != 1 {
			t.Fatalf("%s: before %+v after %+v", path, before, after)
		}
	}
	a, _ := plain.Read(ctx, "org/repo", commit, "docs/a.md", 1, 2)
	b, err := pooled.Read(ctx, "org/repo", commit, "docs/a.md", 1, 2)
	if err != nil || a.Content != b.Content {
		t.Fatalf("after drain: %v %q", err, b.Content)
	}
}

// Killed, canceled and closed processes never leak into later answers.
func TestReaderPoolFaults(t *testing.T) {
	plain, pooled, commit, _ := poolFixture(t)
	ctx := context.Background()
	want, _ := plain.Read(ctx, "org/repo", commit, "docs/a.md", 1, 2)
	read := func() {
		t.Helper()
		got, err := pooled.Read(ctx, "org/repo", commit, "docs/a.md", 1, 2)
		if err != nil || got.Content != want.Content {
			t.Fatalf("read: %v %q", err, got.Content)
		}
	}
	read()
	// Idle process killed from outside.
	pooled.readers.mu.Lock()
	for _, d := range pooled.readers.dirs {
		for _, p := range d.idle {
			p.kill()
		}
	}
	pooled.readers.mu.Unlock()
	read()
	// A canceled request returns its cancellation and discards the process.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := pooled.Read(canceled, "org/repo", commit, "docs/a.md", 1, 2); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
	read()
	// Closing a repository's readers, then the pool.
	pooled.CloseRepositoryReaders("org/repo")
	if st, _ := pooled.ReaderStats(); st.Processes != 0 {
		t.Fatalf("after closing the repository: %+v", st)
	}
	read()
	pooled.CloseReaders()
	read() // one-shot after close
	if st, _ := pooled.ReaderStats(); st.Processes != 0 {
		t.Fatalf("after close: %+v", st)
	}
}

// Idle and old processes are swept; at the instance limit with nothing idle
// a new directory uses the one-shot path.
func TestReaderPoolLimitsAndSweep(t *testing.T) {
	_, pooled, commit, _ := poolFixture(t)
	ctx := context.Background()
	if _, err := pooled.Read(ctx, "org/repo", commit, "docs/a.md", 1, 1); err != nil {
		t.Fatal(err)
	}
	pooled.readers.sweep(time.Now().Add(readerIdle + time.Second))
	if st, _ := pooled.ReaderStats(); st.Processes != 0 {
		t.Fatalf("idle not swept: %+v", st)
	}
	old := readerPerInstance
	readerPerInstance = 1
	defer func() { readerPerInstance = old }()
	dir := mustRepoPath(t, pooled)
	held, err := pooled.readers.acquire(ctx, dir, "x")
	if err != nil || held == nil {
		t.Fatalf("acquire: %v %v", held, err)
	}
	other, err := pooled.readers.acquire(ctx, dir+"-other", "x")
	if err != nil || other != nil {
		t.Fatalf("second directory at the instance limit: %v %v", other, err)
	}
	pooled.readers.release(held, true)
	// With the held process idle it is evicted for the other directory.
	if p, _ := pooled.readers.acquire(ctx, dir+"-other", "x"); p == nil {
		t.Fatal("idle process was not evicted")
	} else {
		pooled.readers.release(p, false)
	}
}

// New objects after the process started and a repack under it are found.
func TestReaderPoolSeesNewObjectsAndRepacks(t *testing.T) {
	plain, pooled, commit, _ := poolFixture(t)
	ctx := context.Background()
	if _, err := pooled.Read(ctx, "org/repo", commit, "docs/a.md", 1, 1); err != nil {
		t.Fatal(err)
	}
	dir := mustRepoPath(t, plain)
	gitRun(t, dir, "repack", "-q", "-a", "-d")
	work := t.TempDir()
	gitRun(t, work, "clone", "-q", dir, ".")
	os.WriteFile(filepath.Join(work, "new.txt"), []byte("fresh\n"), 0644)
	gitRun(t, work, "add", ".")
	gitRun(t, work, "-c", "user.name=t", "-c", "user.email=t@e", "commit", "-qm", "new")
	gitRun(t, work, "push", "-q", dir, "HEAD:refs/heads/new")
	next := gitRun(t, work, "rev-parse", "HEAD")
	for _, c := range []struct{ rev, path string }{{commit, "docs/a.md"}, {next, "new.txt"}, {next, "docs/a.md"}} {
		a, ea := plain.Read(ctx, "org/repo", c.rev, c.path, 1, 1)
		b, eb := pooled.Read(ctx, "org/repo", c.rev, c.path, 1, 1)
		same(t, c.path, a, b, ea, eb)
	}
	if st, _ := pooled.ReaderStats(); st.Fallbacks != 0 {
		t.Fatalf("fell back: %+v", st)
	}
}

func TestParseInfo(t *testing.T) {
	oid := strings.Repeat("a", 40)
	for _, c := range []struct {
		record, spec string
		want         objectInfo
		bad          bool
	}{
		{"100644 blob " + oid + " 12", "x:y", objectInfo{mode: "100644", typ: "blob", oid: oid, size: 12}, false},
		{" commit " + oid + " 116", "c^{commit}", objectInfo{typ: "commit", oid: oid, size: 116}, false},
		{" tree " + oid + " 3", "c:", objectInfo{typ: "tree", oid: oid, size: 3}, false},
		{" blob " + oid + " 5", oid, objectInfo{typ: "blob", oid: oid, size: 5}, false},
		{oid + " submodule", "c:module", objectInfo{oid: oid, submodule: true}, false},
		{"c:sp ace/x missing", "c:sp ace/x", objectInfo{missing: true}, false},
		{"c:other missing", "c:asked", objectInfo{}, true},
		{"garbage", "x", objectInfo{}, true},
		{"100644 blob " + oid + " -1", "x", objectInfo{}, true},
		{"10064 blob " + oid + " 1", "x", objectInfo{}, true},
		{"100644 weird " + oid + " 1", "x", objectInfo{}, true},
	} {
		got, err := parseInfo(c.record, c.spec)
		if (err != nil) != c.bad || (!c.bad && !reflect.DeepEqual(got, c.want)) {
			t.Errorf("%q: %+v %v", c.record, got, err)
		}
	}
}

// A listing of 1,000 files asks all sizes in one exchange without blocking.
func TestReaderPoolLargeBatch(t *testing.T) {
	plain, _, _, _ := poolFixture(t)
	dir := mustRepoPath(t, plain)
	work := t.TempDir()
	gitRun(t, work, "clone", "-q", dir, ".")
	os.MkdirAll(filepath.Join(work, "many"), 0700)
	for i := 0; i < 1500; i++ {
		os.WriteFile(filepath.Join(work, "many", fmt.Sprintf("f%04d.txt", i)), []byte(fmt.Sprint(i)), 0644)
	}
	gitRun(t, work, "add", ".")
	gitRun(t, work, "-c", "user.name=t", "-c", "user.email=t@e", "commit", "-qm", "many")
	gitRun(t, work, "push", "-q", dir, "HEAD:refs/heads/many")
	commit := gitRun(t, work, "rev-parse", "HEAD")
	pooled := plain.WithReaderPool()
	defer pooled.CloseReaders()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, ea := plain.List(ctx, "org/repo", commit, "many", 1000, "")
	b, eb := pooled.List(ctx, "org/repo", commit, "many", 1000, "")
	same(t, "many", a, b, ea, eb)
	if len(b.Entries) != 1000 || b.Entries[999].Size == nil {
		t.Fatalf("entries %d", len(b.Entries))
	}
	if st, _ := pooled.ReaderStats(); st.Fallbacks != 0 || st.Discarded != 0 {
		t.Fatalf("%+v", st)
	}
}

// fakeProc is a reader process that never answers.
func fakeProc(t *testing.T) *readerProc {
	t.Helper()
	c := exec.Command("sleep", "30")
	stdin, _ := c.StdinPipe()
	stdout, _ := c.StdoutPipe()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	p := &readerProc{cmd: c, in: bufio.NewWriter(stdin), stdin: stdin, out: bufio.NewReader(stdout), done: make(chan struct{})}
	go func() {
		_ = c.Wait()
		p.mu.Lock()
		p.exited = true
		p.mu.Unlock()
		close(p.done)
	}()
	t.Cleanup(p.kill)
	return p
}

// A request canceled or timed out mid-exchange kills the process; an
// exchange that reported success never has its process killed afterwards.
func TestExchangeInterruptsAndNeverKillsAfterSuccess(t *testing.T) {
	p := fakeProc(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	if err := exchange(ctx, p, time.Minute, func() error { _, e := p.record(); return e }); !errors.Is(err, context.Canceled) || !p.dead() {
		t.Fatalf("cancel: %v dead=%v", err, p.dead())
	}
	p = fakeProc(t)
	if err := exchange(context.Background(), p, 30*time.Millisecond, func() error { _, e := p.record(); return e }); !errors.Is(err, context.DeadlineExceeded) || !p.dead() {
		t.Fatalf("timeout: %v dead=%v", err, p.dead())
	}
	p = fakeProc(t)
	for i := 0; i < 2000; i++ {
		err := exchange(context.Background(), p, time.Duration(i%50)*time.Microsecond, func() error { return nil })
		switch {
		case err == nil && p.dead():
			t.Fatalf("iteration %d: killed after reporting success", i)
		case err != nil:
			if !p.dead() {
				t.Fatalf("iteration %d: interrupted but alive", i)
			}
			p = fakeProc(t)
		}
	}
}

// A process out of step (an answer nobody read) is detected, discarded and
// the read answered correctly by the one-shot path.
func TestReaderPoolDetectsDesync(t *testing.T) {
	plain, pooled, commit, _ := poolFixture(t)
	ctx := context.Background()
	if _, err := pooled.Read(ctx, "org/repo", commit, "docs/a.md", 1, 1); err != nil {
		t.Fatal(err)
	}
	dir := mustRepoPath(t, plain)
	p, err := pooled.readers.acquire(ctx, dir, "x")
	if err != nil || p == nil {
		t.Fatal(p, err)
	}
	if err = p.send("info " + commit + ":small.txt"); err != nil {
		t.Fatal(err)
	}
	pooled.readers.release(p, true) // returned with an unread answer
	want, _ := plain.Read(ctx, "org/repo", commit, "docs/a.md", 1, 2)
	got, err := pooled.Read(ctx, "org/repo", commit, "docs/a.md", 1, 2)
	if err != nil || got.Content != want.Content || got.BlobOID != want.BlobOID {
		t.Fatalf("after desync: %+v %v", got, err)
	}
	if st, _ := pooled.ReaderStats(); st.Discarded == 0 {
		t.Fatalf("desynchronized process kept: %+v", st)
	}
}

// Closing kills busy processes too, wakes waiting requests, and processes
// returned afterwards are dropped without counting as errors.
func TestReaderPoolCloseWithBusyAndWaiting(t *testing.T) {
	_, pooled, _, _ := poolFixture(t)
	old := readerPerDir
	readerPerDir = 1
	defer func() { readerPerDir = old }()
	ctx := context.Background()
	dir := mustRepoPath(t, pooled)
	busy, err := pooled.readers.acquire(ctx, dir, "x")
	if err != nil || busy == nil {
		t.Fatal(busy, err)
	}
	waited := make(chan *readerProc)
	go func() {
		p, _ := pooled.readers.acquire(ctx, dir, "x")
		waited <- p
	}()
	time.Sleep(50 * time.Millisecond)
	pooled.CloseRepositoryReaders("org/repo")
	select {
	case p := <-waited:
		// Woken: the directory may start a fresh process.
		pooled.readers.release(p, true)
	case <-time.After(2 * time.Second):
		t.Fatal("waiting request not woken by closing")
	}
	if !busy.dead() {
		t.Fatal("busy process survived closing its repository")
	}
	select {
	case <-busy.done:
	case <-time.After(time.Second):
		t.Fatal("closed process did not exit")
	}
	pooled.readers.release(busy, true)
	go func() {
		p, _ := pooled.readers.acquire(ctx, dir, "x")
		waited <- p
	}()
	time.Sleep(50 * time.Millisecond)
	pooled.CloseReaders()
	select {
	case p := <-waited:
		pooled.readers.release(p, true)
	case <-time.After(2 * time.Second):
		t.Fatal("waiting request not woken by closing the pool")
	}
	if st, _ := pooled.ReaderStats(); st.Processes != 0 || st.Discarded != 0 {
		t.Fatalf("after close: %+v", st)
	}
}

// A process past readerMaxAge is replaced on its next use.
func TestReaderPoolReplacesOldProcesses(t *testing.T) {
	_, pooled, commit, _ := poolFixture(t)
	ctx := context.Background()
	if _, err := pooled.Read(ctx, "org/repo", commit, "docs/a.md", 1, 1); err != nil {
		t.Fatal(err)
	}
	var old *readerProc
	pooled.readers.mu.Lock()
	for _, d := range pooled.readers.dirs {
		for _, p := range d.idle {
			p.started = p.started.Add(-readerMaxAge - time.Second)
			old = p
		}
	}
	pooled.readers.mu.Unlock()
	if _, err := pooled.Read(ctx, "org/repo", commit, "docs/a.md", 1, 1); err != nil {
		t.Fatal(err)
	}
	if st, _ := pooled.ReaderStats(); st.Started != 2 || old == nil || !old.dead() {
		t.Fatalf("old process not replaced: %+v", st)
	}
}

// Concurrent first reads of a directory share one repository check.
func TestReaderPoolVerifiesOncePerDirectory(t *testing.T) {
	_, pooled, commit, _ := poolFixture(t)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := pooled.Read(ctx, "org/repo", commit, "docs/a.md", 1, 1); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n := pooled.readers.verifications.Load(); n != 1 {
		t.Fatalf("%d repository checks", n)
	}
}

// Closing a directory while a process is starting there does not disturb the
// entry later requests create: the late start is dropped on the old entry.
func TestReaderPoolCloseDuringStartKeepsNewEntry(t *testing.T) {
	_, pooled, commit, _ := poolFixture(t)
	ctx := context.Background()
	dir := mustRepoPath(t, pooled)
	hold, entered := make(chan struct{}), make(chan struct{})
	readerBeforeStart = func() {
		select {
		case entered <- struct{}{}:
			<-hold
		default:
		}
	}
	defer func() { readerBeforeStart = func() {} }()
	late := make(chan *readerProc)
	go func() {
		p, _ := pooled.readers.acquire(ctx, dir, "x")
		late <- p
	}()
	<-entered
	pooled.CloseRepositoryReaders("org/repo")
	// A new request checks the directory and is served by a new entry.
	if _, err := pooled.Read(ctx, "org/repo", commit, "docs/a.md", 1, 1); err != nil {
		t.Fatal(err)
	}
	close(hold)
	if p := <-late; p != nil {
		t.Fatal("a process started for a closed directory was handed out")
	}
	pooled.readers.mu.Lock()
	d := pooled.readers.dirs[dir]
	checked, count := d != nil && d.checked, 0
	if d != nil {
		count = d.count
	}
	total := pooled.readers.total
	pooled.readers.mu.Unlock()
	if !checked || count != 1 || total != 1 {
		t.Fatalf("new entry disturbed: checked=%v count=%d total=%d", checked, count, total)
	}
	if n := pooled.readers.verifications.Load(); n != 1 {
		t.Fatalf("%d checks", n)
	}
}

// A check that panics still releases the requests waiting for it.
func TestReaderPoolVerifyPanicReleasesWaiters(t *testing.T) {
	pool := newReaderPool("git")
	defer pool.close()
	started := make(chan struct{})
	go func() {
		defer func() { _ = recover() }()
		_ = pool.verify(context.Background(), "/d", func() error { close(started); time.Sleep(50 * time.Millisecond); panic("check bug") })
	}()
	<-started
	done := make(chan error)
	go func() { done <- pool.verify(context.Background(), "/d", func() error { return nil }) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter stuck after a panicking check")
	}
}

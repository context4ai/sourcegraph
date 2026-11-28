package gitstore

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/context4ai/sourcegraph/internal/stagetime"
)

// Queries read objects through long-lived `git cat-file --batch-command`
// processes, one set per Git directory, instead of starting several Git
// processes per read. Every Git process opens the repository's config and
// HEAD when it starts; on the shared NFS volume many processes opening the
// same file at once stall for about five seconds in the kernel's NFS client,
// so steady-state reads must not start Git processes.
//
// A process serves one file (or one batch of object queries) at a time and
// is returned afterwards; anything unexpected kills it and the caller uses
// the one-shot path, which keeps every result and error code unchanged.
// Variables so tests can lower them.
var (
	readerPerDir      = 4
	readerPerInstance = 64
)

const (
	readerIdle = 60 * time.Second
	// readerMaxAge stays far below PackRetireDelay (2 h): a process never
	// holds a replaced pack until it is deleted.
	readerMaxAge = 10 * time.Minute
	// readerMaxBlob: larger files use a one-shot `cat-file blob`, which can
	// stop early; a pooled process must read a whole object to stay in step.
	readerMaxBlob = 1 << 20
	// readerMaxDrain: after an early stop, the rest of the object (at most
	// readerMaxBlob) is read and discarded to keep the process: draining a
	// pipe costs milliseconds, a new process risks the NFS stall.
	// read and discarded to keep the process; beyond it the process is killed.
	readerMaxDrain  = readerMaxBlob
	readerMaxRecord = 16 << 10
)

// readerBeforeStart lets tests hold a process start (no-op otherwise).
var readerBeforeStart = func() {}

const readerFormat = "%(objectmode) %(objecttype) %(objectname) %(objectsize)"

var errReaderProtocol = errors.New("git reader protocol error")

type readerProc struct {
	cmd     *exec.Cmd
	in      *bufio.Writer
	stdin   io.Closer
	out     *bufio.Reader
	dir     string
	gen     uint64
	started time.Time
	used    time.Time
	// mu orders kill against the reaper: once Wait has returned, the PID
	// may belong to another process and is never signalled.
	mu     sync.Mutex
	exited bool
	killed bool
	done   chan struct{} // closed when the process has exited and been reaped
}

// kill stops the process (closing its pipes) unless it already exited.
func (p *readerProc) kill() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.killed {
		return
	}
	p.killed = true
	if !p.exited {
		_ = p.cmd.Process.Kill()
	}
	_ = p.stdin.Close()
}

func (p *readerProc) dead() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.killed || p.exited
}

type readerDir struct {
	idle  []*readerProc
	busy  map[*readerProc]bool
	count int // idle, busy and starting processes
	gen   uint64
	// wake is closed and replaced whenever a process of this directory
	// becomes idle, goes away, or the directory is closed.
	wake     chan struct{}
	checked  bool          // repository format and bareness verified
	checking chan struct{} // closed when a running verification ends
}

// ReaderStats are counters of the reader pool of this process. Discarded
// counts processes dropped after an error; Fallbacks counts reads answered
// by one-shot commands instead (expected for links, missing paths, large
// files; also when the pool is at its limit or failed).
type ReaderStats struct {
	Processes int    `json:"processes"`
	Started   uint64 `json:"started"`
	Discarded uint64 `json:"discarded"`
	Fallbacks uint64 `json:"fallbacks"`
	Disabled  bool   `json:"disabled,omitempty"`
}

type readerPool struct {
	git     string
	mu      sync.Mutex
	dirs    map[string]*readerDir
	total   int
	closed  bool
	stop    chan struct{}
	probe   sync.Once
	support bool

	started, discarded, fallbacks, verifications atomic.Uint64
}

func newReaderPool(git string) *readerPool {
	p := &readerPool{git: git, dirs: map[string]*readerDir{}, stop: make(chan struct{})}
	go p.janitor()
	return p
}

// readerProbeTimeout bounds each command of the capability probe.
const readerProbeTimeout = 10 * time.Second

// supported probes once whether this Git offers --batch-command, -Z and
// %(objectmode); without them the pool stays unused.
func (pool *readerPool) supported() bool {
	pool.probe.Do(func() {
		err := pool.runProbe()
		pool.support = err == nil
		if err != nil {
			slog.Warn("git reader pool disabled: reads use one-shot Git commands", "component", "gitstore", "error", err)
		}
	})
	return pool.support
}

func (pool *readerPool) runProbe() error {
	tmp, err := os.MkdirTemp("", "git-reader-probe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	repo := filepath.Join(tmp, "probe.git")
	run := func(stdin string, args ...string) error {
		ctx, cancel := context.WithTimeout(context.Background(), readerProbeTimeout)
		defer cancel()
		c := exec.CommandContext(ctx, pool.git, args...)
		c.Env = gitEnv()
		c.Stdin = strings.NewReader(stdin)
		if out, err := c.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %v: %s", args[len(args)-1], err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if err = run("", "-c", "core.hooksPath=/dev/null", "-c", "init.templateDir=", "init", "--bare", "-q", "--object-format=sha1", repo); err != nil {
		return err
	}
	return run("flush\x00", "--git-dir="+repo, "cat-file", "--batch-command="+readerFormat, "--buffer", "-Z")
}

func (pool *readerPool) stats() ReaderStats {
	pool.mu.Lock()
	total := pool.total
	pool.mu.Unlock()
	return ReaderStats{Processes: total, Started: pool.started.Load(), Discarded: pool.discarded.Load(), Fallbacks: pool.fallbacks.Load(), Disabled: !pool.supported()}
}

func (pool *readerPool) fallback() { pool.fallbacks.Add(1) }

func (d *readerDir) notify() {
	if d.wake != nil {
		close(d.wake)
	}
	d.wake = make(chan struct{})
}

// dirLocked returns the entry of dir, creating it.
func (pool *readerPool) dirLocked(dir string) *readerDir {
	d := pool.dirs[dir]
	if d == nil {
		d = &readerDir{wake: make(chan struct{}), busy: map[*readerProc]bool{}}
		pool.dirs[dir] = d
	}
	return d
}

// acquire returns a process for dir, starting one when allowed, or nil when
// the caller should use the one-shot path (pool closed or unsupported, the
// instance is at its limit with nothing idle to close, or the start failed).
// step is re-entered on ctx's timer after waiting or starting.
func (pool *readerPool) acquire(ctx context.Context, dir, step string) (p *readerProc, err error) {
	if pool == nil || !pool.supported() {
		return nil, nil
	}
	moved := false
	defer func() {
		if moved {
			stagetime.Enter(ctx, step)
		}
	}()
	for {
		pool.mu.Lock()
		if pool.closed {
			pool.mu.Unlock()
			return nil, nil
		}
		d := pool.dirLocked(dir)
		now := time.Now()
		for len(d.idle) > 0 {
			p := d.idle[len(d.idle)-1]
			d.idle = d.idle[:len(d.idle)-1]
			if p.dead() || now.Sub(p.started) >= readerMaxAge || p.gen != d.gen {
				pool.dropLocked(d, p)
				continue
			}
			d.busy[p] = true
			pool.mu.Unlock()
			return p, nil
		}
		if d.count < readerPerDir {
			if pool.total >= readerPerInstance && !pool.evictLocked() {
				pool.mu.Unlock()
				pool.fallback()
				return nil, nil
			}
			d.count++
			pool.total++
			gen := d.gen
			pool.mu.Unlock()
			stagetime.Enter(ctx, "git_reader_start")
			moved = true
			readerBeforeStart()
			p, err := pool.start(dir, gen)
			pool.mu.Lock()
			if err == nil && (pool.closed || d.gen != gen) {
				// Closed while starting: this process must not serve.
				err = errReaderProtocol
				p.kill()
			}
			if err != nil {
				d.count--
				pool.total--
				d.notify()
				pool.mu.Unlock()
				pool.fallback()
				return nil, nil
			}
			d.busy[p] = true
			pool.mu.Unlock()
			return p, nil
		}
		wake := d.wake
		pool.mu.Unlock()
		if !moved {
			stagetime.Enter(ctx, "git_reader_wait")
			moved = true
		}
		select {
		case <-wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// release returns p for reuse when ok, and otherwise kills it (counted as
// discarded unless the pool or directory closed it).
func (pool *readerPool) release(p *readerProc, ok bool) {
	if p == nil {
		return
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	d := pool.dirs[p.dir]
	if d == nil || !d.busy[p] {
		p.kill()
		return
	}
	delete(d.busy, p)
	stale := pool.closed || p.gen != d.gen
	if !ok && !stale {
		pool.discarded.Add(1)
	}
	if !ok || stale || p.dead() || time.Since(p.started) >= readerMaxAge {
		pool.dropLocked(d, p)
		return
	}
	p.used = time.Now()
	d.idle = append(d.idle, p)
	d.notify()
}

// dropLocked kills p and forgets it.
func (pool *readerPool) dropLocked(d *readerDir, p *readerProc) {
	p.kill()
	d.count--
	pool.total--
	d.notify()
}

// evictLocked closes the least recently used idle process of any directory.
func (pool *readerPool) evictLocked() bool {
	var victim *readerProc
	var from *readerDir
	at := -1
	for _, d := range pool.dirs {
		for i, p := range d.idle {
			if victim == nil || p.used.Before(victim.used) {
				victim, from, at = p, d, i
			}
		}
	}
	if victim == nil {
		return false
	}
	from.idle = append(from.idle[:at], from.idle[at+1:]...)
	pool.dropLocked(from, victim)
	return true
}

func (pool *readerPool) janitor() {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-pool.stop:
			return
		case <-tick.C:
			pool.sweep(time.Now())
		}
	}
}

// sweep closes processes idle for readerIdle or older than readerMaxAge.
func (pool *readerPool) sweep(now time.Time) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	for _, d := range pool.dirs {
		keep := d.idle[:0]
		var drop []*readerProc
		for _, p := range d.idle {
			if now.Sub(p.used) >= readerIdle || now.Sub(p.started) >= readerMaxAge || p.dead() {
				drop = append(drop, p)
			} else {
				keep = append(keep, p)
			}
		}
		d.idle = keep
		for _, p := range drop {
			pool.dropLocked(d, p)
		}
	}
}

// readerExitWait bounds how long closing waits for killed processes to exit
// and release their files before the caller removes them.
const readerExitWait = 500 * time.Millisecond

// closeDirsLocked kills every process (idle and busy) of the directories
// match selects and returns them.
func (pool *readerPool) closeDirsLocked(match func(string) bool) []*readerProc {
	var killed []*readerProc
	for key, d := range pool.dirs {
		if !match(key) {
			continue
		}
		// The entry goes at once: later requests get a fresh one, while a
		// process still starting on this entry sees the generation change
		// and is dropped there.
		delete(pool.dirs, key)
		d.gen++
		d.checked = false
		idle := d.idle
		d.idle = nil
		for _, p := range idle {
			pool.dropLocked(d, p)
			killed = append(killed, p)
		}
		// Busy processes are killed and detached now, so requests waiting
		// for this directory can start fresh ones; release then only
		// discards them.
		for p := range d.busy {
			p.kill()
			killed = append(killed, p)
			delete(d.busy, p)
			d.count--
			pool.total--
		}
		d.notify()
	}
	return killed
}

func waitExited(procs []*readerProc) {
	if len(procs) == 0 {
		return
	}
	deadline := time.NewTimer(readerExitWait)
	defer deadline.Stop()
	for _, p := range procs {
		select {
		case <-p.done:
		case <-deadline.C:
			return
		}
	}
}

// closeUnder closes the processes of every Git directory at or below dir
// (for example a repository's base before it is deleted), waits briefly for
// them to exit, and makes the next query start fresh processes.
func (pool *readerPool) closeUnder(dirs ...string) {
	if pool == nil {
		return
	}
	pool.mu.Lock()
	killed := pool.closeDirsLocked(func(key string) bool {
		for _, dir := range dirs {
			if key == dir || strings.HasPrefix(key, dir+string(filepath.Separator)) {
				return true
			}
		}
		return false
	})
	pool.mu.Unlock()
	waitExited(killed)
}

// close stops the pool: every process is killed, waiting requests return.
func (pool *readerPool) close() {
	if pool == nil {
		return
	}
	pool.mu.Lock()
	if pool.closed {
		pool.mu.Unlock()
		return
	}
	pool.closed = true
	close(pool.stop)
	killed := pool.closeDirsLocked(func(string) bool { return true })
	pool.mu.Unlock()
	waitExited(killed)
}

// verify runs check once per directory at a time: concurrent first reads
// wait for one verification instead of each starting Git processes. A
// failed check is not remembered.
func (pool *readerPool) verify(ctx context.Context, dir string, check func() error) error {
	for {
		pool.mu.Lock()
		d := pool.dirLocked(dir)
		if d.checked {
			pool.mu.Unlock()
			return nil
		}
		if d.checking != nil {
			wait := d.checking
			pool.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		done := make(chan struct{})
		d.checking = done
		gen := d.gen
		pool.mu.Unlock()
		pool.verifications.Add(1)
		return pool.runCheck(dir, d, gen, done, check)
	}
}

// runCheck runs check for verify and always releases its waiters, also
// when check panics.
func (pool *readerPool) runCheck(dir string, d *readerDir, gen uint64, done chan struct{}, check func() error) (err error) {
	err = errReaderProtocol
	defer func() {
		pool.mu.Lock()
		d.checking = nil
		if err == nil && d.gen == gen && pool.dirs[dir] == d {
			d.checked = true
		}
		close(done)
		pool.mu.Unlock()
	}()
	return check()
}

// start runs a reader for dir. It is not tied to any request: a request that
// ends early kills the process instead (see exchange).
func (pool *readerPool) start(dir string, gen uint64) (*readerProc, error) {
	args := append(gitFixedArgs(dir), "-c", "core.packedGitLimit=128m", "-c", "core.packedGitWindowSize=32m", "cat-file", "--batch-command="+readerFormat, "--buffer", "-Z")
	c := exec.Command(pool.git, args...)
	c.Env = gitEnv()
	c.Stderr = io.Discard
	stdin, err := c.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := c.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	if err = c.Start(); err != nil {
		return nil, err
	}
	now := time.Now()
	p := &readerProc{cmd: c, in: bufio.NewWriterSize(stdin, 8192), stdin: stdin, out: bufio.NewReaderSize(stdout, 64<<10), dir: dir, gen: gen, started: now, used: now, done: make(chan struct{})}
	go func() {
		_ = c.Wait()
		p.mu.Lock()
		p.exited = true
		p.mu.Unlock()
		close(p.done)
	}()
	pool.started.Add(1)
	return p, nil
}

// exchange runs fn on p. When ctx ends or timeout passes first, p is killed
// so blocked pipe reads and writes return, and exchange reports ctx's error
// or context.DeadlineExceeded. Exactly one of fn's completion and the
// interruption wins, so a process is never killed after exchange reported
// success (it may already serve another request).
func exchange(ctx context.Context, p *readerProc, timeout time.Duration, fn func() error) error {
	var finished atomic.Bool
	interrupt := func() {
		if finished.CompareAndSwap(false, true) {
			p.kill()
		}
	}
	stopCtx := context.AfterFunc(ctx, interrupt)
	timer := time.AfterFunc(timeout, interrupt)
	err := fn()
	timer.Stop()
	stopCtx()
	if !finished.CompareAndSwap(false, true) {
		// Interrupted: the process is killed and must not be reused.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return context.DeadlineExceeded
	}
	return err
}

// send writes NUL-terminated commands followed by a flush.
func (p *readerProc) send(commands ...string) error {
	for _, c := range commands {
		if strings.IndexByte(c, 0) >= 0 {
			return errReaderProtocol
		}
		if _, err := p.in.WriteString(c); err != nil {
			return err
		}
		if err := p.in.WriteByte(0); err != nil {
			return err
		}
	}
	if _, err := p.in.WriteString("flush\x00"); err != nil {
		return err
	}
	return p.in.Flush()
}

// record reads one NUL-terminated output record.
func (p *readerProc) record() (string, error) {
	var b []byte
	for {
		chunk, err := p.out.ReadSlice(0)
		b = append(b, chunk...)
		if len(b) > readerMaxRecord {
			return "", errReaderProtocol
		}
		if err == nil {
			return string(b[:len(b)-1]), nil
		}
		if err != bufio.ErrBufferFull {
			return "", err
		}
	}
}

// objectInfo is one `info` answer.
type objectInfo struct {
	mode, typ, oid string
	size           int64
	missing        bool
	submodule      bool
}

// parseInfo reads an info answer for spec. Only path queries below the root
// carry a mode (4 fields); object, commit and root-tree queries leave it
// empty (3 fields, leading space); a submodule answers "<oid> submodule".
func parseInfo(record, spec string) (objectInfo, error) {
	if record == spec+" missing" {
		return objectInfo{missing: true}, nil
	}
	f := strings.Fields(record)
	switch {
	case len(f) == 2 && f[1] == "submodule" && fullSHA.MatchString(f[0]):
		return objectInfo{oid: f[0], submodule: true}, nil
	case len(f) == 3:
		f = append([]string{""}, f...)
	case len(f) != 4:
		return objectInfo{}, errReaderProtocol
	}
	size, err := strconv.ParseInt(f[3], 10, 64)
	if err != nil || size < 0 || !fullSHA.MatchString(f[2]) {
		return objectInfo{}, errReaderProtocol
	}
	switch f[1] {
	case "blob", "tree", "commit", "tag":
	default:
		return objectInfo{}, errReaderProtocol
	}
	if f[0] != "" && (len(f[0]) != 6 || strings.Trim(f[0], "01234567") != "") {
		return objectInfo{}, errReaderProtocol
	}
	return objectInfo{mode: f[0], typ: f[1], oid: f[2], size: size}, nil
}

// infos asks info for every spec in one round trip.
func (p *readerProc) infos(specs []string) ([]objectInfo, error) {
	commands := make([]string, len(specs))
	for i, s := range specs {
		commands[i] = "info " + s
	}
	// Write while reading: a large batch's answers can fill the output pipe
	// before all queries are written.
	sent := make(chan error, 1)
	go func() { sent <- p.send(commands...) }()
	out := make([]objectInfo, len(specs))
	for i, s := range specs {
		rec, err := p.record()
		if err == nil {
			out[i], err = parseInfo(rec, s)
		}
		if err != nil {
			// Unblock the writer before returning; the process is discarded.
			p.kill()
			<-sent
			return nil, err
		}
	}
	if err := <-sent; err != nil {
		return nil, err
	}
	return out, nil
}

// contents starts reading blob oid of size bytes and returns a reader limited
// to the object; finish must be called after reading from it.
func (p *readerProc) contents(oid string, size int64) (*io.LimitedReader, error) {
	if err := p.send("contents " + oid); err != nil {
		return nil, err
	}
	rec, err := p.record()
	if err != nil {
		return nil, err
	}
	info, err := parseInfo(rec, oid)
	if err != nil || info.missing || info.oid != oid || info.typ != "blob" || info.size != size {
		return nil, errReaderProtocol
	}
	return &io.LimitedReader{R: p.out, N: size}, nil
}

// finish consumes what is left of an object and its terminating NUL. reuse
// is false when more than readerMaxDrain is left (not an error); err reports
// a stream that is not where it should be (the object read may be wrong).
func (p *readerProc) finish(r *io.LimitedReader) (reuse bool, err error) {
	if r.N > readerMaxDrain {
		return false, nil
	}
	if _, err = io.Copy(io.Discard, r); err != nil {
		return false, err
	}
	if r.N != 0 {
		return false, errReaderProtocol
	}
	if b, err := p.out.ReadByte(); err != nil || b != 0 {
		return false, errReaderProtocol
	}
	return true, nil
}

// commitExists confirms commit through a pooled process. ok is false when the
// pool could not answer (the caller uses the one-shot path); err is the
// request's cancellation or deadline.
func (pool *readerPool) commitExists(ctx context.Context, dir, commit string, timeout time.Duration) (found, ok bool, err error) {
	proc, err := pool.acquire(ctx, dir, "git_open")
	if err != nil || proc == nil {
		return false, false, err
	}
	var info objectInfo
	err = exchange(ctx, proc, timeout, func() error {
		answers, e := proc.infos([]string{commit + "^{commit}"})
		if e == nil {
			info = answers[0]
		}
		return e
	})
	if err == nil && !info.missing && (info.typ != "commit" || info.mode != "") {
		err = errReaderProtocol
	}
	if err != nil {
		pool.release(proc, false)
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
			return false, false, err
		}
		pool.fallback()
		return false, false, nil
	}
	pool.release(proc, true)
	// An annotated tag's SHA answers with the commit it points to.
	return !info.missing, true, nil
}

// treeAt resolves commit:path to a tree through a pooled process. ok is false
// when the answer is not a tree reached without links (or the pool could not
// answer); the caller then resolves it the one-shot way.
func (pool *readerPool) treeAt(ctx context.Context, dir, commit, path string, timeout time.Duration) (string, bool, error) {
	proc, err := pool.acquire(ctx, dir, "git_resolve")
	if err != nil || proc == nil {
		return "", false, err
	}
	var info objectInfo
	err = exchange(ctx, proc, timeout, func() error {
		answers, e := proc.infos([]string{commit + ":" + path})
		if e == nil {
			info = answers[0]
		}
		return e
	})
	if err != nil {
		pool.release(proc, false)
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
			return "", false, err
		}
		pool.fallback()
		return "", false, nil
	}
	pool.release(proc, true)
	// The root answers without a mode; a directory below it with 040000.
	if info.typ == "tree" && !info.missing && ((path == "" && info.mode == "") || (path != "" && info.mode == "040000")) {
		return info.oid, true, nil
	}
	pool.fallback()
	return "", false, nil
}

// blobSizes is Store.blobSizes through a pooled process: missing objects are
// left out; ok is false when anything else is unexpected or the pool could
// not answer, and the caller asks the one-shot way.
func (pool *readerPool) blobSizes(ctx context.Context, dir string, entries []Entry, timeout time.Duration) (map[string]int64, bool, error) {
	var specs []string
	for _, e := range entries {
		if e.Kind == "file" || e.Kind == "symlink" {
			if !fullSHA.MatchString(e.BlobOID) {
				return nil, false, nil
			}
			specs = append(specs, e.BlobOID)
		}
	}
	sizes := map[string]int64{}
	if len(specs) == 0 {
		return sizes, true, nil
	}
	proc, err := pool.acquire(ctx, dir, "git_size")
	if err != nil || proc == nil {
		return nil, false, err
	}
	var answers []objectInfo
	err = exchange(ctx, proc, timeout, func() error {
		var e error
		answers, e = proc.infos(specs)
		return e
	})
	if err == nil {
		for i, a := range answers {
			if a.missing {
				continue
			}
			// Object queries must name exactly what was asked.
			if a.typ != "blob" || a.oid != specs[i] || a.mode != "" {
				err = errReaderProtocol
				break
			}
			sizes[a.oid] = a.size
		}
	}
	if err != nil {
		pool.release(proc, false)
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
			return nil, false, err
		}
		pool.fallback()
		return nil, false, nil
	}
	pool.release(proc, true)
	return sizes, true, nil
}

// blob reads a file at commit:path of at most limit bytes through a pooled
// process: a regular file, or with links also a symlink's own blob. ok is
// false when the one-shot path must answer: anything else (or not found),
// larger than readerMaxBlob, or the pool could not answer. tooLarge reports
// an accepted file above limit; info describes the object read.
func (pool *readerPool) blob(ctx context.Context, dir, commit, path string, limit int64, links bool, timeout time.Duration) (data []byte, info objectInfo, tooLarge, ok bool, err error) {
	proc, err := pool.acquire(ctx, dir, "git_content")
	if err != nil || proc == nil {
		return nil, info, false, false, err
	}
	reuse := false
	defer func() { pool.release(proc, reuse) }()
	err = exchange(ctx, proc, timeout, func() error {
		answers, e := proc.infos([]string{commit + ":" + path})
		if e == nil {
			info = answers[0]
		}
		return e
	})
	if done, err := readerFailure(ctx, pool, err); done {
		return nil, info, false, false, err
	}
	reuse = true
	accepted := info.regularFile() || (links && info.symlink())
	if accepted && info.size > limit {
		return nil, info, true, true, nil
	}
	if !accepted || info.size > readerMaxBlob {
		pool.fallback()
		return nil, info, false, false, nil
	}
	reuse = false
	err = exchange(ctx, proc, timeout, func() error {
		object, e := proc.contents(info.oid, info.size)
		if e != nil {
			return e
		}
		data = make([]byte, info.size)
		if _, e = io.ReadFull(object, data); e != nil {
			return e
		}
		reuse, e = proc.finish(object)
		return e
	})
	if done, err := readerFailure(ctx, pool, err); done {
		reuse = false
		return nil, info, false, false, err
	}
	return data, info, false, true, nil
}

// symlink: a symlink's blob (mode 120000).
func (i objectInfo) symlink() bool {
	return !i.missing && !i.submodule && i.typ == "blob" && i.mode == "120000"
}

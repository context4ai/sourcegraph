// Package gitstore reads immutable objects from existing trusted bare repositories.
// It does not decide repository access, clone a remote or modify refs. Callers must
// authorize and retain the selected snapshot for the duration of each operation.
package gitstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/context4ai/sourcegraph/internal/contract"
)

var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)
var repoPart = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
var refChars = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./-]*$`)

func ValidateRepo(repo string) error {
	parts := strings.Split(repo, "/")
	if len(parts) < 2 || len(repo) > 512 {
		return contract.Fail("INVALID_REPO", "Use a canonical namespace/repository name.", 400)
	}
	for _, p := range parts {
		if !repoPart.MatchString(p) || p == "." || p == ".." || strings.HasSuffix(p, ".git") {
			return contract.Fail("INVALID_REPO", "Invalid repository name.", 400)
		}
	}
	return nil
}
func ValidatePath(p string, allowRoot bool) error {
	if p == "" && allowRoot {
		return nil
	}
	if p == "" || len(p) > 4096 || !utf8.ValidString(p) || strings.Contains(p, "\\") || strings.HasPrefix(p, "/") {
		return contract.Fail("INVALID_PATH", "Use a relative Git tree path.", 400)
	}
	for _, r := range p {
		if unicode.IsControl(r) {
			return contract.Fail("INVALID_PATH", "Control characters are not supported.", 400)
		}
	}
	for _, s := range strings.Split(p, "/") {
		if s == "" || s == "." || s == ".." {
			return contract.Fail("INVALID_PATH", "Invalid Git path segment.", 400)
		}
	}
	return nil
}
func ValidateRevision(r string) error {
	if fullSHA.MatchString(r) {
		return nil
	}
	if r == "" || r == "HEAD" || len(r) > 1024 || !refChars.MatchString(r) || strings.Contains(r, "..") || strings.Contains(r, "//") || strings.HasSuffix(r, "/") || strings.HasSuffix(r, ".") {
		return contract.Fail("INVALID_REVISION", "Use a full SHA or a named branch/tag.", 400)
	}
	if strings.HasPrefix(r, "refs/") && !strings.HasPrefix(r, "refs/heads/") && !strings.HasPrefix(r, "refs/tags/") {
		return contract.Fail("INVALID_REVISION", "Unsupported ref namespace.", 400)
	}
	for _, s := range strings.Split(r, "/") {
		if strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".lock") {
			return contract.Fail("INVALID_REVISION", "Invalid ref name.", 400)
		}
	}
	return nil
}

// RepositoryDir is an opaque disk identity, not a way to infer authorization.
func RepositoryDir(root, repo string) (string, error) { return RepositoryDirAt(root, repo, 0) }

// RepositoryBase holds every Git directory generation of a repository.
func RepositoryBase(root, repo string) (string, error) {
	if err := ValidateRepo(repo); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(repo))
	return filepath.Join(root, "repos", hex.EncodeToString(sum[:])), nil
}

// RepositoryDirAt selects a Git directory generation: 0 is the original
// repos/<id>/bare.git; n > 0 is repos/<id>/git-<n>/bare.git, created when a
// writer that may still be running had to be isolated (see Isolate).
func RepositoryDirAt(root, repo string, epoch int) (string, error) {
	base, err := RepositoryBase(root, repo)
	if err != nil {
		return "", err
	}
	if epoch < 0 {
		return "", errors.New("invalid Git directory generation")
	}
	if epoch == 0 {
		return filepath.Join(base, "bare.git"), nil
	}
	return filepath.Join(base, fmt.Sprintf("git-%d", epoch), "bare.git"), nil
}

type Store struct {
	epoch int
	// retireDelay keeps replaced packs this long (other instances may read
	// them); zero removes them at once (single host).
	retireDelay time.Duration
	// packGate admits a full repack (a heavy operation); nil admits at once.
	packGate   func(context.Context) (func(), error)
	generation uint32
	root       string
	git        string
	timeout    time.Duration
	group      string
	boundRepo  string
	paths      []string
	// readers, shared by every copy of the store, serves query reads from
	// long-lived Git processes (reader_pool.go); nil uses one-shot commands.
	readers *readerPool
}

func New(root string) (*Store, error) {
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("data directory must already exist")
	}
	abs, err := filepath.Abs(resolved)
	if err != nil {
		return nil, err
	}
	git, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("git executable not available")
	}
	return &Store{root: abs, git: git, timeout: 10 * time.Second}, nil
}

// WithReaderPool returns a store whose reads use long-lived Git processes;
// copies derived from it share them. Call CloseReaders when it is replaced.
func (s *Store) WithReaderPool() *Store {
	copy := *s
	copy.readers = newReaderPool(s.git)
	return &copy
}

// CloseReaders stops the store's reader processes; later reads use one-shot
// commands.
func (s *Store) CloseReaders() {
	if s != nil {
		s.readers.close()
	}
}

// CloseRepositoryReaders closes the reader processes of every Git directory
// of repo (all generations and groups), before they are removed or replaced.
func (s *Store) CloseRepositoryReaders(repo string) {
	if s == nil || s.readers == nil {
		return
	}
	if base, err := RepositoryBase(s.root, repo); err == nil {
		s.readers.closeUnder(base)
	}
}

// CloseGenerationReaders closes the reader processes of the given Git
// directory generations of repo (with their groups), before they are removed.
func (s *Store) CloseGenerationReaders(repo string, epochs []int) {
	if s == nil || s.readers == nil {
		return
	}
	var dirs []string
	for _, epoch := range epochs {
		p, err := RepositoryDirAt(s.root, repo, epoch)
		if err != nil {
			continue
		}
		if epoch == 0 {
			// Generation 0 keeps bare.git and groups/ directly under the base.
			dirs = append(dirs, p, filepath.Join(filepath.Dir(p), "groups"))
		} else {
			dirs = append(dirs, filepath.Dir(p))
		}
	}
	if len(dirs) > 0 {
		s.readers.closeUnder(dirs...)
	}
}

// ReaderStats reports the reader pool's counters; ok is false without a pool.
func (s *Store) ReaderStats() (ReaderStats, bool) {
	if s == nil || s.readers == nil {
		return ReaderStats{}, false
	}
	return s.readers.stats(), true
}

// AtEpoch returns a store reading and writing Git directory generation n.
func (s *Store) AtEpoch(n int) *Store {
	copy := *s
	copy.epoch = n
	return &copy
}

func (s *Store) Epoch() int { return s.epoch }

// WithPackGate makes full repacks wait for gate (cluster-wide heavy Git cap).
func (s *Store) WithPackGate(gate func(context.Context) (func(), error)) *Store {
	copy := *s
	copy.packGate = gate
	return &copy
}

// WithRetireDelay keeps replaced packs for d before deleting them.
func (s *Store) WithRetireDelay(d time.Duration) *Store {
	copy := *s
	copy.retireDelay = d
	return &copy
}
func (s *Store) repoPath(repo string) (string, error) {
	p, err := s.repositoryDir(repo)
	if err != nil {
		return "", err
	}
	actual, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", contract.Fail("REPOSITORY_NOT_READY", "Repository objects are unavailable.", 503)
	}
	rel, err := filepath.Rel(s.root, actual)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", contract.Fail("INVALID_REPOSITORY_PATH", "Repository is outside its data root.", 500)
	}
	if actual != p {
		return "", contract.Fail("INVALID_REPOSITORY_PATH", "Repository symlink layout is not supported.", 500)
	}
	if info, err := os.Stat(actual); err != nil || !info.IsDir() {
		return "", contract.Fail("REPOSITORY_NOT_READY", "Repository objects are unavailable.", 503)
	}
	return p, nil
}

// Disable transport by default, including Git versions that predate
// GIT_NO_LAZY_FETCH. Authorized worker fetches explicitly enable HTTPS.
// gitFixedArgs are the options every Git command of a repository starts with.
func gitFixedArgs(p string) []string {
	fixed := []string{"--no-pager", "--git-dir=" + p, "-c", "protocol.allow=never", "-c", "protocol.https.allow=never", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "diff.external=", "-c", "core.quotePath=true"}
	// Bound pack memory: Git shares the container with the service, and
	// global configuration is ignored (GIT_CONFIG_GLOBAL=/dev/null), so the
	// limits are given here. Threads match the instance's CPU allowance.
	return append(fixed, "-c", "pack.threads=4", "-c", "pack.windowMemory=256m", "-c", "pack.deltaCacheSize=64m")
}

func gitEnv() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1", "GIT_LITERAL_PATHSPECS=1", "GIT_NO_LAZY_FETCH=1"}
}

func (s *Store) command(ctx context.Context, p string, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, s.git, append(gitFixedArgs(p), args...)...)
	c.Env = gitEnv()
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error {
		if c.Process == nil {
			return os.ErrProcessDone
		}
		e := syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
		if e == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return e
	}
	// Bound inherited-pipe cleanup within the HTTP response margin after cancellation.
	c.WaitDelay = 50 * time.Millisecond
	return c
}

type limitWriter struct {
	bytes.Buffer
	limit    int
	overflow bool
}

// bytes.Buffer's promoted ReadFrom would bypass Write when os/exec copies a
// command's stdout. Hide that fast path so every byte observes the same limit.
func (w *limitWriter) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{w}, r)
}

func (w *limitWriter) Write(p []byte) (int, error) {
	if len(p) > w.limit-w.Len() {
		w.overflow = true
		return 0, errors.New("output limit")
	}
	return w.Buffer.Write(p)
}

// prefixWriter keeps the first limit bytes, including the part of a write
// that crosses the limit, then stops the command.
type prefixWriter struct{ limitWriter }

func (w *prefixWriter) ReadFrom(r io.Reader) (int64, error) {
	return io.Copy(struct{ io.Writer }{w}, r)
}

func (w *prefixWriter) Write(p []byte) (int, error) {
	if avail := w.limit - w.Len(); len(p) > avail {
		w.Buffer.Write(p[:avail])
		w.overflow = true
		return avail, errors.New("output limit")
	}
	return w.Buffer.Write(p)
}

// runPrefix is run that keeps the first limit bytes when the output exceeds
// limit: truncated reports it, and the command's failure after the cut (its
// broken pipe) is ignored. Use it only for commands that cannot discover a
// real error after producing that much output.
func (s *Store) runPrefix(ctx context.Context, p string, limit int, args ...string) (data []byte, truncated bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, s.commandTimeout(ctx))
	defer cancel()
	c := s.command(ctx, p, args...)
	out := &prefixWriter{limitWriter{limit: limit}}
	c.Stdout = out
	c.Stderr = io.Discard
	err = c.Run()
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if out.overflow {
		return out.Bytes(), true, nil
	}
	if err != nil {
		return nil, false, contract.Fail("GIT_OPERATION_FAILED", "Git could not complete the operation.", 500)
	}
	return out.Bytes(), false, nil
}

func (s *Store) run(ctx context.Context, p string, limit int, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, s.commandTimeout(ctx))
	defer cancel()
	c := s.command(ctx, p, args...)
	out := &limitWriter{limit: limit}
	c.Stdout = out
	c.Stderr = io.Discard
	err := c.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if out.overflow {
		return nil, contract.Fail("GIT_OUTPUT_LIMIT", "Git output exceeded the operation budget.", 422)
	}
	if err != nil {
		return nil, contract.Fail("GIT_OPERATION_FAILED", "Git could not complete the operation.", 500)
	}
	return out.Bytes(), nil
}
func (s *Store) Resolve(ctx context.Context, repo, revision string) (string, error) {
	if err := ValidateRevision(revision); err != nil {
		return "", err
	}
	p, err := s.repoPath(repo)
	if err != nil {
		return "", err
	}
	if err = s.checkRepository(ctx, p); err != nil {
		return "", err
	}
	candidates := []string{revision}
	if !fullSHA.MatchString(revision) && !strings.HasPrefix(revision, "refs/") {
		candidates = []string{"refs/heads/" + revision, "refs/tags/" + revision}
	}
	var commits []string
	for _, candidate := range candidates {
		out, e := s.run(ctx, p, 100, "rev-parse", "--verify", candidate+"^{commit}")
		if e != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			var ce *contract.Error
			if errors.As(e, &ce) && ce.Code == "GIT_OPERATION_FAILED" {
				continue
			}
			return "", e
		}
		sha := string(bytes.TrimSpace(out))
		if !fullSHA.MatchString(sha) {
			return "", contract.Fail("INVALID_GIT_RESULT", "Invalid Git commit response.", 500)
		}
		commits = append(commits, sha)
	}
	if len(commits) > 1 {
		return "", contract.Fail("AMBIGUOUS_REVISION", "Branch and tag names overlap; use a full ref.", 409)
	}
	if len(commits) == 0 {
		return "", contract.Fail("REVISION_NOT_FOUND", "Commit was not found.", 404)
	}
	return commits[0], nil
}

// checkRepository requires a bare SHA-1 repository at p.
func (s *Store) checkRepository(ctx context.Context, p string) error {
	format, err := s.run(ctx, p, 100, "config", "--get", "extensions.objectFormat")
	if err != nil {
		var ce *contract.Error
		if !errors.As(err, &ce) || ce.Code != "GIT_OPERATION_FAILED" {
			return err
		}
	}
	if len(bytes.TrimSpace(format)) != 0 && string(bytes.TrimSpace(format)) != "sha1" {
		return contract.Fail("UNSUPPORTED_REPOSITORY_FORMAT", "Only SHA-1 repositories are supported.", 422)
	}
	bare, err := s.run(ctx, p, 20, "rev-parse", "--is-bare-repository")
	if err != nil {
		return err
	}
	if string(bytes.TrimSpace(bare)) != "true" {
		return contract.Fail("INVALID_REPOSITORY_FORMAT", "A bare repository is required.", 500)
	}
	return nil
}

// fixedReader is fixed for query reads: with a reader pool it checks the
// repository once per Git directory and confirms the commit through a
// long-lived process (pooled true); otherwise, or when the pool cannot
// answer, it is fixed.
func (s *Store) fixedReader(ctx context.Context, repo, commit string) (p string, pooled bool, err error) {
	if s.readers == nil || !s.readers.supported() {
		p, err = s.fixed(ctx, repo, commit)
		return p, false, err
	}
	if !fullSHA.MatchString(commit) {
		return "", false, contract.Fail("INVALID_REVISION", "Object reads require a full SHA.", 400)
	}
	if p, err = s.repoPath(repo); err != nil {
		return "", false, err
	}
	// Checked once per directory; concurrent first reads share the check.
	if err = s.readers.verify(ctx, p, func() error { return s.checkRepository(ctx, p) }); err != nil {
		return "", false, err
	}
	found, ok, err := s.readers.commitExists(ctx, p, commit, s.commandTimeout(ctx))
	if err != nil {
		return "", false, err
	}
	if !ok {
		p, err = s.fixed(ctx, repo, commit)
		return p, false, err
	}
	if !found {
		return "", false, contract.Fail("REVISION_NOT_FOUND", "Commit was not found.", 404)
	}
	return p, true, nil
}

func (s *Store) fixed(ctx context.Context, repo, commit string) (string, error) {
	if !fullSHA.MatchString(commit) {
		return "", contract.Fail("INVALID_REVISION", "Object reads require a full SHA.", 400)
	}
	if _, err := s.Resolve(ctx, repo, commit); err != nil {
		return "", err
	}
	return s.repoPath(repo)
}

type jobTimeoutKey struct{}

// WithJobCommandTimeout raises the limit of each Git command run with ctx to d
// (never below the default). Background jobs (synchronization, indexing,
// collection) use it: on a very large repository on shared storage, even a
// metadata command can take longer than a query may wait. Queries keep the
// short default.
func WithJobCommandTimeout(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, jobTimeoutKey{}, d)
}

// commandTimeout is the limit of one Git command run with ctx.
func (s *Store) commandTimeout(ctx context.Context) time.Duration {
	if d, ok := ctx.Value(jobTimeoutKey{}).(time.Duration); ok && d > s.timeout {
		return d
	}
	return s.timeout
}

// JobCommandTimeout reports the per-command limit a job context carries.
func JobCommandTimeout(ctx context.Context) (time.Duration, bool) {
	d, ok := ctx.Value(jobTimeoutKey{}).(time.Duration)
	return d, ok
}

// ObjectDir returns the Git directory holding commit and the git executable,
// for readers that stream objects themselves (unindexed search). The commit
// must already be present; nothing is fetched.
func (s *Store) ObjectDir(ctx context.Context, repo, commit string) (dir, git string, err error) {
	dir, err = s.fixed(ctx, repo, commit)
	return dir, s.git, err
}

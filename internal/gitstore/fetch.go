package gitstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
)

type FetchOptions struct {
	Snapshot         bool
	Revision         string
	CheckGrowth      func() error
	DefaultBranch    bool
	CredentialHelper string
	Token            string
	// Host is the HTTPS origin of the repository's code source; Anonymous permits an empty token.
	Host         string
	Username     string
	Anonymous    bool
	Branches     []string
	MinFreeBytes uint64
	Timeout      time.Duration
	// ProxyEnv (http_proxy=… lines) applies to this repository's remote Git
	// commands only, e.g. GitHub from a site without direct access.
	ProxyEnv []string
}
type Commit struct {
	SHA           string
	CommitterTime time.Time
}

// Fetch receives an already authorized canonical repository. It never follows
// redirects, initializes submodules, checks out files or runs repository hooks.
func (s *Store) Fetch(ctx context.Context, repo string, o FetchOptions) error {
	_, err := s.FetchSelection(ctx, repo, o)
	return err
}

func (s *Store) FetchSelection(ctx context.Context, repo string, o FetchOptions) (string, error) {
	var selected string
	err := s.fetch(ctx, repo, o, &selected)
	return selected, err
}

func (s *Store) fetch(ctx context.Context, repo string, o FetchOptions, selected *string) error {
	if err := ValidateRepo(repo); err != nil {
		return err
	}
	slots := len(o.Branches)
	if o.DefaultBranch {
		slots++
	}
	if (slots < 1 || slots > 8) && o.Revision == "" {
		return contract.Fail("INVALID_BRANCHES", "Choose 1..8 exact branches.", 400)
	}
	if o.Revision != "" && !fullSHA.MatchString(o.Revision) {
		return contract.Fail("INVALID_REVISION", "Use a full commit SHA.", 400)
	}
	for _, b := range o.Branches {
		if ValidateRevision(b) != nil || strings.HasPrefix(b, "refs/") || fullSHA.MatchString(b) {
			return contract.Fail("INVALID_BRANCH", "Use a short branch name.", 400)
		}
	}
	if !filepath.IsAbs(o.CredentialHelper) || strings.ContainsAny(o.CredentialHelper, " \t\r\n\"'\\") || (o.Token == "" && !o.Anonymous) {
		return contract.Fail("GIT_CREDENTIAL_UNAVAILABLE", "Git credential is not configured.", 503)
	}
	if !strings.HasPrefix(o.Host, "https://") {
		return contract.Fail("CODE_SOURCE_NOT_CONFIGURED", "The repository's code source has no host.", 503)
	}
	if o.Timeout <= 0 || o.Timeout > 60*time.Minute {
		o.Timeout = 15 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	p, pathErr := s.repositoryDir(repo)
	if pathErr != nil {
		return pathErr
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	unlock, err := lockGitWrites(ctx, p)
	if err != nil {
		return err
	}
	defer unlock()
	if o.CheckGrowth != nil {
		if err = o.CheckGrowth(); err != nil {
			return err
		}
	}
	if err = checkFree(s.root, o.MinFreeBytes); err != nil {
		return err
	}
	if _, err = os.Lstat(p); os.IsNotExist(err) {
		// A failed fetch leaves a valid empty bare repository for the next attempt.
		if _, err = s.run(ctx, p, 1024, "init", "--bare", p); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if _, err = s.repoPath(repo); err != nil {
		return err
	}
	removeStaleLocks(p, o.Timeout+time.Minute)
	remote := remoteURL(repo, o.Host)
	if o.DefaultBranch {
		branch, err := s.discoverDefaultBranch(ctx, p, remote, o)
		if err != nil {
			return err
		}
		*selected = branch
		found := false
		for _, b := range o.Branches {
			if b == branch {
				found = true
			}
		}
		if !found {
			o.Branches = append(append([]string(nil), o.Branches...), branch)
		}
	}
	args := fetchConfiguration(o)
	if s.group != "" {
		if err := s.requirePartialClone(ctx, p, remote, o); err != nil {
			return err
		}
		for _, setting := range [][]string{{"remote.origin.url", remote}, {"remote.origin.promisor", "true"}, {"remote.origin.partialclonefilter", "blob:none"}} {
			if _, err = s.run(ctx, p, 1024, "config", setting[0], setting[1]); err != nil {
				return err
			}
		}
	}
	args = append(args, "fetch", "--no-tags", "--force")
	if o.Snapshot {
		args = append(args, "--depth=1")
	}
	if s.group != "" {
		args = append(args, "--filter=blob:none")
	}
	args = append(args, remote)
	if o.Revision != "" {
		args = append(args, "+"+o.Revision+":refs/snapshots/"+o.Revision)
	} else {
		for _, b := range o.Branches {
			args = append(args, "+refs/heads/"+b+":refs/heads/"+b)
		}
	}
	// A local copy missing objects of a commit it still advertises makes the
	// code host skip them, so every fetch fails the same way. Fetch once more
	// without negotiation (--refetch): the host sends the complete snapshot and
	// the copy repairs itself.
	for attempt := 0; ; attempt++ {
		runArgs := args
		if attempt > 0 {
			runArgs = append(append([]string(nil), args...), "--refetch")
		}
		diagnostic, capacity, err := s.runFetch(ctx, p, runArgs, credentialEnv(remote, o), o)
		if capacity != nil {
			return capacity
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			if attempt > 0 {
				slog.Warn("git_local_objects_repaired", "repo", repo)
			}
			break
		}
		if attempt == 0 && missingLocalObjects(diagnostic) {
			slog.Warn("git_local_objects_missing", "repo", repo, "detail", diagnosticTail(diagnostic))
			continue
		}
		return remoteFailure(diagnostic, "GIT_FETCH_FAILED", "Git fetch failed; check access and connectivity.")
	}
	if o.CheckGrowth != nil {
		if err = o.CheckGrowth(); err != nil {
			return err
		}
	}
	return checkFree(s.root, o.MinFreeBytes)
}

// VolumeSpace reports the size, the space available to the service and the
// used space of the volume holding path, as df counts them: fragment units,
// used = total − free blocks (the root reserve is neither used nor available
// to the service). It never underflows when a network or quota file system
// reports more free than total blocks.
func VolumeSpace(path string) (total, free, used uint64, err error) {
	var st syscall.Statfs_t
	if err = syscall.Statfs(path, &st); err != nil {
		return 0, 0, 0, err
	}
	unit := uint64(st.Frsize)
	if unit == 0 {
		unit = uint64(st.Bsize)
	}
	total, free = uint64(st.Blocks)*unit, uint64(st.Bavail)*unit
	if st.Blocks > st.Bfree {
		used = uint64(st.Blocks-st.Bfree) * unit
	}
	return total, free, used, nil
}

func checkFree(root string, min uint64) error {
	_, free, used, err := VolumeSpace(root)
	if err != nil {
		return err
	}
	available := free
	// Network storage may report a nominal size far above what this service
	// is allocated: the configured allocation bounds writes as well.
	capacity := uint64(0)
	if read := storageCapacity.Load(); read != nil {
		capacity = (*read)()
	}
	if capacity > 0 {
		allowed := uint64(0)
		if capacity > used {
			allowed = capacity - used
		}
		available = min64(available, allowed)
	}
	if available < min {
		if last := lastStorageWarning.Load(); time.Now().Unix()-last >= 60 && lastStorageWarning.CompareAndSwap(last, time.Now().Unix()) {
			slog.Warn("insufficient_storage", "statfs_free", free, "volume_used", used, "configured_capacity", capacity, "reserve", min)
		}
		return contract.Fail("INSUFFICIENT_STORAGE", "Available disk space is below the preparation reserve.", 503)
	}
	return nil
}

func min64(a, b uint64) uint64 {
	if a < b {
		return a
	}
	return b
}

// storageCapacity reads the storage allocated to the service (0: none
// configured); lastStorageWarning rate-limits the refusal log to one a minute.
var (
	storageCapacity    atomic.Pointer[func() uint64]
	lastStorageWarning atomic.Int64
)

// SetStorageCapacity makes every free-space check also respect the storage
// allocated to the service: available = min(free, allocation − volume used).
func SetStorageCapacity(read func() uint64) {
	if read == nil {
		storageCapacity.Store(nil)
		return
	}
	storageCapacity.Store(&read)
}

// History returns the retained first-parent commits plus the tip. More than the
// explicit cap is an error, never a silently truncated policy window.
func (s *Store) History(ctx context.Context, repo, branch string, days, count int, now time.Time) ([]Commit, error) {
	if days < 0 || days > 365 || count < 0 || count > 4096 || (days == 0) == (count == 0) {
		return nil, contract.Fail("INVALID_RETENTION", "Choose days 1..365 or count 1..4096.", 400)
	}
	sha, err := s.Resolve(ctx, repo, "refs/heads/"+branch)
	if err != nil {
		return nil, err
	}
	p, err := s.repoPath(repo)
	if err != nil {
		return nil, err
	}
	// Read up to one over the configured service ceiling; history outside the
	// window can remain reachable in Git without being query-eligible.
	limit := 250001
	if count > 0 {
		limit = count
	}
	args := []string{"log", "--first-parent", "--format=%H %ct", "--max-count=" + strconv.Itoa(limit), sha, "--"}
	data, err := s.run(ctx, p, 16<<20, args...)
	if err != nil {
		return nil, err
	}
	cutoff := now.Add(-time.Duration(days) * 24 * time.Hour)
	result := []Commit{}
	for i, row := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Fields(row)
		if len(fields) != 2 || !fullSHA.MatchString(fields[0]) {
			return nil, fmt.Errorf("invalid commit metadata")
		}
		n, e := strconv.ParseInt(fields[1], 10, 64)
		if e != nil {
			return nil, e
		}
		ts := time.Unix(n, 0).UTC()
		if count > 0 || i == 0 || !ts.Before(cutoff) {
			result = append(result, Commit{fields[0], ts})
		}
	}
	if days > 0 && (len(strings.Split(strings.TrimSpace(string(data)), "\n")) == limit || len(result) > 4096) {
		return nil, contract.Fail("HISTORY_SCAN_LIMIT", "History exceeds the bounded scan; narrow the retention policy or use a count.", 422)
	}
	return result, nil
}

// runFetch runs one fetch, watching the storage budget and free space; it
// returns Git's diagnostic, a capacity refusal, and the command's error.
func (s *Store) runFetch(parent context.Context, p string, args, env []string, o FetchOptions) (string, error, error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	command := s.command(ctx, p, args...)
	command.Env = append(command.Env, env...)
	command.Stdout = io.Discard
	diagnostic := &prefixTrace{limit: 64 << 10}
	command.Stderr = diagnostic
	done := make(chan struct{})
	var capacity error
	go func() {
		defer close(done)
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if o.CheckGrowth != nil {
					if e := o.CheckGrowth(); e != nil {
						capacity = e
						cancel()
						return
					}
				}
				if e := checkFree(s.root, o.MinFreeBytes); e != nil {
					capacity = e
					cancel()
					return
				}
			}
		}
	}()
	err := command.Run()
	NotePeak(ctx, command.ProcessState)
	cancel()
	<-done
	return diagnostic.String(), capacity, err
}

// missingLocalObjects reports Git's complaints about objects the local copy
// should have but lacks (as opposed to network or access failures).
var missingObjectPattern = regexp.MustCompile(`(?i)missing (blob|tree|commit|tag) object|did not send all necessary objects|object [0-9a-f]{40} is missing|unable to read [0-9a-f]{40}|bad object [0-9a-f]{40}|could not read object`)

func missingLocalObjects(diagnostic string) bool { return missingObjectPattern.MatchString(diagnostic) }

// lockGitWrites serializes the writers of one Git directory on this host:
// fetches and snapshot collection (which rewrites refs, the shallow list and
// packs) must never interleave.
func lockGitWrites(ctx context.Context, p string) (func(), error) {
	real, err := filepath.EvalSymlinks(filepath.Dir(p))
	if err != nil || real != filepath.Dir(p) {
		return nil, errors.New("unsafe repository parent")
	}
	fd, err := syscall.Open(filepath.Join(real, "fetch.lock"), syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { syscall.Flock(fd, syscall.LOCK_UN); syscall.Close(fd) }, nil
		}
		if err != syscall.EWOULDBLOCK {
			syscall.Close(fd)
			return nil, err
		}
		select {
		case <-ctx.Done():
			syscall.Close(fd)
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

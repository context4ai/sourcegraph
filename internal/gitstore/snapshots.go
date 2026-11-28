package gitstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Snapshot reads one commit without traversing its parents.
func (s *Store) Snapshot(ctx context.Context, repo, revision string) (Commit, error) {
	sha, err := s.Resolve(ctx, repo, revision)
	if err != nil {
		return Commit{}, err
	}
	p, err := s.repoPath(repo)
	if err != nil {
		return Commit{}, err
	}
	// log --no-walk reads only the commit object. show -s still loads parents for
	// merges, which a retained snapshot that is no longer a shallow boundary may lack.
	data, err := s.run(ctx, p, 128, "log", "-1", "--no-walk", "--format=%ct", sha, "--")
	if err != nil {
		return Commit{}, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	return Commit{SHA: sha, CommitterTime: time.Unix(n, 0).UTC()}, err
}

// RetainSnapshots cuts parent traversal at each retained commit and reclaims
// unreachable objects. The caller must drain readers of expired snapshots and exclude writers.
// References are installed before changing boundaries; interruption can leak
// bytes but cannot remove a retained snapshot. Re-running finishes collection.
func (s *Store) RetainSnapshots(ctx context.Context, repo string, commits []string, checks ...func() error) error {
	p, err := s.repoPath(repo)
	if err != nil {
		return err
	}
	if len(commits) == 0 || len(commits) > 4096 {
		return errors.New("invalid snapshot retention set")
	}
	unlock, err := lockGitWrites(ctx, p)
	if err != nil {
		return err
	}
	defer unlock()
	sortedCommits := append([]string(nil), commits...)
	sort.Strings(sortedCommits)
	marker := []byte(strings.Join(sortedCommits, "\n") + "\n")
	markerPath := filepath.Join(p, retentionMarker)
	// The marker records the last rewrite; a skipped rewrite leaves it as is
	// (see retentionDue).
	needsPack, err := retentionDue(markerPath, commits, time.Now(), s.retiredWaiting(p))
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, sha := range commits {
		if !fullSHA.MatchString(sha) {
			return errors.New("invalid retained commit")
		}
		if _, err := s.Snapshot(ctx, repo, sha); err != nil {
			return err
		}
		keep[sha] = true
	}
	shas := make([]string, 0, len(keep))
	for sha := range keep {
		if _, err = s.run(ctx, p, 1024, "update-ref", "refs/snapshots/"+sha, sha); err != nil {
			return err
		}
		shas = append(shas, sha)
	}
	sort.Strings(shas)
	// Every kept commit is a root. Parent commits are not needed for snapshot reads.
	tmp := filepath.Join(p, "shallow.snapshots")
	if err = os.WriteFile(tmp, []byte(strings.Join(shas, "\n")+"\n"), 0600); err != nil {
		return err
	}
	if err = os.Rename(tmp, filepath.Join(p, "shallow")); err != nil {
		return err
	}
	refs, err := s.run(ctx, p, 2<<20, "for-each-ref", "--format=%(refname) %(objectname)")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(refs)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return errors.New("invalid reference")
		}
		if !keep[fields[1]] {
			if _, err = s.run(ctx, p, 1024, "update-ref", "-d", fields[0]); err != nil {
				return err
			}
		}
	}
	if _, err = s.run(ctx, p, 1024, "reflog", "expire", "--expire=now", "--all"); err != nil {
		return err
	}
	if !needsPack {
		return nil
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	if s.packGate != nil {
		release, err := s.packGate(ctx)
		if err != nil {
			return err
		}
		defer release()
	}
	repackCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Promisor repack deliberately retains unreachable remote objects. Build a
	// reachable-only replacement pack instead, publishing it before removing old packs.
	oldPacks, err := filepath.Glob(filepath.Join(p, "objects", "pack", "pack-*.pack"))
	if err != nil {
		return err
	}
	// Only path-group copies are partial clones whose missing blobs the host
	// promises. A full copy must contain every object of a kept commit: if one
	// is missing, fail and keep the old packs rather than publish a pack
	// without it and delete the packs that may still hold it.
	missing := "--missing=error"
	if s.group != "" {
		missing = "--missing=allow-promisor"
	}
	command := s.command(repackCtx, p, "pack-objects", "--revs", missing, "--non-empty", filepath.Join(p, "objects", "pack", "pack"))
	command.Stdin = strings.NewReader(strings.Join(shas, "\n") + "\n")
	output := &limitWriter{limit: 1024}
	command.Stdout = output
	command.Stderr = io.Discard
	done := make(chan struct{})
	finished := make(chan struct{})
	var capacity error
	go func() {
		defer close(finished)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-repackCtx.Done():
				return
			case <-ticker.C:
				for _, check := range checks {
					if e := check(); e != nil {
						capacity = e
						cancel()
						return
					}
				}
			}
		}
	}()
	err = command.Run()
	NotePeak(ctx, command.ProcessState)
	close(done)
	<-finished
	if capacity != nil {
		return capacity
	}
	if err != nil {
		return err
	}
	packID := strings.TrimSpace(output.String())
	if !fullSHA.MatchString(packID) {
		return errors.New("invalid replacement pack identity")
	}
	base := filepath.Join(p, "objects", "pack", "pack-"+packID)
	if s.group != "" {
		if err = os.WriteFile(base+".promisor", nil, 0600); err != nil {
			return err
		}
	}
	// A stale multi-pack index must not refer to packs about to be removed.
	if err = os.Remove(filepath.Join(p, "objects", "pack", "multi-pack-index")); err != nil && !os.IsNotExist(err) {
		return err
	}
	var replaced []string
	for _, old := range oldPacks {
		oldBase := strings.TrimSuffix(old, ".pack")
		if oldBase == base {
			continue
		}
		replaced = append(replaced, oldBase)
	}
	if s.retireDelay > 0 {
		// Other instances may be reading the old packs: keep them under their
		// own names and delete them after the delay (never rename them).
		if err = retirePacks(p, replaced, filepath.Base(base), time.Now()); err != nil {
			return err
		}
	} else {
		// Reader processes may hold the old packs open: close them first.
		s.readers.closeUnder(p)
		for _, oldBase := range replaced {
			if err = removePack(oldBase); err != nil {
				return err
			}
		}
	}
	expire := "--expire=now"
	if s.retireDelay > 0 {
		expire = fmt.Sprintf("--expire=%d.seconds.ago", int(s.retireDelay.Seconds()))
	}
	if _, err = s.run(ctx, p, 4096, "prune", expire); err != nil {
		return err
	}
	// Written atomically: a torn marker would hide or repeat collection.
	tmpMarker := markerPath + ".tmp"
	if err = os.WriteFile(tmpMarker, marker, 0600); err != nil {
		return err
	}
	return os.Rename(tmpMarker, markerPath)
}

// retiredWaiting reports whether packs replaced by the last rewrite still
// wait for their retire delay (another rewrite now would hold a third copy).
func (s *Store) retiredWaiting(p string) bool {
	records, err := readRetired(p)
	if err != nil {
		return false // an unreadable record must not block collection for good
	}
	for _, at := range records {
		if time.Since(at) < s.retireDelay {
			return true
		}
	}
	return false
}

// CheckFree enforces the global preparation reserve during snapshot collection.
func (s *Store) CheckFree(min uint64) error { return checkFree(s.root, min) }

func removePack(base string) error {
	for _, ext := range []string{".pack", ".idx", ".rev", ".bitmap", ".promisor", ".mtimes", ".keep"} {
		if err := os.Remove(base + ext); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

const retiredPacksFile = "retired-packs"

// retirePacks records when packs were replaced; an existing record keeps its
// original time. The active pack is never retired: a rewrite of the same
// objects produces the same pack name, which an earlier rewrite may have
// retired (it would otherwise be removed after the delay, losing every object).
func retirePacks(p string, bases []string, active string, now time.Time) error {
	records, err := readRetired(p)
	if err != nil {
		return err
	}
	delete(records, active)
	for _, b := range bases {
		name := filepath.Base(b)
		if _, ok := records[name]; !ok {
			records[name] = now
		}
	}
	return writeRetired(p, records)
}

func readRetired(p string) (map[string]time.Time, error) {
	records := map[string]time.Time{}
	data, err := os.ReadFile(filepath.Join(p, retiredPacksFile))
	if os.IsNotExist(err) {
		return records, nil
	}
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || !strings.HasPrefix(f[0], "pack-") {
			continue
		}
		n, err := strconv.ParseInt(f[1], 10, 64)
		if err == nil {
			records[f[0]] = time.Unix(n, 0)
		}
	}
	return records, nil
}

func writeRetired(p string, records map[string]time.Time) error {
	names := make([]string, 0, len(records))
	for name := range records {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		fmt.Fprintf(&b, "%s %d\n", name, records[name].Unix())
	}
	tmp := filepath.Join(p, retiredPacksFile+".tmp")
	if err := os.WriteFile(tmp, []byte(b.String()), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(p, retiredPacksFile))
}

// ReapRetiredPacks deletes packs replaced longer ago than the retire delay.
// The caller holds the repository's write lease.
func (s *Store) ReapRetiredPacks(ctx context.Context, repo string) (int, error) {
	if s.retireDelay <= 0 {
		return 0, nil
	}
	p, err := s.repositoryDir(repo)
	if err != nil {
		return 0, err
	}
	if records, err := readRetired(p); err != nil || len(records) == 0 {
		return 0, err
	}
	// The record is rewritten under the repository's Git write lock, as
	// RetainSnapshots appends to it (on another instance too); a busy lock
	// leaves the packs to the next round.
	locked, err := s.repoPath(repo)
	if err != nil {
		return 0, err
	}
	wait, cancel := context.WithTimeout(ctx, time.Second)
	unlock, err := lockGitWrites(wait, locked)
	cancel()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return 0, nil
		}
		return 0, err
	}
	defer unlock()
	records, err := readRetired(p)
	if err != nil || len(records) == 0 {
		return 0, err
	}
	removed := 0
	for name, at := range records {
		if time.Since(at) < s.retireDelay {
			continue
		}
		if err = removePack(filepath.Join(p, "objects", "pack", name)); err != nil {
			return removed, err
		}
		delete(records, name)
		removed++
	}
	if removed > 0 {
		err = writeRetired(p, records)
	}
	return removed, err
}

// RetiredPackFiles lists the files of packs in gitDir that were replaced and
// wait for the retire delay before removal (they still take disk space but
// no current snapshot needs them).
func RetiredPackFiles(gitDir string) (map[string]bool, error) {
	records, err := readRetired(gitDir)
	if err != nil {
		return nil, err
	}
	files := map[string]bool{}
	for name := range records {
		for _, ext := range []string{".pack", ".idx", ".rev", ".bitmap", ".promisor", ".mtimes", ".keep"} {
			files[filepath.Join(gitDir, "objects", "pack", name+ext)] = true
		}
	}
	return files, nil
}

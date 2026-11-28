package gitstore

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

const retentionMarker = "snapshot-retention"

// InvalidateRetention removes the retention marker before snapshots are
// revoked, so the next RetainSnapshots repacks and RetentionPending reports
// work until a collection succeeds and writes a new marker.
func (s *Store) InvalidateRetention(repo string) error {
	dir, err := s.repositoryDir(repo)
	if err != nil {
		return err
	}
	// Only a repository directory that does not exist yet has no marker to
	// invalidate; access or validation failures must stop the revocation.
	if _, err = os.Lstat(dir); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	p, err := s.repoPath(repo)
	if err != nil {
		return err
	}
	if err = os.Remove(filepath.Join(p, retentionMarker)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// RetentionPending reports whether Git objects await collection now (see
// retentionDue): the marker is missing (invalidated before an eviction, or
// never written), or the last rewrite is a day old and a commit it kept has
// left since (or a week old). A repository directory that does not exist has
// nothing to collect. Any other failure to inspect is returned, so callers
// can tell "nothing to do" from "cannot check". It never runs Git.
func (s *Store) RetentionPending(repo string, commits []string) (bool, error) {
	if len(commits) == 0 {
		return false, nil
	}
	dir, err := s.repositoryDir(repo)
	if err != nil {
		return false, err
	}
	if _, err = os.Lstat(dir); os.IsNotExist(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	p, err := s.repoPath(repo)
	if err != nil {
		return false, err
	}
	return retentionDue(filepath.Join(p, retentionMarker), commits, time.Now(), s.retiredWaiting(p))
}

// The marker lists the commits kept by the last rewrite; its modification
// time is when that rewrite finished. Rewriting is the most expensive Git
// operation and, with the pack retire delay, briefly doubles a repository's
// packs on shared storage, so it runs at most daily and only when there is
// something to reclaim: commits left since the last rewrite, or a week
// passed (objects left behind by interrupted fetches), and not while the packs
// the last rewrite replaced still wait for their retire delay. A missing
// marker (the first collection, or an eviction that needs the space now)
// rewrites at once.
const (
	retentionRewriteInterval = 24 * time.Hour
	retentionRewriteMaxAge   = 7 * 24 * time.Hour
)

func retentionDue(markerPath string, commits []string, now time.Time, retiredWaiting bool) (bool, error) {
	previous, err := os.ReadFile(markerPath)
	if os.IsNotExist(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if retiredWaiting {
		return false, nil // the packs the last rewrite replaced are still on disk
	}
	info, err := os.Stat(markerPath)
	if err != nil {
		return false, err
	}
	age := now.Sub(info.ModTime())
	if age < retentionRewriteInterval {
		return false, nil
	}
	if age >= retentionRewriteMaxAge {
		return true, nil
	}
	current := map[string]bool{}
	for _, sha := range commits {
		current[sha] = true
	}
	for _, sha := range strings.Fields(string(previous)) {
		if !current[sha] {
			return true, nil
		}
	}
	return false, nil
}

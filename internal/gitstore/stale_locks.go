package gitstore

import (
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// removeStaleLocks deletes Git lock files (shallow.lock, packed-refs.lock,
// refs/**.lock, ...) older than maxAge in a bare repository. A process killed
// mid-fetch (an instance restart) leaves them behind and Git then refuses
// every later fetch. The caller holds fetch.lock and every Git command is
// bounded by the fetch timeout, so a lock older than that has no live owner.
func removeStaleLocks(dir string, maxAge time.Duration) {
	cutoff := time.Now().Add(-maxAge)
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != dir && filepath.Dir(path) == dir && d.Name() != "refs" {
				return filepath.SkipDir // only the top level and refs/ hold Git's locks
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".lock") || !d.Type().IsRegular() {
			return nil
		}
		if info, e := d.Info(); e == nil && info.ModTime().Before(cutoff) {
			if os.Remove(path) == nil {
				slog.Warn("stale_git_lock_removed", "path", path, "age_seconds", int(time.Since(info.ModTime()).Seconds()))
			}
		}
		return nil
	})
}

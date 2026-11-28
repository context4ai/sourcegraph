package service

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
)

var errDiskChanged = errors.New("repository changed during disk measurement")

func (s *Service) diskSignal() chan struct{} {
	s.diskWakeOnce.Do(func() { s.diskWake = make(chan struct{}, 1) })
	return s.diskWake
}

func (s *Service) wakeDiskUsage() {
	select {
	case s.diskSignal() <- struct{}{}:
	default:
	}
}

// Successful workers persist one pending bit, never walk disks in the request
// or preparation path. One scanner coalesces notifications, retries failures,
// and backfills existing repositories after startup. No unbounded goroutines.
func (s *Service) runDiskUsage(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		after := ""
		for ctx.Err() == nil {
			rows, err := s.DB.List(ctx, after, 100)
			if err != nil {
				break
			}
			for _, r := range rows {
				after = r.ID
				if !s.canWrite(r.ID) {
					continue
				}
				if r.Deleted || (!r.DiskUsagePending && r.DiskUsage != nil && r.DiskUsage.StorageID == s.storageID()) || (r.ObservedAt.IsZero() && len(r.Scopes) == 0) {
					continue
				}
				// A failed sample leaves the last good value and pending bit unchanged.
				budget, cancel := context.WithTimeout(ctx, 2*time.Minute)
				_ = s.sampleDiskUsage(budget, r.Name)
				cancel()
			}
			if len(rows) < 100 {
				break
			}
		}
		s.refreshStorageSummary(ctx)
		select {
		case <-ctx.Done():
			return
		case <-s.diskSignal():
		case <-tick.C:
		}
	}
}

func (s *Service) sampleDiskUsage(ctx context.Context, name string) error {
	// Protect the configured disk root, not the global query lock. Fetch, index,
	// deletion and queries may continue; revision CAS rejects a changing sample.
	if !s.preparation.TryRLock() {
		return errDiskChanged
	}
	defer s.preparation.RUnlock()
	r, err := s.DB.Get(ctx, name)
	if err != nil {
		return err
	}
	if r.Deleted || s.markStorage(r).StorageMissing {
		return errDiskChanged
	}
	revision := r.Revision
	split, err := s.measureRepositoryParts(ctx, r)
	if err != nil {
		return err
	}
	sample := &control.DiskUsage{Bytes: split.total(), GitBytes: split.git, GitPendingBytes: split.gitPending, IndexBytes: split.index, IndexPendingBytes: split.indexPending, SampledAt: time.Now().UTC(), StorageID: s.storageID()}
	_, err = control.Mutate(ctx, s.DB, name, func(current *control.Repository) error {
		if current.Deleted || current.Revision != revision {
			return errDiskChanged
		}
		current.DiskUsage = sample
		current.DiskUsagePending = false
		return nil
	})
	return err
}

// repositoryParts is a repository's disk usage by kind (allocated bytes).
type repositoryParts struct {
	git, gitPending, index, indexPending int64
}

func (p repositoryParts) total() int64 { return p.git + p.gitPending + p.index + p.indexPending }

// measureRepositoryParts measures a repository's Git directories and index
// generations, separating what current snapshots use from what only waits for
// removal: replaced packs and retired Git directory generations (kept for the
// retire delay because other instances may still read them), and index
// generations no retained version references (collection removes them).
// Hard-linked files are counted once, in the first (current) place found.
func (s *Service) measureRepositoryParts(ctx context.Context, r control.Repository) (repositoryParts, error) {
	var parts repositoryParts
	base, err := gitstore.RepositoryBase(s.gitRoot(), r.Name)
	if err != nil {
		return parts, err
	}
	current, err := gitstore.RepositoryDirAt(s.gitRoot(), r.Name, r.GitEpoch)
	if err != nil {
		return parts, err
	}
	// The current generation: bare.git and groups/<id>/bare.git next to it.
	roots := []string{current, filepath.Join(filepath.Dir(current), "groups")}
	if r.GitEpoch == 0 {
		roots = []string{current, filepath.Join(base, "groups")}
	}
	gitDirs := []string{current}
	if groups, err := os.ReadDir(roots[1]); err == nil {
		for _, g := range groups {
			gitDirs = append(gitDirs, filepath.Join(roots[1], g.Name(), "bare.git"))
		}
	}
	retired := map[string]bool{}
	for _, dir := range gitDirs {
		files, err := gitstore.RetiredPackFiles(dir)
		if err != nil {
			return parts, err
		}
		for f := range files {
			retired[f] = true
		}
	}
	seen := map[[2]uint64]bool{}
	for _, root := range roots {
		err := walkAllocated(ctx, root, seen, nil, func(path string, n int64) {
			if retired[path] {
				parts.gitPending += n
			} else {
				parts.git += n
			}
		})
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return parts, err
		}
	}
	// Everything else under the base belongs to retired generations.
	skip := map[string]bool{roots[0]: true, roots[1]: true}
	if r.GitEpoch != 0 {
		skip[filepath.Dir(current)] = true
	}
	err = walkAllocated(ctx, base, seen, skip, func(_ string, n int64) { parts.gitPending += n })
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return parts, err
	}
	referenced := map[uint32]bool{}
	for _, v := range r.Versions {
		referenced[v.Generation] = true
	}
	for _, scope := range r.Scopes {
		for _, v := range scope.Versions {
			referenced[v.Generation] = true
		}
	}
	artifacts, err := s.repositoryArtifacts(ctx, r.Name)
	if err != nil {
		return parts, err
	}
	for _, a := range artifacts {
		live := referenced[a.Target.RepositoryID]
		files := []string{filepath.Join(s.Root, "manifests", strconv.FormatUint(uint64(a.Target.RepositoryID), 10)+".json")}
		for _, shard := range a.Shards {
			files = append(files, filepath.Join(s.Root, "index", shard))
		}
		for _, f := range files {
			err := walkAllocated(ctx, f, seen, nil, func(_ string, n int64) {
				if live {
					parts.index += n
				} else {
					parts.indexPending += n
				}
			})
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return parts, err
			}
		}
	}
	return parts, nil
}

// walkAllocated reports the allocated size of every regular file and
// directory under root (skipping the given directories), counting each inode
// once across calls sharing seen. Symlinks are not followed.
func walkAllocated(ctx context.Context, root string, seen map[[2]uint64]bool, skip map[string]bool, add func(path string, n int64)) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if skip[path] && entry.IsDir() {
			return filepath.SkipDir
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() && !info.IsDir() {
			return nil
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return errors.New("allocated disk measurement unsupported")
		}
		key := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
		if !seen[key] {
			seen[key] = true
			add(path, st.Blocks*512)
		}
		return nil
	})
}

type diskMeter struct {
	bytes int64
	seen  map[[2]uint64]bool
}

// Allocated blocks, not logical file length. Do not follow symlinks and count
// hardlinked inodes only once within this repository (including all groups).
func (m *diskMeter) walk(ctx context.Context, root string) error {
	return filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() && !info.IsDir() {
			return nil
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return errors.New("allocated disk measurement unsupported")
		}
		key := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
		if !m.seen[key] {
			m.seen[key] = true
			m.bytes += st.Blocks * 512
		}
		return nil
	})
}

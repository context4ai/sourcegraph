package gitstore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

var looseDir = regexp.MustCompile(`^[0-9a-f]{2}$`)
var looseName = regexp.MustCompile(`^[0-9a-f]{38}$`)

// IsolationResult describes one isolated Git directory.
type IsolationResult struct {
	Packs   int
	Loose   int
	Missing []string // retained commits whose objects are not readable
}

// CreateEpoch reserves a new, unused Git directory generation for repo at or
// above min and returns it. Creation is exclusive on the server (mkdir), so two
// writers never share a generation even when directory listings lag.
func (s *Store) CreateEpoch(repo string, min int) (int, error) {
	base, err := RepositoryBase(s.root, repo)
	if err != nil {
		return 0, err
	}
	if err = os.MkdirAll(base, 0755); err != nil {
		return 0, err
	}
	n := min
	if entries, err := os.ReadDir(base); err == nil {
		for _, e := range entries {
			var k int
			if _, err := fmt.Sscanf(e.Name(), "git-%d", &k); err == nil && k >= n {
				n = k + 1
			}
		}
	}
	for i := 0; i < 64; i++ {
		err = os.Mkdir(filepath.Join(base, fmt.Sprintf("git-%d", n)), 0755)
		if err == nil {
			return n, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return 0, err
		}
		n++
	}
	return 0, errors.New("no free Git directory generation")
}

// Isolate fills Git directory generation `to` (created by CreateEpoch) from
// generation `from`, for this store's repository or path group. Finished object
// files (packs with their index, loose objects) are hard-linked: they are never
// modified in place, and a hard link keeps them readable when a previous writer
// that may still be running deletes its own names. Refs and the shallow
// boundary are not copied (a running writer may be rewriting them); they are
// written from `commits`, the retained snapshots recorded in the database.
func (s *Store) Isolate(ctx context.Context, repo string, from, to int, commits []string) (IsolationResult, error) {
	var result IsolationResult
	src, err := s.AtEpoch(from).repositoryDir(repo)
	if err != nil {
		return result, err
	}
	dst, err := s.AtEpoch(to).repositoryDir(repo)
	if err != nil {
		return result, err
	}
	if _, err = os.Stat(filepath.Join(src, "objects")); errors.Is(err, fs.ErrNotExist) {
		return result, nil // never fetched: the next fetch creates the directory
	}
	if err = os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return result, err
	}
	if _, err = s.run(ctx, dst, 4096, "init", "--bare", "--quiet"); err != nil {
		return result, err
	}
	if config, err := os.ReadFile(filepath.Join(src, "config")); err == nil {
		if err = os.WriteFile(filepath.Join(dst, "config"), config, 0644); err != nil {
			return result, err
		}
	}
	// Packs: the index is written last by Git, so a pack with an index is
	// complete. Link the pack first; drop it again if its index vanished.
	idx, _ := filepath.Glob(filepath.Join(src, "objects", "pack", "pack-*.idx"))
	for _, i := range idx {
		if err = ctx.Err(); err != nil {
			return result, err
		}
		base := strings.TrimSuffix(filepath.Base(i), ".idx")
		from := filepath.Join(src, "objects", "pack", base)
		to := filepath.Join(dst, "objects", "pack", base)
		if err = link(from+".pack", to+".pack"); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return result, err
		}
		if err = link(from+".idx", to+".idx"); err != nil {
			os.Remove(to + ".pack")
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return result, err
		}
		for _, ext := range []string{".rev", ".bitmap", ".promisor"} {
			if err = link(from+ext, to+ext); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return result, err
			}
		}
		result.Packs++
	}
	dirs, _ := os.ReadDir(filepath.Join(src, "objects"))
	for _, d := range dirs {
		if !d.IsDir() || !looseDir.MatchString(d.Name()) {
			continue
		}
		files, _ := os.ReadDir(filepath.Join(src, "objects", d.Name()))
		for _, f := range files {
			if !looseName.MatchString(f.Name()) {
				continue
			}
			if err = os.MkdirAll(filepath.Join(dst, "objects", d.Name()), 0755); err != nil {
				return result, err
			}
			err = link(filepath.Join(src, "objects", d.Name(), f.Name()), filepath.Join(dst, "objects", d.Name(), f.Name()))
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return result, err
			}
			if err == nil {
				result.Loose++
			}
		}
	}
	var kept []string
	for _, sha := range commits {
		if !fullSHA.MatchString(sha) {
			return result, errors.New("invalid retained commit")
		}
		if _, err := s.run(ctx, dst, 128, "cat-file", "-e", sha+"^{tree}"); err != nil {
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			result.Missing = append(result.Missing, sha)
			continue
		}
		kept = append(kept, sha)
	}
	sort.Strings(kept)
	if len(kept) > 0 {
		var b strings.Builder
		for _, sha := range kept {
			fmt.Fprintf(&b, "update refs/snapshots/%s %s\n", sha, sha)
		}
		c := s.command(ctx, dst, "update-ref", "--stdin")
		c.Stdin = strings.NewReader(b.String())
		if err = c.Run(); err != nil {
			return result, fmt.Errorf("write isolated refs: %w", err)
		}
		lines := strings.Join(kept, "\n") + "\n"
		if err = os.WriteFile(filepath.Join(dst, "shallow"), []byte(lines), 0600); err != nil {
			return result, err
		}
		// The retained set is current: no full repack is needed right away.
		if err = os.WriteFile(filepath.Join(dst, "snapshot-retention"), []byte(lines), 0600); err != nil {
			return result, err
		}
	}
	return result, nil
}

func link(from, to string) error {
	err := os.Link(from, to)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if errors.Is(err, syscall.EXDEV) {
		return fmt.Errorf("hard link across filesystems: %w", err)
	}
	return err
}

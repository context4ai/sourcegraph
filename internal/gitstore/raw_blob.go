package gitstore

import (
	"context"
	"errors"
	"sort"
	"strings"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/stagetime"
)

// RawFile is a file's raw bytes at a commit, as `git cat-file <commit>:<path>`
// gives them: a symlink is its own blob (the link target), never followed.
type RawFile struct {
	Path    string
	Commit  string
	BlobOID string
	Kind    string // file or symlink
	Data    []byte
}

// RawFile reads commit:path without following links, text checks or plugins.
// A path absent from the commit's tree (also below a symlinked directory) is
// FILE_NOT_FOUND; a directory or submodule NOT_A_FILE; a file above max
// FILE_TOO_LARGE (413); a file within max but above budget (what is left of
// a batch) READ_BUDGET_EXCEEDED; an object not local GIT_OBJECT_NOT_HYDRATED.
// Sizes are checked before any content is read.
func (s *Store) RawFile(ctx context.Context, repo, commit, path string, max, budget int64) (RawFile, error) {
	out := RawFile{Path: path, Commit: commit}
	if err := ValidatePath(path, false); err != nil {
		return out, err
	}
	if !s.allows(path, false) {
		return out, contract.Fail("PATH_NOT_INDEXED", "Path is outside the registered scope.", 404)
	}
	stagetime.Enter(ctx, "git_open")
	p, pooled, err := s.fixedReader(ctx, repo, commit)
	if err != nil {
		return out, err
	}
	oversize := func(size int64) error {
		if size > max {
			return contract.Fail("FILE_TOO_LARGE", "File exceeds the raw read limit.", 413)
		}
		return contract.Fail("READ_BUDGET_EXCEEDED", "Batch content budget reached; read this file in a new batch.", 422)
	}
	limit := min(max, budget)
	if pooled {
		data, info, large, ok, err := s.readers.blob(ctx, p, commit, path, limit, true, s.commandTimeout(ctx))
		if err != nil {
			return out, err
		}
		if large {
			return out, oversize(info.size)
		}
		if ok {
			out.BlobOID, out.Data, out.Kind = info.oid, data, "file"
			if info.symlink() {
				out.Kind = "symlink"
			}
			return out, nil
		}
	}
	// One-shot: the tree entry decides missing, directory or submodule
	// before any object is read.
	stagetime.Enter(ctx, "git_resolve")
	// Without sizes: ls-tree -l cannot size an object that is not local.
	e, err := s.treeEntry(ctx, p, commit, path)
	if err != nil {
		return out, err
	}
	if e.Kind != "file" && e.Kind != "symlink" {
		return out, contract.Fail("NOT_A_FILE", "Path is a directory or submodule.", 422)
	}
	if e.Size == nil {
		stagetime.Enter(ctx, "git_size")
		sizes, err := s.blobSizes(ctx, p, []Entry{e})
		if err != nil {
			return out, err
		}
		size, ok := sizes[e.BlobOID]
		if !ok {
			return out, contract.Fail("GIT_OBJECT_NOT_HYDRATED", "Target object is unavailable; prepare this scope.", 503)
		}
		e.Size = &size
	}
	if *e.Size > limit {
		return out, oversize(*e.Size)
	}
	stagetime.Enter(ctx, "git_content")
	data, err := s.prefix(ctx, p, e.BlobOID, int(*e.Size)+1)
	if err != nil {
		return out, err
	}
	if int64(len(data)) != *e.Size {
		return out, contract.Fail("GIT_OPERATION_FAILED", "Git object size differs from its tree entry.", 500)
	}
	out.BlobOID, out.Kind, out.Data = e.BlobOID, e.Kind, data
	return out, nil
}

// MaxDirectoryOutput bounds one recursive directory listing's Git output.
const MaxDirectoryOutput = 8 << 20

// Directories lists every directory below prefix at commit, recursively
// ("" is the root), as repository-relative paths in byte order. Files,
// symlinks and submodules are not listed. A prefix that is not a directory is
// NOT_A_DIRECTORY; a missing one FILE_NOT_FOUND; a listing over
// MaxDirectoryOutput DIRECTORY_LIMIT.
func (s *Store) Directories(ctx context.Context, repo, commit, prefix string) ([]string, error) {
	if err := ValidatePath(prefix, true); err != nil {
		return nil, err
	}
	if !s.allows(prefix, true) {
		return nil, contract.Fail("PATH_NOT_INDEXED", "Path is outside the registered scope.", 404)
	}
	stagetime.Enter(ctx, "git_open")
	p, _, err := s.fixedReader(ctx, repo, commit)
	if err != nil {
		return nil, err
	}
	if prefix != "" {
		stagetime.Enter(ctx, "git_resolve")
		e, err := s.treeEntry(ctx, p, commit, prefix)
		if err != nil {
			return nil, err
		}
		if e.Kind != "directory" {
			return nil, contract.Fail("NOT_A_DIRECTORY", "Path is not a directory.", 422)
		}
	}
	stagetime.Enter(ctx, "git_tree")
	data, err := s.run(ctx, p, MaxDirectoryOutput, "ls-tree", "-r", "-d", "--name-only", "-z", commit+":"+prefix)
	if err != nil {
		if errorCodeOf(err) == "GIT_OUTPUT_LIMIT" {
			return nil, contract.Fail("DIRECTORY_LIMIT", "The directory has too many subdirectories to list at once; list narrower prefixes.", 422)
		}
		return nil, err
	}
	dirs := []string{}
	for _, raw := range strings.Split(string(data), "\x00") {
		if raw == "" {
			continue
		}
		path := raw
		if prefix != "" {
			path = prefix + "/" + raw
		}
		if ValidatePath(path, false) != nil {
			return nil, contract.Fail("UNSUPPORTED_PATH_ENCODING", "A directory path cannot be represented.", 422)
		}
		if s.allows(path, true) {
			dirs = append(dirs, path)
		}
	}
	sort.Strings(dirs)
	return dirs, nil
}

// HasCommit reports whether commit's objects are local (false for a commit
// the repository does not have).
func (s *Store) HasCommit(ctx context.Context, repo, commit string) (bool, error) {
	_, _, err := s.fixedReader(ctx, repo, commit)
	if errorCodeOf(err) == "REVISION_NOT_FOUND" {
		return false, nil
	}
	return err == nil, err
}

func errorCodeOf(err error) string {
	var ce *contract.Error
	if errors.As(err, &ce) {
		return ce.Code
	}
	return ""
}

package gitstore

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/stagetime"
)

// Reader retains a checked immutable commit and scope. The service must hold its
// storage lock for the reader's lifetime, just as it does for individual reads.
type Reader struct {
	store  *Store
	path   string
	commit string
	// pooled: the commit was confirmed by the store's reader pool, which
	// then also serves this reader's regular files (readPooled).
	pooled bool
}

func (s *Store) OpenReader(ctx context.Context, repo, commit string) (*Reader, error) {
	p, pooled, err := s.fixedReader(ctx, repo, commit)
	if err != nil {
		return nil, err
	}
	return &Reader{store: s, path: p, commit: commit, pooled: pooled}, nil
}

func ValidateReadRange(path string, start, end int) error {
	if err := ValidatePath(path, false); err != nil {
		return err
	}
	if start < 1 || end < start {
		return contract.Fail("INVALID_LINE_RANGE", fmt.Sprintf("Invalid line range %d..%d: start_line must be positive and end_line must be >= start_line. Bounds are inclusive; at most %d lines are returned per read (%d per batch item).", start, end, MaxReadLines, MaxBatchItemLines), 400)
	}
	return nil
}

func (s *Store) Read(ctx context.Context, repo, commit, path string, start, end int) (File, error) {
	result := File{Path: path, Commit: commit, Encoding: "utf-8"}
	if err := ValidateReadRange(path, start, end); err != nil {
		return result, err
	}
	if !s.allows(path, false) {
		return result, contract.Fail("PATH_NOT_INDEXED", "Path is outside the registered scope.", 404)
	}
	stagetime.Enter(ctx, "git_open")
	r, err := s.OpenReader(ctx, repo, commit)
	if err != nil {
		return result, err
	}
	return r.read(ctx, path, start, end, MaxReadBytes, false)
}

// Read uses the caller's remaining raw-content budget, returning complete lines
// only. Budget truncation can return both usable File metadata and an error.
func (r *Reader) Read(ctx context.Context, path string, start, end, maxBytes int) (File, error) {
	return r.read(ctx, path, start, end, maxBytes, true)
}

func (r *Reader) read(ctx context.Context, path string, start, end, maxBytes int, batch bool) (File, error) {
	result := File{Path: path, Commit: r.commit, Encoding: "utf-8"}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if err := ValidateReadRange(path, start, end); err != nil {
		return result, err
	}
	if !r.store.allows(path, false) {
		return result, contract.Fail("PATH_NOT_INDEXED", "Path is outside the registered scope.", 404)
	}
	if maxBytes < 1 || maxBytes > MaxReadBytes {
		return result, contract.Fail("INVALID_READ_BUDGET", "Use a positive read budget no greater than 256 KiB.", 400)
	}
	if r.pooled {
		if f, handled, err := r.readPooled(ctx, path, start, end, maxBytes, batch); handled {
			return f, err
		}
	}
	stagetime.Enter(ctx, "git_resolve")
	e, err := r.store.resolvePath(ctx, r.path, "", r.commit, path, nil)
	if err != nil && LinkErrorCode(err) != "" {
		raw, rawErr := r.store.entry(ctx, r.path, r.commit, path)
		if rawErr == nil && raw.Kind == "symlink" {
			result.FollowError = LinkErrorCode(err)
			e, err = raw, nil
		}
	}
	if err != nil {
		return result, err
	}
	if !r.store.allows(e.Path, false) {
		return result, contract.Fail("PATH_NOT_INDEXED", "Link target is outside this snapshot coverage.", 409)
	}
	if e.Path != path {
		result.Path, result.Via = e.Path, path
	}
	result.BlobOID, result.Kind = e.BlobOID, e.Kind
	if e.Kind == "submodule" {
		result.Encoding = "gitlink"
		more := false
		result.HasMore = &more
		return result, nil
	}
	if e.Kind == "directory" {
		return result, contract.Fail("NOT_A_FILE", "Path is a directory; use list to browse it.", 422)
	}
	if e.Size == nil {
		stagetime.Enter(ctx, "git_size")
		sizes, err := r.store.blobSizes(ctx, r.path, []Entry{e})
		if err != nil {
			return result, err
		}
		size, ok := sizes[e.BlobOID]
		if !ok {
			return result, contract.Fail("GIT_OBJECT_NOT_HYDRATED", "Target object is unavailable; prepare this scope.", 503)
		}
		e.Size = &size
	}
	stagetime.Enter(ctx, "git_content")
	bounded, cancel := context.WithTimeout(ctx, r.store.commandTimeout(ctx))
	defer cancel()
	c := r.store.command(bounded, r.path, "cat-file", "blob", e.BlobOID)
	c.Stderr = io.Discard
	stdout, err := c.StdoutPipe()
	if err != nil {
		return result, contract.Fail("GIT_OPERATION_FAILED", "Cannot read Git object.", 500)
	}
	if err = c.Start(); err != nil {
		if bounded.Err() != nil {
			return result, bounded.Err()
		}
		return result, contract.Fail("GIT_OPERATION_FAILED", "Cannot read Git object.", 500)
	}
	result, readErr, consumed := readContent(stdout, result, *e.Size, start, end, maxBytes, batch)
	// Save the original deadline state before intentional producer cancellation.
	deadlineErr := bounded.Err()
	stopped := consumed < *e.Size
	if stopped {
		cancel()
	}
	waitErr := c.Wait()
	if ctx.Err() != nil {
		return File{Path: path, Commit: r.commit, Encoding: "utf-8"}, ctx.Err()
	}
	if deadlineErr != nil || (!stopped && bounded.Err() != nil) {
		if deadlineErr == nil {
			deadlineErr = bounded.Err()
		}
		return File{Path: path, Commit: r.commit, Encoding: "utf-8"}, deadlineErr
	}
	if !stopped && waitErr != nil {
		return File{Path: path, Commit: r.commit, Encoding: "utf-8"}, contract.Fail("GIT_OPERATION_FAILED", "Cannot read Git object.", 500)
	}
	return result, readErr
}

// readPooled reads a regular file of at most readerMaxBlob bytes through the
// reader pool. handled is false when the one-shot path must answer instead:
// the pool is busy at its limit, the process failed, or the path is anything
// but such a file (missing paths, links and their targets, submodules,
// directories and large files keep the one-shot behaviour and errors).
func (r *Reader) readPooled(ctx context.Context, path string, start, end, maxBytes int, batch bool) (File, bool, error) {
	pool := r.store.readers
	blank := File{Path: path, Commit: r.commit, Encoding: "utf-8"}
	stagetime.Enter(ctx, "git_resolve")
	proc, err := pool.acquire(ctx, r.path, "git_resolve")
	if err != nil {
		return blank, true, err
	}
	if proc == nil {
		return blank, false, nil
	}
	reuse := false
	defer func() { pool.release(proc, reuse) }()
	timeout := r.store.commandTimeout(ctx)
	var info objectInfo
	err = exchange(ctx, proc, timeout, func() error {
		answers, e := proc.infos([]string{r.commit + ":" + path})
		if e == nil {
			info = answers[0]
		}
		return e
	})
	if done, err := readerFailure(ctx, pool, err); done {
		return blank, err != nil, err
	}
	reuse = true
	if !info.regularFile() || info.size > readerMaxBlob {
		pool.fallback()
		return blank, false, nil
	}
	result := blank
	result.BlobOID, result.Kind = info.oid, "file"
	stagetime.Enter(ctx, "git_content")
	reuse = false
	var out File
	var readErr error
	var object *io.LimitedReader
	err = exchange(ctx, proc, timeout, func() error {
		var e error
		if object, e = proc.contents(info.oid, info.size); e != nil {
			return e
		}
		out, readErr, _ = readContent(object, result, info.size, start, end, maxBytes, batch)
		return nil
	})
	if done, err := readerFailure(ctx, pool, err); done {
		return blank, err != nil, err
	}
	var ce *contract.Error
	if errors.As(readErr, &ce) && ce.Code == "GIT_OPERATION_FAILED" {
		// The object stream broke off: let the one-shot path answer.
		pool.fallback()
		return blank, false, nil
	}
	// Read the rest of the object to keep the process in step. A stream out
	// of step means what was read may be wrong; a slow drain only costs the
	// process, not the answer already read.
	var drainErr error
	err = exchange(ctx, proc, timeout, func() error {
		reuse, drainErr = proc.finish(object)
		return drainErr
	})
	switch {
	case ctx.Err() != nil:
		reuse = false
		return blank, true, ctx.Err()
	case drainErr != nil && !errors.Is(err, context.DeadlineExceeded):
		reuse = false
		pool.fallback()
		return blank, false, nil
	case err != nil:
		reuse = false
	}
	return out, true, readErr
}

// readerFailure classifies an exchange error: done is false without one;
// otherwise err is the request's cancellation or deadline to return, or nil
// when the caller should fall back to the one-shot path.
func readerFailure(ctx context.Context, pool *readerPool, err error) (done bool, _ error) {
	if err == nil {
		return false, nil
	}
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true, err
	}
	pool.fallback()
	return true, nil
}

// regularFile: a blob with a regular-file mode (100644 or 100755).
func (i objectInfo) regularFile() bool {
	return !i.missing && !i.submodule && i.typ == "blob" && (i.mode == "100644" || i.mode == "100755")
}

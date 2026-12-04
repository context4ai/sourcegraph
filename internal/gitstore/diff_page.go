package gitstore

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/context4ai/sourcegraph/internal/contract"
)

// maxFilePatchBytes is one file's patch share of a page.
const maxFilePatchBytes = 64 << 10

// pagePatchStreamBytes bounds one page's patch stream. Files whose sections
// were not complete when it is reached are read one at a time, as before.
var pagePatchStreamBytes = 32 << 20

// pageFallbacks counts pages that read some patches one file at a time;
// pageBudgetStops pages whose stream stopped once the budget was spent.
var pageFallbacks, pageBudgetStops atomic.Int64

var patchArgs = []string{"diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-color", "--submodule=short", "--unified=3"}

// filePatch is the start of one file's patch (at most maxFilePatchBytes) and
// the patch's full size.
type filePatch struct {
	data []byte
	size int
}

// binaryPaths reports the paths git counts as binary, from one numstat run.
func (s *Store) binaryPaths(ctx context.Context, p, base, head string, paths []string) (map[string]bool, error) {
	args := append([]string{"diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--numstat", "-z", base, head, "--"}, paths...)
	raw, err := s.run(ctx, p, 1<<20, args...)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	seen := map[string]bool{}
	for _, record := range bytes.Split(raw, []byte{0}) {
		fields := bytes.SplitN(record, []byte{'\t'}, 3)
		if len(fields) != 3 {
			continue
		}
		path := string(fields[2])
		// A type change has two records; the first decides, as a per-path run did.
		if !seen[path] {
			seen[path] = true
			out[path] = bytes.Equal(fields[0], []byte("-")) && bytes.Equal(fields[1], []byte("-"))
		}
	}
	return out, nil
}

// cutPatch is the part of a file's patch a page returns with remaining bytes
// of budget: its share (at most maxFilePatchBytes), cut after the last whole
// line when the patch is larger. ok is false for a patch that is not UTF-8.
func cutPatch(got filePatch, remaining int) (patch []byte, truncated, ok bool) {
	limit := min(maxFilePatchBytes, remaining)
	patch = got.data
	if got.size > limit {
		// A patch over its share returns its first whole lines; only what is
		// returned is taken from the page budget.
		truncated = true
		patch = patch[:min(limit, len(patch))]
		if i := bytes.LastIndexByte(patch, '\n'); i >= 0 {
			patch = patch[:i+1]
		} else {
			patch = nil
		}
	}
	if !utf8.Valid(patch) {
		return nil, false, false
	}
	return patch, truncated, true
}

// pagePatches runs one git diff for the page and splits it at file headers.
// A path's sections (a type change has two) are concatenated in order. paths
// are in page order; once the files before the first incomplete one have
// spent the budget, later files get no patch and the stream stops.
func (s *Store) pagePatches(ctx context.Context, p, base, head string, paths []string, budget int) (map[string]filePatch, error) {
	out := map[string]filePatch{}
	if len(paths) == 0 {
		return out, nil
	}
	wanted := map[string]bool{}
	for _, path := range paths {
		wanted[path] = true
	}
	if budget <= 0 || allSpent(budget, paths) {
		skipRest(out, map[string]bool{}, paths)
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, s.commandTimeout(ctx))
	defer cancel()
	args := append(append(append([]string{}, patchArgs...), base, head, "--"), paths...)
	c := s.command(ctx, p, args...)
	stdout, err := c.StdoutPipe()
	if err != nil {
		return nil, contract.Fail("GIT_OPERATION_FAILED", "Git could not complete the operation.", 500)
	}
	c.Stderr = io.Discard
	if err = c.Start(); err != nil {
		return nil, contract.Fail("GIT_OPERATION_FAILED", "Git could not complete the operation.", 500)
	}
	complete := map[string]bool{}
	current, streamed, overflow, unparsed, spent := "", 0, false, false, false
	// budgetSpent walks the page in order while files are complete; the budget
	// left after them decides whether later patches are still needed.
	walked, left := 0, budget
	budgetSpent := func() bool {
		for walked < len(paths) && left > 0 && complete[paths[walked]] {
			if patch, _, ok := cutPatch(out[paths[walked]], left); ok {
				left -= len(patch)
			}
			walked++
		}
		if left <= 0 {
			return true
		}
		// A share shorter than a file's header line returns nothing of it.
		return allSpent(left, paths[walked:])
	}
	add := func(b []byte) {
		got := out[current]
		if room := maxFilePatchBytes + 1 - len(got.data); room > 0 {
			got.data = append(got.data, b[:min(room, len(b))]...)
		}
		got.size += len(b)
		out[current] = got
	}
	r := bufio.NewReaderSize(stdout, 64<<10)
	atLineStart := true
	for {
		line, e := r.ReadSlice('\n')
		if len(line) > 0 {
			streamed += len(line)
			if streamed > pagePatchStreamBytes {
				overflow = true
				break
			}
			if atLineStart && bytes.HasPrefix(line, []byte("diff --git ")) {
				path, ok := headerPath(strings.TrimSuffix(string(line[len("diff --git "):]), "\n"))
				if !ok || !wanted[path] {
					unparsed = true
					break
				}
				if current != "" && current != path {
					complete[current] = true
					if budgetSpent() {
						spent = true
						break
					}
				}
				current = path
			}
			if current != "" {
				add(line)
			}
			atLineStart = line[len(line)-1] == '\n'
		}
		if e == bufio.ErrBufferFull {
			continue
		}
		if e != nil {
			if current != "" {
				complete[current] = true
			}
			break
		}
	}
	if overflow || unparsed || spent {
		_ = c.Process.Kill()
	} else {
		_, _ = io.Copy(io.Discard, stdout)
	}
	waitErr := c.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if spent {
		pageBudgetStops.Add(1)
		skipRest(out, complete, paths)
		return out, nil
	}
	if !overflow && !unparsed {
		if waitErr != nil {
			return nil, contract.Fail("GIT_OPERATION_FAILED", "Git could not complete the operation.", 500)
		}
		return out, nil
	}
	// Read the files whose sections did not finish one at a time.
	pageFallbacks.Add(1)
	budgetSpent()
	for i, path := range paths {
		if complete[path] {
			continue
		}
		if i >= walked && spentBefore(left, path) {
			skipRest(out, complete, paths[i:i+1])
			continue // the budget left before this file returns none of it
		}
		data, truncated, e := s.runPrefix(ctx, p, maxFilePatchBytes+1, append(append(append([]string{}, patchArgs...), base, head, "--"), path)...)
		if e != nil {
			return nil, e
		}
		size := len(data)
		if truncated {
			size++ // only "larger than the share" matters
		}
		out[path] = filePatch{data: data, size: size}
	}
	return out, nil
}

// skipRest records the incomplete paths as patches larger than any share:
// every changed path has a section, and none of it is returned.
func skipRest(out map[string]filePatch, complete map[string]bool, paths []string) {
	for _, path := range paths {
		if !complete[path] {
			out[path] = filePatch{size: math.MaxInt}
		}
	}
}

// allSpent reports whether a budget returns nothing of any of the paths.
func allSpent(budget int, paths []string) bool {
	for _, path := range paths {
		if !spentBefore(budget, path) {
			return false
		}
	}
	return true
}

// spentBefore reports whether a share of left bytes returns nothing of path's
// patch: less than its first line, the header (longer still when quoted).
func spentBefore(left int, path string) bool {
	return left < len("diff --git a/ b/\n")+2*len(path)
}

// headerPath reads the path of "a/<path> b/<path>" (no renames: both sides
// name the same path), C-quoted when core.quotePath applies.
func headerPath(rest string) (string, bool) {
	if strings.HasPrefix(rest, `"`) {
		end := 1
		for end < len(rest) && rest[end] != '"' {
			if rest[end] == '\\' {
				end++
			}
			end++
		}
		if end >= len(rest) {
			return "", false
		}
		a, err := strconv.Unquote(rest[:end+1])
		if err != nil || !strings.HasPrefix(a, "a/") {
			return "", false
		}
		return a[2:], true
	}
	if len(rest) < 5 || (len(rest)-5)%2 != 0 {
		return "", false
	}
	n := (len(rest) - 5) / 2
	a, b := rest[:2+n], rest[2+n:]
	if !strings.HasPrefix(a, "a/") || b != " b/"+a[2:] {
		return "", false
	}
	return a[2:], true
}

package gitstore

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"sort"
	"strings"

	"github.com/context4ai/sourcegraph/internal/contract"
)

type Change struct {
	Path       string
	ChangeKind string
	OldOID     string
	NewOID     string
	// OldMode and NewMode (e.g. 100644, 120000 symlink, 160000 submodule)
	// are returned by metadata-only diffs; patch diffs leave them out.
	OldMode        string `json:",omitempty"`
	NewMode        string `json:",omitempty"`
	Binary         bool
	Patch          string
	PatchTruncated bool
}
type Diff struct {
	PathStatus     []DiffPathStatus `json:"-"`
	BaseCommit     string
	HeadCommit     string
	Changes        []Change
	NextCursor     string
	HasMoreResults bool
}
type diffCursor struct {
	Base  string
	Head  string
	Last  string
	Scope string
}

func (s *Store) Compare(ctx context.Context, repo, base, head string, first int, after string) (Diff, error) {
	result := Diff{BaseCommit: base, HeadCommit: head, Changes: []Change{}}
	if first < 1 || first > 100 {
		return result, contract.Fail("INVALID_LIMIT", "Diff limit must be in 1..100.", 400)
	}
	changes, err := s.Changes(ctx, repo, base, head)
	if err != nil {
		return result, err
	}
	last := ""
	if after != "" {
		b, e := base64.RawURLEncoding.DecodeString(after)
		if e != nil || len(b) > 8192 {
			return result, contract.Fail("INVALID_CURSOR", "Invalid diff cursor.", 400)
		}
		var cursor diffCursor
		if e = contract.DecodeObject(b, &cursor); e != nil || cursor.Base != base || cursor.Head != head || cursor.Scope != s.scopeKey() {
			return result, contract.Fail("INVALID_CURSOR", "Cursor does not match these commits.", 400)
		}
		last = cursor.Last
		found := false
		for _, c := range changes {
			if c.Path == last {
				found = true
			}
		}
		if !found {
			return result, contract.Fail("INVALID_CURSOR", "Diff cursor position does not exist.", 400)
		}
	}
	for _, c := range changes {
		if after != "" && c.Path <= last {
			continue
		}
		if len(result.Changes) == first {
			result.HasMoreResults = true
			break
		}
		result.Changes = append(result.Changes, c)
	}
	result.PathStatus, err = s.DiffPathStatus(ctx, repo, base, head)
	if err != nil {
		return result, err
	}
	result.Changes, _, err = s.PatchChanges(ctx, repo, base, head, result.Changes, MaxPatchBytes)
	if err != nil {
		return result, err
	}
	if result.HasMoreResults {
		b, _ := json.Marshal(diffCursor{Base: base, Head: head, Last: result.Changes[len(result.Changes)-1].Path, Scope: s.scopeKey()})
		result.NextCursor = base64.RawURLEncoding.EncodeToString(b)
	}
	return result, nil
}

// Changes lists immutable path/object metadata without reading any blob content.
// It can therefore page a partially hydrated repository safely.
func (s *Store) Changes(ctx context.Context, repo, base, head string) ([]Change, error) {
	p, err := s.fixed(ctx, repo, base)
	if err != nil {
		return nil, err
	}
	if _, err = s.fixed(ctx, repo, head); err != nil {
		return nil, err
	}
	args := []string{"diff-tree", "-r", "--no-commit-id", "--raw", "-z", "--no-renames", base, head, "--"}
	args = append(args, s.paths...)
	data, err := s.run(ctx, p, 8<<20, args...)
	if err != nil {
		return nil, err
	}
	rows := bytes.Split(data, []byte{0})
	changes := []Change{}
	for i := 0; i < len(rows)-1; i += 2 {
		if i+1 >= len(rows) || len(rows[i]) == 0 {
			break
		}
		fields := strings.Fields(string(rows[i]))
		path := string(rows[i+1])
		if len(fields) != 5 || !fullSHA.MatchString(fields[2]) || !fullSHA.MatchString(fields[3]) {
			return nil, contract.Fail("INVALID_GIT_RESULT", "Malformed diff response.", 500)
		}
		if err = ValidatePath(path, false); err != nil {
			return nil, contract.Fail("UNSUPPORTED_PATH_ENCODING", "Diff path cannot be represented.", 422)
		}
		changes = append(changes, Change{Path: path, ChangeKind: fields[4], OldOID: fields[2], NewOID: fields[3], OldMode: strings.TrimPrefix(fields[0], ":"), NewMode: fields[1]})
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	return changes, nil
}

const MaxPatchBytes = 256 << 10

// PatchChanges enriches only an already selected page. remaining is shared by
// callers aggregating multiple groups, and may never exceed MaxPatchBytes.
func (s *Store) PatchChanges(ctx context.Context, repo, base, head string, selected []Change, remaining int) ([]Change, int, error) {
	if !fullSHA.MatchString(base) || !fullSHA.MatchString(head) {
		return nil, remaining, contract.Fail("INVALID_REVISION", "Object reads require full SHAs.", 400)
	}
	if len(selected) > 100 || remaining < 0 || remaining > MaxPatchBytes {
		return nil, remaining, contract.Fail("INVALID_LIMIT", "Patch page or budget exceeds the allowed maximum.", 400)
	}
	for _, c := range selected {
		if ValidatePath(c.Path, false) != nil || !s.allows(c.Path, false) {
			return nil, remaining, contract.Fail("PATH_NOT_INDEXED", "Change is outside the requested scope.", 400)
		}
	}
	if len(selected) == 0 {
		return []Change{}, remaining, nil
	}
	p, err := s.repoPath(repo)
	if err != nil {
		return nil, remaining, err
	}
	// One numstat and one patch process serve the whole page: on network
	// storage each git diff re-reads both root trees, and per-file processes
	// made a 100-file page take tens of seconds.
	paths := make([]string, 0, len(selected))
	for _, c := range selected {
		paths = append(paths, c.Path)
	}
	binary, err := s.binaryPaths(ctx, p, base, head, paths)
	if err != nil {
		return nil, remaining, err
	}
	text := []string{}
	for _, path := range paths {
		if !binary[path] {
			text = append(text, path)
		}
	}
	patches, err := s.pagePatches(ctx, p, base, head, text, remaining)
	if err != nil {
		return nil, remaining, err
	}
	out := make([]Change, 0, len(selected))
	for _, c := range selected {
		c.Patch = ""
		c.Binary = binary[c.Path]
		c.PatchTruncated = false
		c.OldMode, c.NewMode = "", "" // patch diffs keep their original fields
		if !c.Binary && remaining > 0 {
			patch, truncated, ok := cutPatch(patches[c.Path], remaining)
			if !ok {
				c.Binary = true
			} else {
				c.Patch, c.PatchTruncated = string(patch), truncated
				remaining -= len(patch)
			}
		} else if !c.Binary {
			c.PatchTruncated = true
		}
		out = append(out, c)
	}
	return out, remaining, nil
}

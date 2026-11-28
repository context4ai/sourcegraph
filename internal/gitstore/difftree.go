package gitstore

import (
	"bytes"
	"context"
	"errors"
	"github.com/context4ai/sourcegraph/internal/contract"
	"strings"
)

// TreeChange is one entry of a tree comparison: status A (added), D
// (deleted), M (modified) or T (type changed); renames are reported as a
// deletion and an addition. Modes are Git's octal file modes ("" when the
// side has no entry).
type TreeChange struct {
	Status  string
	Path    string
	OldMode string
	NewMode string
	NewOID  string
}

// ErrTooManyChanges reports a comparison with more than the requested limit.
var ErrTooManyChanges = errors.New("too many changes")

// DiffTree compares the trees of two commits without reading file contents
// (no rename detection), limited to paths when given. It never fetches:
// a partial clone needs only its trees. More than limit changes return
// ErrTooManyChanges.
func (s *Store) DiffTree(ctx context.Context, repo, base, target string, paths []string, limit int) ([]TreeChange, error) {
	if !fullSHA.MatchString(base) || !fullSHA.MatchString(target) {
		return nil, errors.New("diff requires full commit ids")
	}
	p, err := s.repoPath(repo)
	if err != nil {
		return nil, err
	}
	args := []string{"diff-tree", "-r", "-z", "--no-renames", "--raw", "--no-commit-id", base, target}
	if len(paths) > 0 {
		args = append(append(args, "--"), paths...)
	}
	// Each entry is under ~200 bytes of metadata plus its path.
	out, err := s.run(ctx, p, (limit+1)*(200+4096), args...)
	if err != nil {
		var ce *contract.Error
		if errors.As(err, &ce) && ce.Code == "GIT_OUTPUT_LIMIT" {
			return nil, ErrTooManyChanges
		}
		return nil, err
	}
	var changes []TreeChange
	fields := bytes.Split(out, []byte{0})
	for i := 0; i+1 < len(fields); i += 2 {
		meta := strings.Fields(strings.TrimPrefix(string(fields[i]), ":"))
		if len(meta) != 5 {
			continue
		}
		change := TreeChange{Status: meta[4][:1], Path: string(fields[i+1]), OldMode: meta[0], NewMode: meta[1], NewOID: meta[3]}
		if change.OldMode == "000000" {
			change.OldMode = ""
		}
		if change.NewMode == "000000" {
			change.NewMode, change.NewOID = "", ""
		}
		changes = append(changes, change)
		if len(changes) > limit {
			return nil, ErrTooManyChanges
		}
	}
	return changes, nil
}

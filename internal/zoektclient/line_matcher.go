package zoektclient

import (
	"context"
	"regexp"
	"regexp/syntax"
	"strings"
)

// LineMatcher applies one search request to file paths and lines exactly as
// an indexed search does: the same pattern rewrite (line-oriented, inline
// case folding), the same Unicode word boundaries and the same rg-style,
// byte-alphabet glob rules. Unindexed search scans with it, so both paths
// agree on what matches.
type LineMatcher struct {
	re         *regexp.Regexp
	boundary   *boundaryProgram
	globs      []byteGlobRule
	hasInclude bool
	literal    string
}

// NewLineMatcher validates p like PatternQuery (same errors) and compiles it.
func NewLineMatcher(p Pattern) (*LineMatcher, error) {
	if _, err := PatternQuery(p); err != nil {
		return nil, err
	}
	re, err := parsePattern(p)
	if err != nil {
		return nil, fail("INVALID_PATTERN", "pattern is not a valid RE2 regular expression: "+err.Error(), 400, false)
	}
	m := &LineMatcher{}
	if hasBoundary(re) {
		if m.boundary, err = newBoundaryProgram(re); err != nil {
			return nil, err
		}
	} else if m.re, err = regexp.Compile(re.String()); err != nil {
		return nil, fail("INVALID_PATTERN", "pattern could not be compiled.", 400, false)
	}
	if p.FixedStrings && !p.IgnoreCase {
		m.literal = p.Text
	} else if m.re != nil {
		if prefix, _ := m.re.LiteralPrefix(); prefix != "" && !strings.ContainsRune(prefix, '\n') && re.Flags&syntax.FoldCase == 0 {
			m.literal = prefix
		}
	}
	for _, g := range p.Globs {
		r, err := compileGlobAlphabet(g, true)
		if err != nil {
			return nil, err
		}
		rule := byteGlobRule{exclude: r.exclude, dir: regexp.MustCompile(r.dir)}
		if r.file != "" {
			rule.file = regexp.MustCompile(r.file)
		}
		m.hasInclude = m.hasInclude || !r.exclude
		m.globs = append(m.globs, rule)
	}
	return m, nil
}

// AllowsPath applies the globs like rg -g: excluded directories prune, a file
// must match an include when any is given, and a later matching glob wins.
func (m *LineMatcher) AllowsPath(path string) bool {
	if len(m.globs) == 0 {
		return true
	}
	path = byteAlphabet(path)
	allowed := !m.hasInclude
	for _, r := range m.globs {
		if r.exclude && r.dir.MatchString(path) {
			return false
		}
		if r.file != nil && r.file.MatchString(path) {
			allowed = !r.exclude
		}
	}
	return allowed
}

// Literal is a substring every matching line contains, or "" when none is
// known; scanners skip files without it.
func (m *LineMatcher) Literal() string { return m.literal }

// Match returns the byte ranges of the matches in one line (without its
// newline), at most 1000.
func (m *LineMatcher) Match(ctx context.Context, line string) ([][2]int, error) {
	if m.boundary != nil {
		return m.boundary.ranges(ctx, line)
	}
	found := m.re.FindAllStringIndex(line, 1000)
	out := make([][2]int, 0, len(found))
	for _, f := range found {
		if f[1] > f[0] {
			out = append(out, [2]int{f[0], f[1]})
		}
	}
	return out, nil
}

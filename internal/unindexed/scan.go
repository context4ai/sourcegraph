// Package unindexed searches one commit without an index: it streams the
// commit's tree and objects from a bare Git directory and matches lines with
// the same matcher as indexed search. It never writes the repository.
package unindexed

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/indexer"
	"github.com/context4ai/sourcegraph/internal/zoektclient"
	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/index"
)

// Group is one Git directory to scan and the repository paths it covers
// (empty: the whole repository).
type Group struct {
	Name  string
	Dir   string
	Paths []string
}

// Limits bound one scan; zero values take the defaults.
type Limits struct {
	MaxFileBytes   int64 // larger files are skipped, like indexing (2 MiB)
	MaxScanBytes   int64 // total content read (256 MiB)
	MaxFiles       int   // files examined (50,000)
	MaxMatches     int   // matched lines counted (10,000)
	DisplayFiles   int   // files returned (100)
	DisplayLines   int   // matched lines returned (1,000)
	ContextLines   int   // lines before and after each match (2)
	LineBytes      int   // longest returned line, windowed on the match (2 KiB)
	BytesPerSecond int64 // read rate (64 MiB/s); 0 or less: unlimited
}

func (l Limits) withDefaults() Limits {
	def := func(v *int64, d int64) {
		if *v == 0 {
			*v = d
		}
	}
	defi := func(v *int, d int) {
		if *v == 0 {
			*v = d
		}
	}
	def(&l.MaxFileBytes, 2<<20)
	def(&l.MaxScanBytes, 256<<20)
	defi(&l.MaxFiles, 50000)
	defi(&l.MaxMatches, 10000)
	defi(&l.DisplayFiles, 100)
	defi(&l.DisplayLines, 1000)
	defi(&l.ContextLines, 2)
	defi(&l.LineBytes, 2048)
	def(&l.BytesPerSecond, 64<<20)
	return l
}

// Request is one scan.
type Request struct {
	Repo, Commit string
	Groups       []Group
	Pattern      zoektclient.Pattern
	Paths        []string // requested paths within the coverage; empty: all
	// FilesOnly (output=files, like rg -l) stops matching a file at its
	// first hit, leaving the budget for more files.
	FilesOnly bool
	Deadline  time.Time
	Limits    Limits
	Git       string // git executable; empty: "git"
}

// Stats explain what a scan covered, so an empty result is not mistaken for absence.
type Stats struct {
	CandidateFiles        int
	ScannedFiles          int
	ScannedBytes          int64
	SkippedLargeFiles     int
	SkippedBinaryFiles    int
	SkippedGeneratedFiles int
	SkippedSymlinks       int
	// SkippedUnsupportedPaths counts names outside the readable UTF-8 path
	// contract, skipped as indexing skips them.
	SkippedUnsupportedPaths int
	MissingObjects          int
	TruncatedLines          int
	// UncoveredGroups lists path groups whose content is incomplete here
	// (objects missing): their files may hold matches that were not seen.
	UncoveredGroups []string
	// StopReason: complete, timeout, byte_limit, file_limit, match_limit or canceled.
	StopReason string
}

// Result holds matches in the engine's own shape plus the scan statistics.
type Result struct {
	Files      []zoekt.FileMatch
	FileCount  int
	MatchCount int
	Stats      Stats
}

var errStop = errors.New("scan stopped")

type scanner struct {
	group   string
	req     Request
	lim     Limits
	m       *zoektclient.LineMatcher
	literal []byte
	out     Result
	checker index.DocChecker
	readAt  time.Time
	read    int64
	// seen holds paths already listed by an earlier group: overlapping groups
	// report a path once, from the first group that covers it.
	seen map[string]bool
	// shown counts matched lines returned so far (display budget).
	shown int
	// stored counts candidates kept for reading. Beyond MaxFiles they are
	// only counted: they could not be examined anyway, and keeping every
	// entry of a very large tree would cost the worker hundreds of MiB.
	stored    int
	truncated bool
}

// Scan runs in the current process; RunIsolated runs it in a child process.
func Scan(ctx context.Context, req Request) (Result, error) {
	m, err := zoektclient.NewLineMatcher(req.Pattern)
	if err != nil {
		return Result{}, err
	}
	if !req.Deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, req.Deadline)
		defer cancel()
	}
	s := &scanner{req: req, lim: req.Limits.withDefaults(), m: m, literal: []byte(m.Literal()), readAt: time.Now()}
	if groupsOverlap(req.Groups) {
		s.seen = map[string]bool{}
	}
	s.out.Files = []zoekt.FileMatch{}
	for _, g := range req.Groups {
		s.group = g.Name
		if err = s.scanGroup(ctx, g); err != nil {
			break
		}
	}
	switch {
	case err == nil && s.truncated:
		s.out.Stats.StopReason = "file_limit"
	case err == nil:
		s.out.Stats.StopReason = "complete"
	case errors.Is(err, errStop):
	case errors.Is(err, context.DeadlineExceeded):
		s.out.Stats.StopReason = "timeout"
	case errors.Is(err, context.Canceled):
		s.out.Stats.StopReason = "canceled"
	default:
		return s.out, err
	}
	return s.out, nil
}

// groupsOverlap reports whether two groups can list the same path; only then
// are listed paths remembered to report each once.
func groupsOverlap(groups []Group) bool {
	for i := range groups {
		for j := i + 1; j < len(groups); j++ {
			a, b := groups[i].Paths, groups[j].Paths
			if len(a) == 0 || len(b) == 0 {
				return true
			}
			for _, x := range a {
				for _, y := range b {
					if control.PathContains(x, y) || control.PathContains(y, x) {
						return true
					}
				}
			}
		}
	}
	return false
}

// missing records objects absent from this group's copy: the group is not
// completely covered, so an empty result must not read as "no match".
func (s *scanner) missing(n int) {
	s.out.Stats.MissingObjects += n
	if s.group == "" {
		return // the whole repository: MissingObjects alone marks it partial
	}
	for _, g := range s.out.Stats.UncoveredGroups {
		if g == s.group {
			return
		}
	}
	s.out.Stats.UncoveredGroups = append(s.out.Stats.UncoveredGroups, s.group)
}

func (s *scanner) stop(reason string) error {
	s.out.Stats.StopReason = reason
	return errStop
}

// gitEnv is the whole environment of scan Git commands, as for the service's
// own Git reads: no inherited secrets, no system or global configuration, no
// replace objects, no downloads of missing objects, literal pathspecs.
func gitEnv() []string {
	return []string{"PATH=" + os.Getenv("PATH"), "LC_ALL=C", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_ATTR_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1", "GIT_LITERAL_PATHSPECS=1", "GIT_NO_LAZY_FETCH=1"}
}

func (s *scanner) git(ctx context.Context, dir string, args ...string) *exec.Cmd {
	bin := s.req.Git
	if bin == "" {
		bin = "git"
	}
	fixed := []string{"--no-pager", "--git-dir=" + dir, "-c", "protocol.allow=never", "-c", "protocol.https.allow=never", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}
	c := exec.CommandContext(ctx, bin, append(fixed, args...)...)
	c.Env = gitEnv()
	c.Stderr = io.Discard
	c.WaitDelay = time.Second
	return c
}

// inScope reports whether path is inside the group's coverage and the request's paths.
func inScope(path string, coverage, requested []string) bool {
	within := func(path string, roots []string) bool {
		if len(roots) == 0 {
			return true
		}
		for _, r := range roots {
			if control.PathContains(r, path) {
				return true
			}
		}
		return false
	}
	return within(path, coverage) && within(path, requested)
}

type candidate struct {
	oid   string
	paths []string
}

// readFailed is the error of a Git stream that ended early: cancellation when
// that is the cause, otherwise a failure, never a silently complete scan.
func readFailed(ctx context.Context, what string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%s: %w", what, err)
}

func (s *scanner) scanGroup(ctx context.Context, g Group) error {
	// 1. Stream the tree, pruning by coverage, requested paths and globs.
	args := []string{"ls-tree", "-r", "-z", "--full-tree", s.req.Commit}
	if len(g.Paths) > 0 {
		args = append(append(args, "--"), g.Paths...)
	}
	ls := s.git(ctx, g.Dir, args...)
	stdout, err := ls.StdoutPipe()
	if err != nil {
		return err
	}
	if err = ls.Start(); err != nil {
		return err
	}
	order := []*candidate{}
	byOID := map[string]*candidate{}
	reader := bufio.NewReaderSize(stdout, 1<<16)
	for {
		record, err := reader.ReadString(0)
		if err == io.EOF && record == "" {
			break
		}
		if err != nil {
			_ = ls.Process.Kill()
			_ = ls.Wait()
			return readFailed(ctx, "list commit "+s.req.Commit, err)
		}
		meta, path, ok := strings.Cut(strings.TrimSuffix(record, "\x00"), "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 {
			continue
		}
		mode, kind, oid := fields[0], fields[1], fields[2]
		if kind != "blob" || !inScope(path, g.Paths, s.req.Paths) {
			continue
		}
		// Overlapping groups report a path once, from the first group.
		if s.seen != nil {
			if s.seen[path] {
				continue
			}
			s.seen[strings.Clone(path)] = true
		}
		// Like indexing: names outside the readable UTF-8 path contract are skipped.
		if !utf8.ValidString(path) || gitstore.ValidatePath(path, false) != nil {
			s.out.Stats.SkippedUnsupportedPaths++
			continue
		}
		if !s.m.AllowsPath(path) {
			continue
		}
		if mode == "120000" {
			s.out.Stats.SkippedSymlinks++
			continue
		}
		if mode != "100644" && mode != "100755" {
			continue
		}
		s.out.Stats.CandidateFiles++
		if s.stored >= s.lim.MaxFiles {
			s.truncated = true
			continue
		}
		s.stored++
		// Copies, so the whole ls-tree record is not retained.
		path = strings.Clone(path)
		if c := byOID[oid]; c != nil {
			c.paths = append(c.paths, path)
			continue
		}
		c := &candidate{oid: strings.Clone(oid), paths: []string{path}}
		byOID[oid] = c
		order = append(order, c)
	}
	if err = ls.Wait(); err != nil {
		return readFailed(ctx, "list commit "+s.req.Commit, err)
	}
	// 2. Sizes of candidate objects only; 3. contents of eligible ones.
	eligible, err := s.sizes(ctx, g.Dir, order)
	if err != nil {
		return err
	}
	return s.contents(ctx, g, eligible)
}

// batch starts a cat-file batch command fed with the candidates' object IDs.
func (s *scanner) batch(ctx context.Context, dir, format string, order []*candidate) (*exec.Cmd, *bufio.Reader, error) {
	c := s.git(ctx, dir, "cat-file", format)
	stdin, err := c.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	stdout, err := c.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err = c.Start(); err != nil {
		return nil, nil, err
	}
	go func() {
		w := bufio.NewWriter(stdin)
		for _, cand := range order {
			if _, err := w.WriteString(cand.oid + "\n"); err != nil {
				break
			}
		}
		_ = w.Flush()
		_ = stdin.Close()
	}()
	return c, bufio.NewReaderSize(stdout, 1<<16), nil
}

// sizes keeps candidates within the file size limit, in tree order.
func (s *scanner) sizes(ctx context.Context, dir string, order []*candidate) ([]*candidate, error) {
	if len(order) == 0 {
		return nil, nil
	}
	c, reader, err := s.batch(ctx, dir, "--batch-check=%(objectname) %(objectsize)", order)
	if err != nil {
		return nil, err
	}
	out := make([]*candidate, 0, len(order))
	for _, cand := range order {
		line, err := reader.ReadString('\n')
		if err != nil {
			_ = c.Process.Kill()
			_ = c.Wait()
			return nil, readFailed(ctx, "object sizes", err)
		}
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == "missing" {
			s.missing(len(cand.paths))
			continue
		}
		if len(fields) != 2 || fields[0] != cand.oid {
			_ = c.Process.Kill()
			_ = c.Wait()
			return nil, fmt.Errorf("unexpected object size line %q", line)
		}
		size, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			_ = c.Process.Kill()
			_ = c.Wait()
			return nil, fmt.Errorf("unexpected object size line %q", line)
		}
		if size > s.lim.MaxFileBytes {
			s.out.Stats.SkippedLargeFiles += len(cand.paths)
			continue
		}
		out = append(out, cand)
	}
	if err = c.Wait(); err != nil {
		return nil, readFailed(ctx, "object sizes", err)
	}
	return out, nil
}

func (s *scanner) contents(ctx context.Context, g Group, eligible []*candidate) error {
	if len(eligible) == 0 {
		return nil
	}
	c, reader, err := s.batch(ctx, g.Dir, "--batch", eligible)
	if err != nil {
		return err
	}
	// Stopping early leaves objects unread: the process is killed, not waited on.
	defer func() {
		_ = c.Process.Kill()
		_ = c.Wait()
	}()
	for _, cand := range eligible {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.out.Stats.ScannedFiles >= s.lim.MaxFiles || (s.out.Stats.ScannedFiles > 0 && s.out.Stats.ScannedFiles+len(cand.paths) > s.lim.MaxFiles) {
			return s.stop("file_limit")
		}
		header, err := reader.ReadString('\n')
		if err != nil {
			return readFailed(ctx, "object contents", err)
		}
		fields := strings.Fields(header)
		if len(fields) == 2 && fields[1] == "missing" {
			s.missing(len(cand.paths))
			continue
		}
		if len(fields) != 3 || fields[0] != cand.oid {
			return fmt.Errorf("unexpected object header %q", header)
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 || int64(size) > s.lim.MaxFileBytes {
			return fmt.Errorf("unexpected object header %q", header)
		}
		if s.out.Stats.ScannedBytes+int64(size) > s.lim.MaxScanBytes {
			return s.stop("byte_limit")
		}
		content := make([]byte, size+1)
		if _, err = io.ReadFull(reader, content); err != nil {
			return readFailed(ctx, "object contents", err)
		}
		content = content[:size]
		s.out.Stats.ScannedFiles += len(cand.paths)
		s.out.Stats.ScannedBytes += int64(size)
		if err = s.throttle(ctx, int64(size)); err != nil {
			return err
		}
		if err = s.matchFile(ctx, cand, content); err != nil {
			return err
		}
	}
	return nil
}

// throttle keeps the read rate under the limit, sparing shared storage.
func (s *scanner) throttle(ctx context.Context, n int64) error {
	if s.lim.BytesPerSecond <= 0 {
		return nil
	}
	s.read += n
	due := s.readAt.Add(time.Duration(float64(s.read) / float64(s.lim.BytesPerSecond) * float64(time.Second)))
	if wait := time.Until(due); wait > 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
	return nil
}

func (s *scanner) matchFile(ctx context.Context, cand *candidate, content []byte) error {
	// Like indexing: binary, too small or not text is not searchable.
	switch s.checker.Check(content, int(s.lim.MaxFileBytes), false) {
	case index.SkipReasonNone:
	case index.SkipReasonTooSmall:
		// Fewer bytes than a trigram: indexing does not search these either.
		return nil
	default:
		s.out.Stats.SkippedBinaryFiles += len(cand.paths)
		return nil
	}
	// Generated (minified, source map) depends on the file name: judge each path.
	paths := make([]string, 0, len(cand.paths))
	for _, p := range cand.paths {
		if indexer.Generated(p, content) {
			s.out.Stats.SkippedGeneratedFiles++
			continue
		}
		paths = append(paths, p)
	}
	if len(paths) == 0 {
		return nil
	}
	if len(s.literal) > 0 && !bytes.Contains(content, s.literal) {
		return nil
	}
	// Line details (with context) are built only while the display budget
	// has room; further matches are counted, so a file with many hits costs
	// no more memory than the answer can show.
	room := 0
	if !s.req.FilesOnly && len(s.out.Files) < s.lim.DisplayFiles {
		room = max(s.lim.DisplayLines-s.shown, 0)
	}
	var lines []zoekt.LineMatch
	matched := 0
	text := string(content)
	starts := lineStarts(content)
	for i := 0; i < len(starts); i++ {
		// A large file with an expensive pattern must still stop at the deadline.
		if i%256 == 255 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		start := starts[i]
		end := len(content)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		line := strings.TrimSuffix(text[start:end], "\n")
		if len(s.literal) > 0 && !strings.Contains(line, string(s.literal)) {
			continue
		}
		ranges, err := s.m.Match(ctx, line)
		if err != nil {
			return err
		}
		if len(ranges) == 0 {
			continue
		}
		matched++
		if s.req.FilesOnly {
			break
		}
		if len(lines) < room {
			lines = append(lines, s.lineMatch(content, starts, i, start, end, line, ranges))
		}
		// The line that reaches the match limit is still shown.
		if s.out.MatchCount+matched >= s.lim.MaxMatches {
			break
		}
	}
	if matched == 0 {
		return nil
	}
	for _, path := range paths {
		s.out.FileCount++
		s.out.MatchCount += matched
		// Like the engine's display truncation: once the line budget is spent,
		// further files are counted, not returned without their lines.
		if len(s.out.Files) < s.lim.DisplayFiles && (s.req.FilesOnly || s.shown < s.lim.DisplayLines) {
			file := zoekt.FileMatch{FileName: path, Repository: s.req.Repo, Version: s.req.Commit}
			if !s.req.FilesOnly {
				keep := lines[:min(len(lines), s.lim.DisplayLines-s.shown)]
				file.LineMatches = keep
				s.shown += len(keep)
			}
			s.out.Files = append(s.out.Files, file)
		}
		if s.out.MatchCount >= s.lim.MaxMatches {
			return s.stop("match_limit")
		}
	}
	return nil
}

func lineStarts(content []byte) []int {
	starts := []int{0}
	for i, b := range content {
		if b == '\n' && i+1 < len(content) {
			starts = append(starts, i+1)
		}
	}
	return starts
}

// lineMatch builds the engine's line shape. A line longer than LineBytes is
// cut to a window around the first match (like rg --max-columns).
func (s *scanner) lineMatch(content []byte, starts []int, i, start, end int, text string, ranges [][2]int) zoekt.LineMatch {
	shown, offset := text, 0
	if len(text) > s.lim.LineBytes {
		s.out.Stats.TruncatedLines++
		from, to := lineWindow(text, ranges[0], s.lim.LineBytes)
		shown, offset = text[from:to], from
	}
	// The website decodes each line strictly as UTF-8: replace invalid bytes
	// and move the highlights with them.
	clean, at := validUTF8(shown)
	lm := zoekt.LineMatch{Line: []byte(clean + "\n"), LineStart: start, LineEnd: end, LineNumber: i + 1}
	for _, r := range ranges {
		// Clip to the window; a match longer than the window is shown in part.
		r[0], r[1] = max(r[0], offset), min(r[1], offset+len(shown))
		if r[0] >= r[1] {
			continue
		}
		from, to := at[r[0]-offset], at[r[1]-offset]
		lm.LineFragments = append(lm.LineFragments, zoekt.LineFragmentMatch{LineOffset: from, Offset: uint32(start + r[0]), MatchLength: to - from})
	}
	before := i - s.lim.ContextLines
	if before < 0 {
		before = 0
	}
	lm.Before = s.window(content[starts[before]:start])
	after := i + 1 + s.lim.ContextLines
	afterEnd := len(content)
	if after < len(starts) {
		afterEnd = starts[after]
	}
	lm.After = s.window(content[end:afterEnd])
	return lm
}

// lineWindow chooses at most limit bytes of text around match, centred on it
// when it fits and starting at it otherwise. Ends move to rune starts by at
// most three bytes (a UTF-8 rune is at most four), so invalid runs of
// continuation bytes cannot shrink or invert the window.
func lineWindow(text string, match [2]int, limit int) (int, int) {
	from := match[0]
	if n := match[1] - match[0]; n < limit {
		from -= (limit - n) / 2
	}
	from = max(0, min(from, len(text)-limit))
	for k := 0; k < 3 && from > 0 && !utf8.RuneStart(text[from]); k++ {
		from--
	}
	to := min(from+limit, len(text))
	for k := 0; k < 3 && to < len(text) && to > from+1 && !utf8.RuneStart(text[to]); k++ {
		to--
	}
	return from, to
}

// window keeps context lines within the line budget too.
func (s *scanner) window(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	var out []byte
	for _, line := range bytes.SplitAfter(b, []byte("\n")) {
		if len(line) > s.lim.LineBytes {
			cut := s.lim.LineBytes
			for k := 0; k < 3 && cut > 1 && !utf8.RuneStart(line[cut]); k++ {
				cut--
			}
			line = append(append([]byte(nil), line[:cut]...), '\n')
		}
		clean, _ := validUTF8(string(line))
		out = append(out, clean...)
	}
	return out
}

// validUTF8 replaces invalid bytes with U+FFFD; at maps every byte offset of
// s (and len(s)) to its offset in the result.
func validUTF8(s string) (string, []int) {
	at := make([]int, len(s)+1)
	if utf8.ValidString(s) {
		for i := range at {
			at[i] = i
		}
		return s, at
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		for k := 0; k < size; k++ {
			at[i+k] = b.Len()
		}
		if r == utf8.RuneError && size == 1 {
			b.WriteRune(utf8.RuneError)
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	at[len(s)] = b.Len()
	return b.String(), at
}

// File is one file's contents and the paths that hold it.
type File struct {
	Paths   []string
	Content []byte
}

// ScanFiles matches files already read (hybrid search reads the few files
// changed since an indexed commit itself, and may cache them) with the same
// rules, limits and result shape as Scan.
func ScanFiles(ctx context.Context, req Request, files []File) (Result, error) {
	m, err := zoektclient.NewLineMatcher(req.Pattern)
	if err != nil {
		return Result{}, err
	}
	if !req.Deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, req.Deadline)
		defer cancel()
	}
	s := &scanner{req: req, lim: req.Limits.withDefaults(), m: m, literal: []byte(m.Literal()), readAt: time.Now()}
	s.out.Files = []zoekt.FileMatch{}
	for _, f := range files {
		if err = ctx.Err(); err != nil {
			break
		}
		var paths []string
		for _, p := range f.Paths {
			if inScope(p, nil, req.Paths) && s.m.AllowsPath(p) {
				paths = append(paths, p)
			}
		}
		if len(paths) == 0 {
			continue
		}
		s.out.Stats.CandidateFiles += len(paths)
		if int64(len(f.Content)) > s.lim.MaxFileBytes {
			s.out.Stats.SkippedLargeFiles += len(paths)
			continue
		}
		s.out.Stats.ScannedFiles += len(paths)
		s.out.Stats.ScannedBytes += int64(len(f.Content))
		if err = s.matchFile(ctx, &candidate{paths: paths}, f.Content); err != nil {
			break
		}
	}
	switch {
	case err == nil:
		s.out.Stats.StopReason = "complete"
	case errors.Is(err, errStop):
	case errors.Is(err, context.DeadlineExceeded):
		s.out.Stats.StopReason = "timeout"
	case errors.Is(err, context.Canceled):
		s.out.Stats.StopReason = "canceled"
	default:
		return s.out, err
	}
	return s.out, nil
}

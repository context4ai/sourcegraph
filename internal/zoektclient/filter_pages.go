package zoektclient

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
)

// rawPage is what a post-filter needs to know about one engine answer.
type rawPage struct {
	names      []string
	fileCount  int
	matchCount int
	cancelled  int
	skipped    int
	crashes    int
	shards     int
}

func readRawPage(raw json.RawMessage) rawPage {
	var r struct {
		Files                         []struct{ FileName string }
		FileCount                     int
		MatchCount                    int
		FilesSkippedDueToCancellation int
		FilesSkipped                  int
		Crashes                       int
		ShardsSkipped                 int
	}
	_ = json.Unmarshal(raw, &r)
	p := rawPage{fileCount: r.FileCount, matchCount: r.MatchCount, cancelled: r.FilesSkippedDueToCancellation, skipped: r.FilesSkipped, crashes: r.Crashes, shards: r.ShardsSkipped}
	for _, f := range r.Files {
		p.names = append(p.names, f.FileName)
	}
	return p
}

// more reports candidates beyond this page: matched but not returned, or not
// checked (time limit, skipped files or shards, or the match budget: the
// in-process engine stops at it without counting what it left).
func (p rawPage) more() bool {
	return p.fileCount > len(p.names) || p.cancelled > 0 || p.skipped > 0 || p.shards > 0 || p.matchCount >= engineMatchBudget
}

// stopPaging: the time ran out or the answer grew too large; keep what was
// found. A caller's cancellation is not a reason to answer.
func stopPaging(ctx context.Context, err error) (bool, error) {
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return true, context.Canceled
	}
	return errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || isTooLarge(err), nil
}

func isTooLarge(err error) bool {
	var ce *contract.Error
	return errors.As(err, &ce) && ce.Code == "ENGINE_RESPONSE_TOO_LARGE"
}

// filterMore continues a post-filtered search (Unicode word boundary, byte
// globs) over further engine candidates. The engine matches a broader query
// and returns one page; when the filter drops those candidates (e.g. \bft\b
// against "left", "shift"), real matches may sit in candidates the page did
// not include. Following pages exclude every candidate already checked, until
// a page's worth of files or matched lines is found, no candidates remain,
// maxFilterPages, a page that brings nothing new, or the shared deadline.
//
// The answer counts every verified file and line found (FileCount,
// MatchCount), shows at most the display budget within MaxResponseBytes, and
// says whether engine candidates remain unchecked (MoreCandidates; partial)
// apart from verified results not shown (FileCount above the files shown;
// truncated). Engine counters of the last page describe what remains.
func (c *Client) filterMore(ctx context.Context, identities map[uint32]Target, ids []uint32, query string, budget displayBudget, exclude []string, filter *patternFilter, raw, filtered json.RawMessage) (json.RawMessage, error) {
	page := readRawPage(raw)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(filtered, &fields); err != nil {
		return nil, err
	}
	var first []json.RawMessage
	if err := json.Unmarshal(fields["Files"], &first); err != nil {
		return nil, err
	}
	if len(page.names) == 0 {
		// Nothing returned and nothing to exclude: a repeat of the same query
		// would only spend the remaining time on the same answer, and there
		// is no file whose counts could be stale.
		return filtered, nil
	}
	// Every other answer, paged or not, ends below: counts of verified files
	// and lines, MoreCandidates while engine candidates remain unchecked.
	kept, keptNames := []json.RawMessage{}, map[string]bool{}
	lines := 0
	add := func(files []json.RawMessage) {
		for _, f := range files {
			var meta struct {
				FileName    string
				LineMatches []json.RawMessage
			}
			_ = json.Unmarshal(f, &meta)
			if keptNames[meta.FileName] {
				continue
			}
			keptNames[meta.FileName] = true
			kept = append(kept, f)
			lines += len(meta.LineMatches)
		}
	}
	add(first)
	checked := map[string]bool{}
	order := []string{}
	for _, n := range page.names {
		if !checked[n] {
			checked[n] = true
			order = append(order, n)
		}
	}
	crashes, responseTruncated := page.crashes, string(fields["ResponseTruncated"]) == "true"
	pages := 1
	for page.more() && len(kept) < budget.files && lines < budget.matches && pages < maxFilterPages {
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 300*time.Millisecond {
			break
		}
		skip := append(append([]string{}, exclude...), order...)
		if c.local == nil && len(skip) > MaxRemoteExcludePaths {
			break
		}
		next, err := c.searchAttempt(ctx, identities, ids, query, budget, skip)
		if stop, cerr := stopPaging(ctx, err); cerr != nil {
			return nil, cerr
		} else if stop {
			break
		}
		if err != nil {
			return nil, err
		}
		nextPage := readRawPage(next)
		verified, err := filter.apply(ctx, next)
		if stop, cerr := stopPaging(ctx, err); cerr != nil {
			return nil, cerr
		} else if stop {
			break
		}
		if err != nil {
			return nil, err
		}
		pages++
		var vf struct {
			Files             []json.RawMessage
			ResponseTruncated bool
		}
		if err := json.Unmarshal(verified, &vf); err != nil {
			return nil, err
		}
		fresh := 0
		for _, n := range nextPage.names {
			if !checked[n] {
				checked[n] = true
				order = append(order, n)
				fresh++
			}
		}
		add(vf.Files)
		crashes += nextPage.crashes
		responseTruncated = responseTruncated || vf.ResponseTruncated
		page = nextPage
		if fresh == 0 {
			break // the engine repeats itself; stop rather than loop
		}
	}
	total, totalLines := len(kept), lines
	// Show at most the display budget of files and lines.
	shown, shownLines := kept, 0
	for i, f := range kept {
		var meta struct{ LineMatches []json.RawMessage }
		_ = json.Unmarshal(f, &meta)
		if i >= budget.files || (shownLines > 0 && shownLines+len(meta.LineMatches) > budget.matches) {
			shown = kept[:i]
			break
		}
		shownLines += len(meta.LineMatches)
	}
	set := func(k string, v any) { fields[k], _ = json.Marshal(v) }
	set("FileCount", total)
	if budget.filesOnly {
		delete(fields, "MatchCount") // file-only pages carry no lines to count
	} else {
		set("MatchCount", totalLines)
	}
	// The last page's engine counters describe the candidates still unchecked.
	set("FilesSkippedDueToCancellation", page.cancelled)
	set("FilesSkipped", page.skipped)
	set("ShardsSkipped", page.shards)
	set("Crashes", crashes)
	set("CandidatesChecked", len(order))
	set("FilterPages", pages)
	set("MoreCandidates", page.more())
	if responseTruncated {
		set("ResponseTruncated", true)
	}
	for {
		set("Files", shown)
		out, err := json.Marshal(fields)
		if err != nil {
			return nil, err
		}
		if len(out) <= MaxResponseBytes || len(shown) == 0 {
			return out, nil
		}
		shown = shown[:len(shown)/2]
		set("ResponseTruncated", true)
	}
}

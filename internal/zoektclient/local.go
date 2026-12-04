package zoektclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/index"
	"github.com/sourcegraph/zoekt/query"
)

// Local limits (design: idle cache target 2000 shards / 12 GiB of mappings;
// at most 8 concurrent searches; at most 2 versions opened at once).
var (
	LocalIdleShards  = 2000
	LocalIdleBytes   = int64(12 << 30)
	LocalIdleTimeout = 30 * time.Minute
	localSearches    = 8
	localOpens       = 2
)

var shardName = regexp.MustCompile(`^snapshot-[0-9]+_[A-Za-z0-9_.-]+\.zoekt$`)

// Local searches index generations in this process. A generation is opened
// by the full paths its manifest lists (never by scanning a directory, which
// lags on NFS) and closed only when no search holds it: Zoekt unmaps a shard
// on Close, and an unmapped shard must not be read.
type Local struct {
	root     string
	mu       sync.Mutex
	versions map[uint32]*localVersion
	opening  map[uint32]chan struct{}
	searches chan struct{}
	opens    chan struct{}
	stop     chan struct{}
	closed   bool
}

type localVersion struct {
	id        uint32
	searchers []zoekt.Searcher
	documents int
	bytes     int64
	refs      int
	used      time.Time
	retired   bool
}

func NewLocal(root string) *Client {
	l := &Local{root: root, versions: map[uint32]*localVersion{}, opening: map[uint32]chan struct{}{}, searches: make(chan struct{}, localSearches), opens: make(chan struct{}, localOpens), stop: make(chan struct{})}
	go l.sweep()
	return &Client{local: l}
}

// sweep closes versions idle past LocalIdleTimeout even when no search runs:
// collection removes generations unreferenced for longer than that (see the
// service's expiredAge), so no mapping outlives its files.
func (l *Local) sweep() {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-tick.C:
			l.mu.Lock()
			if !l.closed {
				l.evictLocked()
			}
			l.mu.Unlock()
		}
	}
}

type localManifest struct {
	Shards    []string
	Documents int
	Target    Target
}

func (l *Local) acquire(ctx context.Context, id uint32) (*localVersion, error) {
	for {
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			return nil, fail("ENGINE_UNAVAILABLE", "Search engine is stopping.", 503, true)
		}
		if v := l.versions[id]; v != nil {
			v.refs++
			v.used = time.Now()
			l.mu.Unlock()
			return v, nil
		}
		if wait, ok := l.opening[id]; ok {
			l.mu.Unlock()
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		done := make(chan struct{})
		l.opening[id] = done
		l.mu.Unlock()
		v, err := l.open(ctx, id)
		l.mu.Lock()
		delete(l.opening, id)
		close(done)
		if err != nil {
			l.mu.Unlock()
			return nil, err
		}
		v.refs = 1
		v.used = time.Now()
		l.versions[id] = v
		l.evictLocked()
		l.mu.Unlock()
		return v, nil
	}
}

func (l *Local) open(ctx context.Context, id uint32) (*localVersion, error) {
	select {
	case l.opens <- struct{}{}:
		defer func() { <-l.opens }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	started := time.Now()
	raw, err := os.ReadFile(filepath.Join(l.root, "manifests", strconv.FormatUint(uint64(id), 10)+".json"))
	if err != nil {
		return nil, fail("INDEX_NOT_READY", "Index generation is not available on this instance; retry.", 503, true)
	}
	var m localManifest
	if json.Unmarshal(raw, &m) != nil || len(m.Shards) == 0 || m.Target.RepositoryID != id {
		return nil, fail("INDEX_NOT_READY", "Index manifest is invalid.", 503, true)
	}
	v := &localVersion{id: id}
	for _, name := range m.Shards {
		if !shardName.MatchString(name) {
			v.close()
			return nil, fail("INDEX_NOT_READY", "Index manifest is invalid.", 503, true)
		}
		f, err := os.Open(filepath.Join(l.root, "index", name))
		if err != nil {
			v.close()
			return nil, fail("INDEX_NOT_READY", "Index shard is not available; retry.", 503, true)
		}
		if info, err := f.Stat(); err == nil {
			v.bytes += info.Size()
		}
		file, err := index.NewIndexFile(f) // mmaps and closes f
		if err != nil {
			v.close()
			return nil, fail("INDEX_NOT_READY", "Index shard could not be opened.", 503, true)
		}
		s, err := index.NewSearcher(file)
		if err != nil {
			file.Close()
			v.close()
			return nil, fail("INDEX_NOT_READY", "Index shard could not be read.", 503, true)
		}
		v.searchers = append(v.searchers, s)
	}
	for _, s := range v.searchers {
		list, err := s.List(ctx, &query.Const{Value: true}, nil)
		if err != nil {
			v.close()
			return nil, fail("INDEX_NOT_READY", "Index shard could not be listed.", 503, true)
		}
		for _, r := range list.Repos {
			v.documents += r.Stats.Documents
		}
	}
	slog.Debug("index generation opened", "generation", id, "shards", len(v.searchers), "bytes", v.bytes, "duration_ms", time.Since(started).Milliseconds())
	return v, nil
}

func (v *localVersion) close() {
	for _, s := range v.searchers {
		s.Close()
	}
	v.searchers = nil
}

func (l *Local) release(v *localVersion) {
	l.mu.Lock()
	defer l.mu.Unlock()
	v.refs--
	v.used = time.Now()
	if v.refs == 0 && (v.retired || l.closed) {
		if l.versions[v.id] == v {
			delete(l.versions, v.id)
		}
		v.close()
		return
	}
	l.evictLocked()
}

// evictLocked closes idle versions, least recently used first, while the idle
// cache exceeds its target or a version stayed unused too long.
func (l *Local) evictLocked() {
	var idle []*localVersion
	shards, bytes := 0, int64(0)
	for _, v := range l.versions {
		if v.refs == 0 {
			idle = append(idle, v)
			shards += len(v.searchers)
			bytes += v.bytes
		}
	}
	sort.Slice(idle, func(i, j int) bool { return idle[i].used.Before(idle[j].used) })
	for _, v := range idle {
		if shards <= LocalIdleShards && bytes <= LocalIdleBytes && time.Since(v.used) < LocalIdleTimeout {
			break
		}
		delete(l.versions, v.id)
		shards -= len(v.searchers)
		bytes -= v.bytes
		v.close()
	}
}

// Retire closes a generation that is being removed once no search holds it.
func (l *Local) Retire(id uint32) {
	l.mu.Lock()
	defer l.mu.Unlock()
	v := l.versions[id]
	if v == nil {
		return
	}
	v.retired = true
	if v.refs == 0 {
		delete(l.versions, id)
		v.close()
	}
}

func (l *Local) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed && l.stop != nil {
		close(l.stop)
	}
	l.closed = true
	for id, v := range l.versions {
		if v.refs == 0 {
			delete(l.versions, id)
			v.close()
		}
	}
}

// LocalStats reports the open generations (diagnostics).
type LocalStats struct {
	Versions int   `json:"open_versions"`
	Shards   int   `json:"open_shards"`
	Bytes    int64 `json:"mapped_bytes"`
	InUse    int   `json:"in_use_versions"`
}

func (l *Local) Stats() LocalStats {
	l.mu.Lock()
	defer l.mu.Unlock()
	var s LocalStats
	for _, v := range l.versions {
		s.Versions++
		s.Shards += len(v.searchers)
		s.Bytes += v.bytes
		if v.refs > 0 {
			s.InUse++
		}
	}
	return s
}

// search returns the same envelope as zoekt-webserver's /api/search.
func (l *Local) search(ctx context.Context, ids []uint32, q string, opts *zoekt.SearchOptions) ([]byte, error) {
	return l.searchExcluding(ctx, ids, q, nil, opts)
}

// searchExcluding is search without the files named in exclude.
func (l *Local) searchExcluding(ctx context.Context, ids []uint32, q string, exclude []string, opts *zoekt.SearchOptions) ([]byte, error) {
	parsed, err := query.Parse(q)
	if err != nil {
		return nil, fail("INVALID_QUERY", "Search engine rejected the query.", 400, false)
	}
	parsed = query.NewAnd(parsed, query.NewRepoIDs(ids...))
	if len(exclude) > 0 {
		set := make(map[string]struct{}, len(exclude))
		for _, p := range exclude {
			set[p] = struct{}{}
		}
		parsed = query.NewAnd(parsed, &query.Not{Child: &query.FileNameSet{Set: set}})
	}
	select {
	case l.searches <- struct{}{}:
		defer func() { <-l.searches }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	var held []*localVersion
	defer func() {
		for _, v := range held {
			l.release(v)
		}
	}()
	for _, id := range ids {
		v, err := l.acquire(ctx, id)
		if err != nil {
			return nil, err
		}
		held = append(held, v)
	}
	if opts.MaxWallTime > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.MaxWallTime)
		defer cancel()
	}
	aggregate := &zoekt.SearchResult{RepoURLs: map[string]string{}, LineFragments: map[string]string{}}
	matches := 0
	total, searched := 0, 0
	for _, v := range held {
		total += len(v.searchers)
	}
	// Shards left unsearched because the time ran out count as ShardsSkipped,
	// like the engine's own count, so the answer reports a deadline.
search:
	for _, v := range held {
		for _, s := range v.searchers {
			if err := ctx.Err(); err != nil {
				if errors.Is(err, context.Canceled) {
					return nil, err // the caller gave up: no partial answer
				}
				aggregate.Stats.ShardsSkipped += total - searched
				break search
			}
			if opts.TotalMaxMatchCount > 0 && matches >= opts.TotalMaxMatchCount {
				break search // the match budget is spent; MatchCount says so
			}
			searched++
			r, err := s.Search(ctx, parsed, opts)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return nil, err
				}
				if errors.Is(err, context.DeadlineExceeded) {
					aggregate.Stats.ShardsSkipped += total - searched + 1
					break search
				}
				return nil, fail("ENGINE_UNAVAILABLE", "Search engine request failed.", 503, true)
			}
			aggregate.Stats.Add(r.Stats)
			aggregate.Files = append(aggregate.Files, r.Files...)
			for k, u := range r.RepoURLs {
				aggregate.RepoURLs[k] = u
			}
			for k, u := range r.LineFragments {
				aggregate.LineFragments[k] = u
			}
			matches += r.Stats.MatchCount
		}
	}
	// The engine notes a cancellation inside a shard only in its stats; a
	// caller that gave up gets the cancellation, not a partial answer.
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, ctx.Err()
	}
	aggregate.Files = index.SortAndTruncateFiles(aggregate.Files, opts)
	if aggregate.Files == nil {
		aggregate.Files = []zoekt.FileMatch{}
	}
	// Marshal while the generations are held: results point into mappings.
	return json.Marshal(struct{ Result *zoekt.SearchResult }{aggregate})
}

func (l *Local) loaded(ctx context.Context, id uint32, shards, documents int) (bool, error) {
	v, err := l.acquire(ctx, id)
	if err != nil {
		var ce *contract.Error
		if errors.As(err, &ce) && ce.Code == "INDEX_NOT_READY" {
			return false, nil // not visible yet; the caller polls
		}
		return false, err
	}
	defer l.release(v)
	if len(v.searchers) != shards || v.documents != documents {
		return false, fmt.Errorf("index generation %d has %d shards / %d documents, manifest %d / %d", id, len(v.searchers), v.documents, shards, documents)
	}
	return true, nil
}

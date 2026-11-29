package service

import (
	"context"
	"log/slog"
	"maps"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/gitstore"
)

type Metric struct {
	Requests int64 `json:"requests" bson:"requests"`
	Errors   int64 `json:"errors" bson:"errors"`
	// Warnings are requests refused for what the caller asked (see
	// contract.IsWarning); they are not errors and do not count toward the
	// error rate.
	Warnings int64     `json:"warnings,omitempty" bson:"warnings,omitempty"`
	TotalMS  int64     `json:"total_ms" bson:"total_ms"`
	MaxMS    int64     `json:"max_ms" bson:"max_ms"`
	Latency  [17]int64 `json:"latency_buckets" bson:"latency_buckets"`
}

// Disjoint histogram buckets, in milliseconds; the final bucket is overflow.
// A percentile is an upper bound, not an exact request latency.
var latencyBounds = [...]int64{1, 2, 5, 10, 20, 50, 100, 200, 500, 1000, 2000, 5000, 10000, 30000, 60000, 120000}

type Bucket struct {
	Minute      int64             `json:"minute_unix" bson:"minute_unix"`
	ByOperation map[string]Metric `json:"by_operation" bson:"by_operation"`
	ByRepo      map[string]Metric `json:"by_repo" bson:"by_repo"`
	// ByRevision splits searches by how the revision was named and answered:
	// "<operation>/branch" or "<operation>/sha" (operation search or
	// search_unindexed).
	ByRevision map[string]Metric `json:"by_revision,omitempty" bson:"by_revision,omitempty"`
}
type observation struct {
	repo, op string
	// revision is "branch" or "sha" for searches, empty otherwise.
	revision string
	finished time.Time
	elapsed  time.Duration
	failed   bool
	warned   bool
	// countOnly observations (ObserveCount) are counted in ByRevision only.
	countOnly bool
}

type Metrics struct {
	queue            chan observation // allocated before accepting requests; never closed
	dropped          atomic.Uint64
	lastPersisted    time.Time
	mu               sync.Mutex
	lastPrunedMinute int64
	buckets          map[int64]*Bucket
	resources        ResourceSample
	// Snapshot construction is serialized separately from query observation.
	// Every response copies the immutable cache after releasing both locks.
	snapshotMu sync.Mutex
	cached     *statisticsSnapshot
}

type statisticsSnapshot struct {
	sampledAt, expiresAt time.Time
	buckets              []Bucket
	resources            ResourceSample
	storage              map[string]uint64
	persisted            time.Time
}

func copyBuckets(in []Bucket) []Bucket {
	out := make([]Bucket, len(in))
	for i, b := range in {
		out[i] = Bucket{Minute: b.Minute, ByOperation: maps.Clone(b.ByOperation), ByRepo: maps.Clone(b.ByRepo), ByRevision: maps.Clone(b.ByRevision)}
	}
	return out
}

// outcome splits a query result into a service error or a caller-side warning.
// A request the caller abandoned stays an error: callers give up when the
// service is slow, so counting cancellations keeps a stall in the error rate.
func outcome(err error) (failed, warned bool) {
	if contract.IsWarning(err) {
		return false, true
	}
	return err != nil, false
}

// ObserveSearch is Observe for a search, also counted by revision kind.
func (m *Metrics) ObserveSearch(repo, op, revision string, start time.Time, failed, warned bool) {
	finished := time.Now()
	if len(repo) > 512 {
		repo = "_overflow"
	}
	select {
	case m.queue <- observation{repo: strings.Clone(repo), op: op, revision: revision, finished: finished, elapsed: finished.Sub(start), failed: failed, warned: warned}:
	default:
		m.dropped.Add(1)
	}
}

// ObserveCount counts an event that is not a query, such as a preparation
// request, as ByRevision["<op>/<label>"]; query totals do not include it.
func (m *Metrics) ObserveCount(op, label string) {
	select {
	case m.queue <- observation{op: op, revision: label, finished: time.Now(), countOnly: true}:
	default:
		m.dropped.Add(1)
	}
}

func (m *Metrics) Observe(repo, op string, start time.Time, failed, warned bool) {
	finished := time.Now()
	// Invalid requests may carry arbitrarily long repository names. Do not retain
	// their request buffers in telemetry. Valid repository names fit this bound.
	if len(repo) > 512 {
		repo = "_overflow"
	}
	repo = strings.Clone(repo)
	select {
	case m.queue <- observation{repo: repo, op: op, finished: finished, elapsed: finished.Sub(start), failed: failed, warned: warned}:
	default:
		m.dropped.Add(1)
	}
}

// Only the background collector updates buckets. Slow snapshots or persistence
// can never make a request wait for this mutex.
func (m *Metrics) collect(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case event := <-m.queue:
			m.aggregate(event)
		}
	}
}

func (m *Metrics) aggregate(event observation) {
	repo, op, failed, warned := event.repo, event.op, event.failed, event.warned
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.buckets == nil {
		m.buckets = map[int64]*Bucket{}
	}
	minute := event.finished.Unix() / 60 * 60
	if minute > m.lastPrunedMinute {
		for k := range m.buckets {
			if k < minute-86340 {
				delete(m.buckets, k)
			}
		}
		m.lastPrunedMinute = minute
	}
	b := m.buckets[minute]
	if b == nil {
		b = &Bucket{Minute: minute, ByOperation: map[string]Metric{}, ByRepo: map[string]Metric{}}
		m.buckets[minute] = b
	}
	elapsed := event.elapsed
	ms := elapsed.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	bin := sort.Search(len(latencyBounds), func(i int) bool { return elapsed <= time.Duration(latencyBounds[i])*time.Millisecond })
	add := func(v Metric) Metric {
		v.Requests++
		v.Latency[bin]++
		v.TotalMS += ms
		if ms > v.MaxMS {
			v.MaxMS = ms
		}
		if failed {
			v.Errors++
		}
		if warned {
			v.Warnings++
		}
		return v
	}
	if !event.countOnly {
		b.ByOperation[op] = add(b.ByOperation[op])
	}
	if event.revision != "" {
		if b.ByRevision == nil {
			b.ByRevision = map[string]Metric{}
		}
		key := op + "/" + event.revision
		b.ByRevision[key] = add(b.ByRevision[key])
	}
	if event.countOnly {
		return
	}
	if _, ok := b.ByRepo[repo]; ok || len(b.ByRepo) < 256 {
		b.ByRepo[repo] = add(b.ByRepo[repo])
	} else {
		b.ByRepo["_overflow"] = add(b.ByRepo["_overflow"])
	}
}
func (s *Service) statisticsSnapshot(now time.Time) *statisticsSnapshot {
	s.metrics.snapshotMu.Lock()
	defer s.metrics.snapshotMu.Unlock()
	if cached := s.metrics.cached; cached != nil && now.Before(cached.expiresAt) {
		return cached
	}
	s.metrics.mu.Lock()
	buckets := []Bucket{}
	for k, v := range s.metrics.buckets {
		if k < now.Unix()/60*60-86340 {
			delete(s.metrics.buckets, k)
			continue
		}
		copy := Bucket{Minute: v.Minute, ByOperation: maps.Clone(v.ByOperation), ByRepo: maps.Clone(v.ByRepo), ByRevision: maps.Clone(v.ByRevision)}
		buckets = append(buckets, copy)
	}
	resources, persisted := copyResources(s.metrics.resources), s.metrics.lastPersisted
	s.metrics.mu.Unlock()
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].Minute < buckets[j].Minute })
	var fs syscall.Statfs_t
	e := syscall.Statfs(s.Root, &fs)
	var storage map[string]uint64
	if e == nil {
		total, free, _, _ := gitstore.VolumeSpace(s.Root)
		storage = map[string]uint64{"total_bytes": total, "available_bytes": free}
		// network = 1 when the data root is a network file system.
		switch uint32(fs.Type) {
		case 0x6969, 0xFF534D42, 0xFE534D42, 0x517B: // NFS, CIFS, SMB2, SMB
			storage["network"] = 1
		default:
			storage["network"] = 0
		}
	}
	s.metrics.cached = &statisticsSnapshot{sampledAt: now.UTC(), expiresAt: now.Add(time.Second), buckets: buckets, storage: storage, resources: resources, persisted: persisted}
	return s.metrics.cached
}

func (s *Service) Statistics() any {
	v := s.statisticsSnapshot(time.Now())
	// The returned maps, slices and optional resource values belong to this
	// caller. Their allocation/copying never holds the Observe mutex.
	return map[string]any{"observations_dropped": s.metrics.dropped.Load(), "observations_pending": len(s.metrics.queue), "instance_id": s.boot, "sampled_at": v.sampledAt, "buckets": copyBuckets(v.buckets), "storage": maps.Clone(v.storage), "resources": copyResources(v.resources), "index_collection": s.IndexCollection(), "git_readers": s.gitReaders(), "storage_summary": s.storageSummary.Load(), "latency_bounds_ms": latencyBounds, "latency_bucket_mode": "disjoint-upper-bounds-with-overflow", "last_persisted_at": v.persisted, "scope": "current process search/read/read_many and remote reads (diff_metadata/blob/blobs/scope_availability/directories); 24-hour rolling minute buckets; P95 is a histogram upper bound; snapshot cached up to one second"}
}

// PublishObservations is independent of query execution. Missing samples stay
// missing; failed telemetry never changes readiness or delays a response.
func (s *Service) PublishObservations(ctx context.Context) {
	logsDone := make(chan struct{})
	go func() { defer close(logsDone); s.QueryLogs.Run(ctx, slog.Default()) }()
	defer func() { <-logsDone }()
	collectorDone := make(chan struct{})
	go func() { defer close(collectorDone); s.metrics.collect(ctx) }()
	defer func() { <-collectorDone }()
	resourcesDone := make(chan struct{})
	go func() { defer close(resourcesDone); s.sampleResources(ctx) }()
	defer func() { <-resourcesDone }()
	db, ok := s.DB.(interface {
		PrepareTelemetry(context.Context) error
		WriteObservation(context.Context, string, any, time.Time) error
	})
	if !ok {
		<-ctx.Done()
		return
	}
	prepared := false
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			budget, stop := context.WithTimeout(ctx, 3*time.Second)
			if !prepared {
				prepared = db.PrepareTelemetry(budget) == nil
			}
			if prepared {
				snapshot := observationPayload(s.Statistics().(map[string]any))
				if db.WriteObservation(budget, s.boot, snapshot, time.Now().UTC()) == nil {
					s.metrics.mu.Lock()
					s.metrics.lastPersisted = time.Now().UTC()
					s.metrics.mu.Unlock()
				}

			}
			stop()
		}
	}
}

// Keep persisted heartbeats bounded: no per-minute/per-repository histograms.
// The operations page reads current-process detail separately.
func observationPayload(snapshot map[string]any) map[string]any {
	cutoff := time.Now().Unix()/60*60 - 3540
	repos := map[string]int64{}
	var requests, failed, warned int64
	for _, b := range snapshot["buckets"].([]Bucket) {
		if b.Minute < cutoff {
			continue
		}
		for _, m := range b.ByOperation {
			requests += m.Requests
			failed += m.Errors
			warned += m.Warnings
		}
		for repo, m := range b.ByRepo {
			if _, ok := repos[repo]; !ok && len(repos) >= 256 {
				repo = "_overflow"
			}
			repos[repo] += m.Requests
		}
	}
	// Repository names may contain dots, which must not become Mongo field keys.
	type traffic struct {
		Repo     string `json:"repo" bson:"repo"`
		Requests int64  `json:"requests" bson:"requests"`
	}
	items := []traffic{}
	for repo, n := range repos {
		items = append(items, traffic{repo, n})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Repo < items[j].Repo })
	return map[string]any{"observations_dropped": snapshot["observations_dropped"], "schema": 2, "instance_id": snapshot["instance_id"], "sampled_at": snapshot["sampled_at"], "resources": snapshot["resources"], "storage": snapshot["storage"], "index_collection": snapshot["index_collection"], "git_readers": snapshot["git_readers"], "storage_summary": snapshot["storage_summary"], "requests_60m": requests, "errors_60m": failed, "warnings_60m": warned, "repo_requests_60m": items}
}

// gitReaders reports this process's Git reader pool (nil without one).
func (s *Service) gitReaders() any {
	// Not s.Git: a storage change replaces it under s.mu.
	if st, ok := s.readerStats.Load().ReaderStats(); ok {
		return st
	}
	return nil
}

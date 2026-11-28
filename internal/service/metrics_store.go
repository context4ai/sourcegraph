package service

import (
	"bufio"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/context4ai/sourcegraph/internal/naslog"
)

// Request statistics on the shared data root: every instance appends one line
// per closed minute (naslog.Metrics); the leader appends one cluster-wide line
// per closed hour (naslog.MetricsHourly). Queries only read files.

type storedRepoMetric struct {
	Repo   string `json:"repo"`
	Metric Metric `json:"metric"`
}
type storedBucket struct {
	Minute      int64              `json:"minute_unix"`
	ByOperation map[string]Metric  `json:"by_operation"`
	ByRepo      []storedRepoMetric `json:"by_repo,omitempty"`
	ByRevision  map[string]Metric  `json:"by_revision,omitempty"`
}

const maxStoredRepos = 256

func addMetric(a, b Metric) Metric {
	a.Requests += b.Requests
	a.Errors += b.Errors
	a.Warnings += b.Warnings
	a.TotalMS += b.TotalMS
	if b.MaxMS > a.MaxMS {
		a.MaxMS = b.MaxMS
	}
	for i := range a.Latency {
		a.Latency[i] += b.Latency[i]
	}
	return a
}

func mergeInto(dst *Bucket, src Bucket) {
	if dst.ByOperation == nil {
		dst.ByOperation = map[string]Metric{}
	}
	if dst.ByRepo == nil {
		dst.ByRepo = map[string]Metric{}
	}
	for k, v := range src.ByOperation {
		dst.ByOperation[k] = addMetric(dst.ByOperation[k], v)
	}
	for k, v := range src.ByRepo {
		dst.ByRepo[k] = addMetric(dst.ByRepo[k], v)
	}
	if len(src.ByRevision) > 0 && dst.ByRevision == nil {
		dst.ByRevision = map[string]Metric{}
	}
	for k, v := range src.ByRevision {
		dst.ByRevision[k] = addMetric(dst.ByRevision[k], v)
	}
}

func toStored(b Bucket) storedBucket {
	out := storedBucket{Minute: b.Minute, ByOperation: b.ByOperation, ByRevision: b.ByRevision}
	names := make([]string, 0, len(b.ByRepo))
	for name := range b.ByRepo {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool { return b.ByRepo[names[i]].Requests > b.ByRepo[names[j]].Requests })
	var overflow Metric
	for i, name := range names {
		if i >= maxStoredRepos || name == "_overflow" {
			overflow = addMetric(overflow, b.ByRepo[name])
			continue
		}
		out.ByRepo = append(out.ByRepo, storedRepoMetric{name, b.ByRepo[name]})
	}
	if overflow.Requests > 0 {
		out.ByRepo = append(out.ByRepo, storedRepoMetric{"_overflow", overflow})
	}
	return out
}

func fromStored(s storedBucket) Bucket {
	b := Bucket{Minute: s.Minute, ByOperation: s.ByOperation, ByRepo: map[string]Metric{}, ByRevision: s.ByRevision}
	if b.ByOperation == nil {
		b.ByOperation = map[string]Metric{}
	}
	for _, r := range s.ByRepo {
		b.ByRepo[r.Repo] = addMetric(b.ByRepo[r.Repo], r.Metric)
	}
	return b
}

// metricsFiles holds this instance's statistics writer and a short query cache.
type metricsFiles struct {
	writer     *naslog.Writer
	lastMinute int64
	mu         sync.Mutex
	cache      map[int]cachedWindow
	summarized int64 // leader: last hour already summarized
}
type cachedWindow struct {
	at      time.Time
	buckets []Bucket
	step    int
}

// UseLogFiles enables statistics on the shared data root.
func (s *Service) UseLogFiles(w *naslog.Writer) {
	s.files = &metricsFiles{writer: w, cache: map[int]cachedWindow{}}
}

// persistMetrics appends every closed minute not yet written. final also
// writes the current, partial minute (shutdown).
func (s *Service) persistMetrics(final bool) {
	f := s.files
	if f == nil {
		return
	}
	now := time.Now().Unix() / 60 * 60
	limit := now - 60
	if final {
		limit = now
	}
	buckets := s.statisticsSnapshot(time.Now()).buckets
	sort.Slice(buckets, func(i, j int) bool { return buckets[i].Minute < buckets[j].Minute })
	for _, b := range buckets {
		if b.Minute <= f.lastMinute || b.Minute > limit {
			continue
		}
		line, err := json.Marshal(toStored(b))
		if err == nil {
			f.writer.Write(line)
			f.lastMinute = b.Minute
		}
	}
}

// readLines calls fn for every JSON line of the files of the given days in dir.
func readLines(dir string, days []string, fn func([]byte)) {
	for _, d := range days {
		file, err := os.Open(filepath.Join(dir, d))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(file)
		sc.Buffer(make([]byte, 64<<10), 8<<20)
		for sc.Scan() {
			fn(sc.Bytes())
		}
		file.Close()
	}
}

// readCategory reads the given days of every instance directory of a category.
func readCategory(root, category string, days []string, fn func([]byte)) {
	base := naslog.Dir(root, category)
	dirs, _ := os.ReadDir(base)
	for _, d := range dirs {
		if d.IsDir() {
			readLines(filepath.Join(base, d.Name()), days, fn)
		}
	}
}

func total(b Bucket) int64 {
	var n int64
	for _, m := range b.ByOperation {
		n += m.Requests
	}
	return n
}

func daysBetween(from, to int64) []string {
	var out []string
	for d := time.Unix(from, 0).UTC().Truncate(24 * time.Hour); !d.After(time.Unix(to, 0).UTC()); d = d.Add(24 * time.Hour) {
		out = append(out, naslog.Day(d))
	}
	return out
}

// lineDays lists the day files that can hold lines about [from, to]. Files are
// named after the day a line is written, which for the last minutes of a day
// (flushed after midnight) or an hour summarized after it ends is the next day.
func lineDays(from, to int64) []string {
	return daysBetween(from, to+24*3600)
}

// minuteBuckets sums every instance's minute lines in [from, to], bucketed by step.
func (s *Service) minuteBuckets(from, to, step int64) map[int64]*Bucket {
	sum := map[int64]*Bucket{}
	readCategory(s.Root, naslog.Metrics, lineDays(from, to), func(line []byte) {
		var sb storedBucket
		if json.Unmarshal(line, &sb) != nil || sb.Minute < from || sb.Minute > to {
			return
		}
		k := sb.Minute / step * step
		if sum[k] == nil {
			sum[k] = &Bucket{Minute: k}
		}
		mergeInto(sum[k], fromStored(sb))
	})
	return sum
}

// sharedBuckets sums all instances over the window: minute lines up to 24
// hours; the leader's hourly lines beyond, plus minute lines for hours not
// summarized yet. Results are cached for 30 seconds.
func (s *Service) sharedBuckets(ctx context.Context, minutes int) ([]Bucket, int, bool) {
	f := s.files
	if f == nil {
		return nil, 0, false
	}
	f.mu.Lock()
	if c, ok := f.cache[minutes]; ok && time.Since(c.at) < 30*time.Second {
		f.mu.Unlock()
		return copyBuckets(c.buckets), c.step, true // callers filter rows in place
	}
	f.mu.Unlock()
	now := time.Now().Unix()
	step := int64(60)
	if minutes > 1440 {
		step = 3600
	}
	to := now / 60 * 60
	from := to - int64(minutes)*60 + 60
	var sum map[int64]*Bucket
	if step == 60 {
		sum = s.minuteBuckets(from, to, 60)
	} else {
		sum = map[int64]*Bucket{}
		last := int64(0)
		readCategory(s.Root, naslog.MetricsHourly, lineDays(from, to), func(line []byte) {
			var sb storedBucket
			if json.Unmarshal(line, &sb) != nil || sb.Minute < from/3600*3600 || sb.Minute > to {
				return
			}
			b := fromStored(sb)
			// An hour summarized twice (leadership changed) keeps the fuller line.
			if old := sum[b.Minute]; old != nil && total(*old) >= total(b) {
				return
			}
			sum[b.Minute] = &b
			if b.Minute > last {
				last = b.Minute
			}
		})
		start := from
		if last > 0 {
			start = last + 3600
		}
		for k, b := range s.minuteBuckets(start, to, 3600) {
			sum[k] = b
		}
	}
	out := make([]Bucket, 0, len(sum))
	for _, b := range sum {
		out = append(out, *b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Minute < out[j].Minute })
	f.mu.Lock()
	f.cache[minutes] = cachedWindow{time.Now(), out, int(step)}
	f.mu.Unlock()
	return copyBuckets(out), int(step), true
}

// SummarizeHours (leader) appends cluster-wide lines for closed hours. An hour
// is summarized two minutes after it ends plus the network file system attribute cache (30 s);
// at most the last 48 hours are considered.
func (s *Service) SummarizeHours(w *naslog.Writer) {
	f := s.files
	if f == nil || w == nil {
		return
	}
	now := time.Now().Unix()
	ready := (now-150)/3600*3600 - 3600 // last hour whose minutes are all visible
	if f.summarized == 0 {
		// Continue after the last summarized hour (another leader may have written it).
		readCategory(s.Root, naslog.MetricsHourly, daysBetween(now-48*3600, now), func(line []byte) {
			var sb storedBucket
			if json.Unmarshal(line, &sb) == nil && sb.Minute > f.summarized {
				f.summarized = sb.Minute
			}
		})
		if f.summarized == 0 {
			// First summary on this data root: cover the hours whose minute
			// files still exist.
			f.summarized = ready - 48*3600
		}
	}
	var first int64
	for h := f.summarized + 3600; h <= ready; h += 3600 {
		if h < now-48*3600 {
			f.summarized = h
			continue
		}
		b := s.minuteBuckets(h, h+3540, 3600)[h]
		if b == nil {
			b = &Bucket{Minute: h, ByOperation: map[string]Metric{}, ByRepo: map[string]Metric{}}
		}
		line, err := json.Marshal(toStored(*b))
		if err != nil {
			return
		}
		w.Write(line)
		if first == 0 {
			first = h
		}
		f.summarized = h
	}
	if first != 0 {
		slog.Info("hourly statistics summarized", "component", "statistics", "from", time.Unix(first, 0).UTC().Format(time.RFC3339), "to", time.Unix(f.summarized, 0).UTC().Format(time.RFC3339))
	}
}

// PruneLogs (leader) removes expired log and statistics files.
func (s *Service) PruneLogs() {
	for category := range naslog.Retention {
		n, err := naslog.Prune(s.Root, category, time.Now())
		if err != nil {
			slog.Warn("log pruning failed", "category", category, "error", err)
		} else if n > 0 {
			slog.Info("expired log files removed", "category", category, "files", n)
		}
	}
}

// leaderAware is the coordinator's view of leadership.
type leaderAware interface{ IsLeader() bool }

// runStatisticsFiles appends closed minutes; the leader also summarizes hours
// and prunes expired files once a day.
func (s *Service) runStatisticsFiles(ctx context.Context, hourly *naslog.Writer) {
	if s.files == nil {
		return
	}
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	lastPrune := time.Time{}
	for {
		select {
		case <-ctx.Done():
			s.persistMetrics(true)
			return
		case <-tick.C:
		}
		s.persistMetrics(false)
		l, ok := s.authority.(leaderAware)
		if !ok || !l.IsLeader() {
			continue
		}
		s.SummarizeHours(hourly)
		if time.Since(lastPrune) > 24*time.Hour {
			lastPrune = time.Now()
			s.PruneLogs()
		}
	}
}

// StartStatisticsFiles runs runStatisticsFiles in the background.
func (s *Service) StartStatisticsFiles(ctx context.Context, hourly *naslog.Writer) chan struct{} {
	done := make(chan struct{})
	go func() { defer close(done); s.runStatisticsFiles(ctx, hourly) }()
	return done
}

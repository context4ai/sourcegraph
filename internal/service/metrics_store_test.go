package service

import (
	"context"
	"testing"
	"time"

	"github.com/context4ai/sourcegraph/internal/naslog"
)

// Two instances append their minutes to the shared data root; any instance
// reads the sum (minute files), and the leader's hourly summary agrees.
func TestStatisticsFilesSumInstancesAndSummarizeHours(t *testing.T) {
	root := t.TempDir()
	hour := (time.Now().Unix()/3600 - 2) * 3600
	instance := func(id string, requests int64) *Service {
		w, err := naslog.NewWriter(root, naslog.Metrics, id)
		if err != nil {
			t.Fatal(err)
		}
		s := &Service{Root: root, boot: id, metrics: Metrics{queue: make(chan observation, 1)}}
		s.UseLogFiles(w)
		s.metrics.buckets = map[int64]*Bucket{hour + 600: {Minute: hour + 600, ByOperation: map[string]Metric{"search": {Requests: requests, TotalMS: requests * 10}}, ByRepo: map[string]Metric{"org/a.b": {Requests: requests}}}}
		s.persistMetrics(true)
		w.Close()
		return s
	}
	a := instance("pod-a/1", 3)
	instance("pod-b/1", 4)
	buckets, step, ok := a.sharedBuckets(context.Background(), 1440)
	if !ok || step != 60 || len(buckets) != 1 || buckets[0].ByOperation["search"].Requests != 7 || buckets[0].ByRepo["org/a.b"].Requests != 7 {
		t.Fatalf("minute window: %+v %d %v", buckets, step, ok)
	}
	hourly, err := naslog.NewWriter(root, naslog.MetricsHourly, "pod-a/1")
	if err != nil {
		t.Fatal(err)
	}
	a.SummarizeHours(hourly)
	hourly.Close()
	a.files.cache = map[int]cachedWindow{}
	buckets, step, ok = a.sharedBuckets(context.Background(), 4320)
	var sum int64
	for _, b := range buckets {
		sum += total(b)
	}
	if !ok || step != 3600 || sum != 7 {
		t.Fatalf("hour window: %+v %d sum %d", buckets, step, sum)
	}
	// Expired files go.
	if n, err := naslog.Prune(root, naslog.Metrics, time.Now().Add(10*24*time.Hour)); err != nil || n != 2 {
		t.Fatalf("prune: %d %v", n, err)
	}
}

// Callers filter per-repository rows in place; the cached window must not change.
func TestSharedBucketsReturnCopies(t *testing.T) {
	root := t.TempDir()
	w, err := naslog.NewWriter(root, naslog.Metrics, "pod-a/1")
	if err != nil {
		t.Fatal(err)
	}
	minute := (time.Now().Unix()/60 - 5) * 60
	s := &Service{Root: root, boot: "pod-a/1", metrics: Metrics{queue: make(chan observation, 1)}}
	s.UseLogFiles(w)
	s.metrics.buckets = map[int64]*Bucket{minute: {Minute: minute, ByOperation: map[string]Metric{"search": {Requests: 1}}, ByRepo: map[string]Metric{"org/private": {Requests: 1}}}}
	s.persistMetrics(true)
	w.Close()
	first, _, _ := s.sharedBuckets(context.Background(), 60)
	delete(first[0].ByRepo, "org/private")
	again, _, _ := s.sharedBuckets(context.Background(), 60)
	if again[0].ByRepo["org/private"].Requests != 1 {
		t.Fatal("cached statistics changed by a caller")
	}
}

// A minute of yesterday flushed today lives in today's file; readers of
// yesterday's minutes still count it (the hourly summary of the last hour of a
// day depends on this). Deterministic whatever the time of day.
func TestMinuteLinesWrittenAfterMidnightAreCounted(t *testing.T) {
	root := t.TempDir()
	w, err := naslog.NewWriter(root, naslog.Metrics, "pod-a/1")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if now.Sub(now.Truncate(24*time.Hour)) > 23*time.Hour+55*time.Minute {
		// The last minute of yesterday would be older than the 24-hour window.
		t.Skip("too close to midnight UTC")
	}
	yesterday := now.Truncate(24*time.Hour).Unix() - 60 // 23:59 UTC yesterday
	s := &Service{Root: root, boot: "pod-a/1", metrics: Metrics{queue: make(chan observation, 1)}}
	s.UseLogFiles(w)
	s.metrics.buckets = map[int64]*Bucket{yesterday: {Minute: yesterday, ByOperation: map[string]Metric{"search": {Requests: 5}}, ByRepo: map[string]Metric{}}}
	s.persistMetrics(true)
	w.Close()
	hour := yesterday / 3600 * 3600
	b := s.minuteBuckets(hour, hour+3540, 3600)[hour]
	if b == nil || total(*b) != 5 {
		t.Fatalf("late line lost: %+v", b)
	}
}

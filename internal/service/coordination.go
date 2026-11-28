package service

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/context4ai/sourcegraph/internal/cluster"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
)

// Authority decides which repositories this instance may write (bucket
// ownership on a shared data root) and supplies the database clock estimate.
type Authority interface {
	CanWrite(repoID string) bool
	Now() time.Time
}

// PackRetireDelay keeps replaced Git packs and Git directory generations for
// readers on other instances.
const PackRetireDelay = 2 * time.Hour

// UseAuthority enables shared-root coordination. Without it every repository
// is writable (single host).
func (s *Service) UseAuthority(a Authority) {
	s.authority = a
	s.Git = s.Git.WithRetireDelay(PackRetireDelay)
	if h, ok := a.(heavyGate); ok {
		s.Git = s.Git.WithPackGate(func(ctx context.Context) (func(), error) { return h.HeavyGit(ctx, "repack") })
	}
}

// heavyGate admits first clones and full repacks (one per instance, a few per
// cluster): each holds gigabytes of memory while it parses packs.
type heavyGate interface {
	HeavyGit(ctx context.Context, what string) (func(), error)
}

// heavyGit waits for a heavy-Git turn when coordinated.
func (s *Service) heavyGit(ctx context.Context, what string) (func(), error) {
	if h, ok := s.authority.(heavyGate); ok {
		return h.HeavyGit(ctx, what)
	}
	return func() {}, nil
}

func (s *Service) canWrite(repoID string) bool {
	return s.authority == nil || s.authority.CanWrite(repoID)
}

// now is the clock for job leases: the database clock estimate when
// coordinated, so every instance judges lease expiry alike.
func (s *Service) now() time.Time {
	if s.authority == nil {
		return time.Now().UTC()
	}
	return s.authority.Now().UTC()
}

// gitFor selects the repository's current Git directory generation.
func (s *Service) gitFor(r control.Repository) *gitstore.Store { return s.Git.AtEpoch(r.GitEpoch) }

func bucketOfName(name string) int { return cluster.BucketOf(control.ID(name)) }

// trackWork registers the cancel function of write work on a repository so a
// handover or self-stop can interrupt it.
func (s *Service) trackWork(name string, cancel context.CancelFunc) func() {
	s.repositoryWorkMu.Lock()
	if s.workCancels == nil {
		s.workCancels = map[string][]context.CancelFunc{}
	}
	s.workCancels[name] = append(s.workCancels[name], cancel)
	n := len(s.workCancels[name]) - 1
	s.repositoryWorkMu.Unlock()
	return func() {
		s.repositoryWorkMu.Lock()
		list := s.workCancels[name]
		if n < len(list) {
			list[n] = nil
		}
		empty := true
		for _, c := range list {
			if c != nil {
				empty = false
			}
		}
		if empty {
			delete(s.workCancels, name)
		}
		s.repositoryWorkMu.Unlock()
	}
}

// interruptedByCoordination reports (and clears) whether a repository's work
// was cancelled by a handover or self-stop: such work is released back to the
// queue rather than recorded as failed.
func (s *Service) interruptedByCoordination(name string) bool {
	s.repositoryWorkMu.Lock()
	defer s.repositoryWorkMu.Unlock()
	v := s.interrupted[name]
	delete(s.interrupted, name)
	return v
}

// Drain implements cluster.Workload.
func (s *Service) Drain(buckets []int, force bool) []int {
	want := map[int]bool{}
	for _, b := range buckets {
		want[b] = true
	}
	busy := map[int]bool{}
	cancelled := 0
	s.repositoryWorkMu.Lock()
	for name := range s.repositoryWork {
		if b := bucketOfName(name); want[b] {
			busy[b] = true
			if force {
				for _, c := range s.workCancels[name] {
					if c != nil {
						c()
						cancelled++
					}
				}
				if s.interrupted == nil {
					s.interrupted = map[string]bool{}
				}
				s.interrupted[name] = true
			}
		}
	}
	s.repositoryWorkMu.Unlock()
	if cancelled > 0 {
		slog.Info("write work cancelled for handover", "component", "cluster", "tasks", cancelled)
	}
	var idle []int
	for _, b := range buckets {
		if !busy[b] {
			idle = append(idle, b)
		}
	}
	return idle
}

// StopWrites implements cluster.Workload (self-stop).
func (s *Service) StopWrites() {
	cancelled := 0
	s.repositoryWorkMu.Lock()
	for name, list := range s.workCancels {
		for _, c := range list {
			if c != nil {
				c()
				cancelled++
			}
		}
		if s.interrupted == nil {
			s.interrupted = map[string]bool{}
		}
		s.interrupted[name] = true
	}
	s.repositoryWorkMu.Unlock()
	if cancelled > 0 {
		slog.Warn("write work cancelled by self-stop", "component", "cluster", "tasks", cancelled)
	}
}

// SetDraining makes readiness fail so load balancers stop sending traffic
// (first step of a graceful stop); requests already routed still complete.
func (s *Service) SetDraining() { s.draining.Store(true) }

func (s *Service) Draining() bool { return s.draining.Load() }

// UseClusterStatus exposes the coordinator's state to administrators.
func (s *Service) UseClusterStatus(f func() any) { s.clusterStatus = f }

// ClusterStatus is nil on a single host.
func (s *Service) ClusterStatus() any {
	if s.clusterStatus == nil {
		return map[string]any{"mode": "single-host"}
	}
	return s.clusterStatus()
}

// OwnerID identifies this process in job leases.
func (s *Service) OwnerID() string { return s.boot }

// RemoveInstanceScratch deletes the shared scratch of a process start (member
// ID) that left the cluster long ago. Each start has its own directory, so a
// Pod restarted in place is never affected.
func (s *Service) RemoveInstanceScratch(member string) {
	dir := scratchDir(member)
	if member == "" || member == s.boot || !validInstanceName(dir) {
		return
	}
	if err := os.RemoveAll(filepath.Join(s.Root, "instances", dir)); err != nil {
		slog.Warn("instance scratch removal failed", "member", member, "error", err)
		return
	}
	slog.Info("instance scratch removed", "member", member)
}

// retireGeneration closes an in-process index generation before its files go.
func (s *Service) retireGeneration(id uint32) {
	if s.Engine != nil && s.Engine.Local() != nil {
		s.Engine.Local().Retire(id)
	}
}

// BucketLoads reports each bucket's balancing cost: task seconds of the last
// 72 hours plus 100 per GB of measured Git and index storage.
func (s *Service) BucketLoads(ctx context.Context) ([]cluster.BucketLoad, error) {
	loads := make([]cluster.BucketLoad, cluster.Buckets)
	since := time.Now().Add(-72 * time.Hour)
	after := ""
	for {
		rows, err := s.DB.List(ctx, after, 1000)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			after = r.ID
			b := cluster.BucketOf(r.ID)
			if b < 0 {
				continue
			}
			for _, j := range r.Jobs {
				if j.Updated.After(since) {
					loads[b].Cost += j.DurationSeconds
				}
				if j.State == "running" {
					loads[b].Busy = true
				}
			}
			if r.DiskUsage != nil {
				loads[b].Cost += 100 * float64(r.DiskUsage.Bytes) / (1 << 30)
			}
		}
		if len(rows) < 1000 {
			return loads, nil
		}
	}
}

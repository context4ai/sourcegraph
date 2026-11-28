package service

import (
	"context"
	"log/slog"
	"time"

	"github.com/context4ai/sourcegraph/internal/gitstore"
)

// StorageSummary is the service's storage across all instances, computed by
// the leader from every repository's latest disk sample and the shared
// volume. Instances only measure the repositories they own; the operations
// page reads this summary from the leader's heartbeat.
type StorageSummary struct {
	// Sum of the repositories' latest samples and their parts.
	RepositoryBytes   int64 `json:"repository_bytes" bson:"repository_bytes"`
	GitBytes          int64 `json:"git_bytes" bson:"git_bytes"`
	GitPendingBytes   int64 `json:"git_pending_bytes" bson:"git_pending_bytes"`
	IndexBytes        int64 `json:"index_bytes" bson:"index_bytes"`
	IndexPendingBytes int64 `json:"index_pending_bytes" bson:"index_pending_bytes"`
	Repositories      int   `json:"repositories" bson:"repositories"`
	// Unsampled counts registered repositories without a disk sample yet.
	Unsampled int `json:"unsampled" bson:"unsampled"`
	// The shared volume as the file system reports it. On network storage
	// the total can be a nominal size far above the allocation.
	VolumeUsedBytes  uint64 `json:"volume_used_bytes" bson:"volume_used_bytes"`
	VolumeTotalBytes uint64 `json:"volume_total_bytes" bson:"volume_total_bytes"`
	// CapacityBytes is the storage allocated to this service (site setting,
	// default 10,000 GiB); CapacitySource is "default" or "settings".
	CapacityBytes  uint64    `json:"capacity_bytes" bson:"capacity_bytes"`
	CapacitySource string    `json:"capacity_source" bson:"capacity_source"`
	ComputedAt     time.Time `json:"computed_at" bson:"computed_at"`
}

// UseStorageCapacity supplies the configured storage allocation and whether it
// was set explicitly (otherwise the default applies).
func (s *Service) UseStorageCapacity(read func() (uint64, bool)) {
	s.storageCapacity = read
	if read == nil {
		gitstore.SetStorageCapacity(nil)
		return
	}
	// Every free-space check (Git writes, indexing) also respects the allocation.
	gitstore.SetStorageCapacity(func() uint64 { c, _ := s.StorageCapacity(); return c })
}

// StorageCapacity is the allocation and its source ("default" or "settings").
func (s *Service) StorageCapacity() (uint64, string) {
	if s.storageCapacity == nil {
		return defaultStorageCapacity, "default"
	}
	bytes, set := s.storageCapacity()
	if bytes == 0 {
		return defaultStorageCapacity, "default"
	}
	if set {
		return bytes, "settings"
	}
	return bytes, "default"
}

// defaultStorageCapacity matches sitesettings.DefaultStorageCapacityGiB.
const defaultStorageCapacity = uint64(10000) << 30

// leads reports whether this instance computes cluster-wide values: the
// leader, or a single instance without coordination.
func (s *Service) leads() bool {
	if s.authority == nil {
		return true
	}
	l, ok := s.authority.(leaderAware)
	return ok && l.IsLeader()
}

// refreshStorageSummary recomputes the summary on the leader. A failed read
// keeps the previous summary.
func (s *Service) refreshStorageSummary(ctx context.Context) {
	if !s.leads() {
		s.storageSummary.Store(nil)
		return
	}
	sum := StorageSummary{ComputedAt: time.Now().UTC()}
	after := ""
	for {
		rows, err := s.DB.List(ctx, after, 1000)
		if err != nil {
			slog.Warn("storage summary skipped", "error", err)
			return
		}
		for _, r := range rows {
			after = r.ID
			if r.Deleted {
				continue
			}
			sum.Repositories++
			d := r.DiskUsage
			if d == nil || d.StorageID != s.storageID() {
				sum.Unsampled++
				continue
			}
			sum.RepositoryBytes += d.Bytes
			sum.GitBytes += d.GitBytes
			sum.GitPendingBytes += d.GitPendingBytes
			sum.IndexBytes += d.IndexBytes
			sum.IndexPendingBytes += d.IndexPendingBytes
		}
		if len(rows) < 1000 {
			break
		}
	}
	if total, _, used, err := gitstore.VolumeSpace(s.gitRoot()); err == nil {
		sum.VolumeTotalBytes, sum.VolumeUsedBytes = total, used
	}
	sum.CapacityBytes, sum.CapacitySource = s.StorageCapacity()
	s.storageSummary.Store(&sum)
}

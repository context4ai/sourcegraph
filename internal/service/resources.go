package service

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Host and API-process utilization have different denominators. The process
// value counts one fully used CPU as 100%; it excludes the Zoekt child service.
type ResourceSample struct {
	SampledAt         time.Time `json:"sampled_at" bson:"sampled_at"`
	IntervalSeconds   float64   `json:"interval_seconds" bson:"interval_seconds"`
	LogicalCPUs       int       `json:"logical_cpus" bson:"logical_cpus"`
	HostCPUPercent    *float64  `json:"host_cpu_percent" bson:"host_cpu_percent"`
	ProcessCPUPercent *float64  `json:"process_cpu_percent" bson:"process_cpu_percent"`
	ProcessRSSBytes   *uint64   `json:"process_rss_bytes" bson:"process_rss_bytes"`
	// CPULimit is the CPUs this process may use (GOMAXPROCS, set from the
	// container limit); ProcessCPUPercent / CPULimit is the container's use.
	CPULimit int `json:"cpu_limit" bson:"cpu_limit"`
	// Container memory (cgroup) use and limit; absent outside a container.
	MemoryUsedBytes  *uint64 `json:"memory_used_bytes,omitempty" bson:"memory_used_bytes,omitempty"`
	MemoryLimitBytes *uint64 `json:"memory_limit_bytes,omitempty" bson:"memory_limit_bytes,omitempty"`
	// MemorySource is "container" when MemoryUsedBytes is the container's
	// working set (cgroup), "process" when only this service process's RSS
	// could be read (child processes not included).
	MemorySource string `json:"memory_source,omitempty" bson:"memory_source,omitempty"`
}

// cgroupMemory reads the container's memory working set and limit.
func cgroupMemory() (used, limit *uint64) {
	self, _ := os.ReadFile("/proc/self/cgroup")
	return cgroupMemoryAt("/sys/fs/cgroup", string(self))
}

// cgroupMemoryAt finds this process's own memory cgroup (cgroup v2, else v1)
// under root: the path from /proc/self/cgroup when the host hierarchy is
// mounted, else the mount itself (cgroup namespace). The working set excludes
// inactive page cache, as container metrics do. A cgroup without a finite limit
// may be a node's root and is not reported.
func cgroupMemoryAt(root, self string) (used, limit *uint64) {
	read := func(path string) *uint64 {
		b, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
		if err != nil || n == 0 || n >= 1<<60 {
			return nil // "max" or an unlimited sentinel
		}
		return &n
	}
	stat := func(path, key string) uint64 {
		b, _ := os.ReadFile(path)
		for _, line := range strings.Split(string(b), "\n") {
			if f := strings.Fields(line); len(f) == 2 && f[0] == key {
				n, _ := strconv.ParseUint(f[1], 10, 64)
				return n
			}
		}
		return 0
	}
	var v2, v1 string
	for _, line := range strings.Split(self, "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) != 3 {
			continue
		}
		if parts[0] == "0" && parts[1] == "" {
			v2 = parts[2]
		}
		for _, c := range strings.Split(parts[1], ",") {
			if c == "memory" {
				v1 = parts[2]
			}
		}
	}
	type layout struct{ dir, usage, max, stat, inactive string }
	var tries []layout
	for _, d := range []string{filepath.Join(root, v2), root} {
		tries = append(tries, layout{d, "memory.current", "memory.max", "memory.stat", "inactive_file"})
	}
	for _, d := range []string{filepath.Join(root, "memory", v1), filepath.Join(root, "memory")} {
		tries = append(tries, layout{d, "memory.usage_in_bytes", "memory.limit_in_bytes", "memory.stat", "total_inactive_file"})
	}
	hostView := (v2 != "" && v2 != "/") || (v1 != "" && v1 != "/")
	for _, l := range tries {
		u := read(filepath.Join(l.dir, l.usage))
		if u == nil {
			continue
		}
		// The host hierarchy's root is the whole node, not this container.
		if hostView && (l.dir == root || l.dir == filepath.Join(root, "memory")) {
			continue
		}
		if inactive := stat(filepath.Join(l.dir, l.stat), l.inactive); inactive < *u {
			*u -= inactive
		}
		// Some platforms enforce the limit on a parent cgroup and leave this
		// one unlimited ("max"): look upward, staying inside root.
		var m *uint64
		for dir := l.dir; m == nil; dir = filepath.Dir(dir) {
			m = read(filepath.Join(dir, l.max))
			if dir == root || !strings.HasPrefix(dir, root) || filepath.Dir(dir) == dir {
				break
			}
		}
		return u, m
	}
	return nil, nil
}

// Resource samples are immutable once published. Each external snapshot gets
// independent optional values so a caller cannot change a cached measurement.
func copyResources(sample ResourceSample) ResourceSample {
	if sample.HostCPUPercent != nil {
		v := *sample.HostCPUPercent
		sample.HostCPUPercent = &v
	}
	if sample.ProcessCPUPercent != nil {
		v := *sample.ProcessCPUPercent
		sample.ProcessCPUPercent = &v
	}
	if sample.ProcessRSSBytes != nil {
		v := *sample.ProcessRSSBytes
		sample.ProcessRSSBytes = &v
	}
	for _, p := range []**uint64{&sample.MemoryUsedBytes, &sample.MemoryLimitBytes} {
		if *p != nil {
			v := **p
			*p = &v
		}
	}
	return sample
}

type cpuCounter struct {
	total, idle uint64
	valid       bool
}

func parseHostCPU(data string) cpuCounter {
	f := strings.Fields(strings.SplitN(data, "\n", 2)[0])
	if len(f) < 5 || f[0] != "cpu" {
		return cpuCounter{}
	}
	v := cpuCounter{valid: true}
	// guest and guest_nice are already included in user and nice.
	for i := 1; i < len(f) && i <= 8; i++ {
		n, e := strconv.ParseUint(f[i], 10, 64)
		if e != nil {
			return cpuCounter{}
		}
		v.total += n
		if i == 4 || i == 5 {
			v.idle += n
		}
	}
	return v
}
func hostCPU() cpuCounter {
	b, e := os.ReadFile("/proc/stat")
	if e != nil {
		return cpuCounter{}
	}
	return parseHostCPU(string(b))
}
func cpuPercentage(before, after cpuCounter) *float64 {
	if !before.valid || !after.valid || after.total <= before.total || after.idle < before.idle {
		return nil
	}
	total, idle := after.total-before.total, after.idle-before.idle
	if idle > total {
		return nil
	}
	v := 100 * float64(total-idle) / float64(total)
	return &v
}
func processCPU() (float64, bool) {
	var u syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &u) != nil {
		return 0, false
	}
	return float64(u.Utime.Sec+u.Stime.Sec) + float64(u.Utime.Usec+u.Stime.Usec)/1e6, true
}
func linuxProcessRSS() *uint64 {
	b, e := os.ReadFile("/proc/self/status")
	if e != nil {
		return nil
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) == 3 && f[0] == "VmRSS:" && f[2] == "kB" {
			n, e := strconv.ParseUint(f[1], 10, 64)
			if e == nil {
				n *= 1024
				return &n
			}
		}
	}
	return nil
}
func (s *Service) sampleResources(ctx context.Context) {
	previous, host := time.Now(), hostCPU()
	process, valid := processCPU()
	initial := ResourceSample{SampledAt: previous.UTC(), LogicalCPUs: runtime.NumCPU(), CPULimit: runtime.GOMAXPROCS(0), ProcessRSSBytes: platformRSS(ctx)}
	initial.MemoryUsedBytes, initial.MemoryLimitBytes, initial.MemorySource = s.memory(initial.ProcessRSSBytes)
	// Once per start: where memory is read from, to diagnose platforms whose
	// cgroup layout hides the container's usage.
	self, _ := os.ReadFile("/proc/self/cgroup")
	slog.Info("memory_source", "source", initial.MemorySource, "proc_self_cgroup", strings.TrimSpace(string(self)))
	s.metrics.mu.Lock()
	s.metrics.resources = initial
	s.metrics.mu.Unlock()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			newHost := hostCPU()
			hostPercent := platformHostCPU(ctx, host, newHost)
			newProcess, ok := processCPU()
			now := time.Now()
			interval := now.Sub(previous).Seconds()
			sample := ResourceSample{SampledAt: now.UTC(), IntervalSeconds: interval, LogicalCPUs: runtime.NumCPU(), CPULimit: runtime.GOMAXPROCS(0), HostCPUPercent: hostPercent, ProcessRSSBytes: platformRSS(ctx)}
			sample.MemoryUsedBytes, sample.MemoryLimitBytes, sample.MemorySource = s.memory(sample.ProcessRSSBytes)
			if valid && ok && interval > 0 && newProcess >= process {
				v := 100 * (newProcess - process) / interval
				sample.ProcessCPUPercent = &v
			}
			s.metrics.mu.Lock()
			s.metrics.resources = sample
			s.metrics.mu.Unlock()
			previous, host, process, valid = now, newHost, newProcess, ok
		}
	}
}

// memory reports usage against the memory the instance may use: the
// configured MemoryLimitBytes (SOURCEGRAPH_MEMORY_LIMIT_GB, else the platform
// default) wins over the container's cgroup limit. Without a container cgroup
// (a single host) usage is the service process's RSS.
func (s *Service) memory(rss *uint64) (used, limit *uint64, source string) {
	used, limit = cgroupMemory()
	source = "container"
	if s.MemoryLimitBytes > 0 {
		v := s.MemoryLimitBytes
		limit = &v
	}
	if used == nil {
		source = ""
		if rss != nil {
			v := *rss
			used, source = &v, "process"
		}
	}
	return used, limit, source
}

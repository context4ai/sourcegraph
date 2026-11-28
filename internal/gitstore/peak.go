package gitstore

import (
	"context"
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
)

// Peak records the largest resident memory of the child processes a job ran
// (indexer workers and heavy Git commands): they share the container's memory
// with the service, so their peaks bound what an instance needs.
type Peak struct{ bytes atomic.Int64 }

// Bytes is the largest peak noted so far.
func (p *Peak) Bytes() int64 {
	if p == nil {
		return 0
	}
	return p.bytes.Load()
}

type peakKey struct{}

// WithPeak makes commands run with ctx report their peak memory to p.
func WithPeak(ctx context.Context, p *Peak) context.Context {
	return context.WithValue(ctx, peakKey{}, p)
}

// NotePeak records a finished process's peak resident memory (ru_maxrss is in
// KiB on Linux and in bytes on macOS).
func NotePeak(ctx context.Context, state *os.ProcessState) {
	p, _ := ctx.Value(peakKey{}).(*Peak)
	if p == nil || state == nil {
		return
	}
	usage, ok := state.SysUsage().(*syscall.Rusage)
	if !ok {
		return
	}
	n := usage.Maxrss
	if runtime.GOOS != "darwin" {
		n <<= 10
	}
	for {
		old := p.bytes.Load()
		if n <= old || p.bytes.CompareAndSwap(old, n) {
			return
		}
	}
}

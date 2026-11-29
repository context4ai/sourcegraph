// Package appruntime owns the background components shared by production and local development.
package appruntime

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/context4ai/sourcegraph/internal/asynclog"
	"github.com/context4ai/sourcegraph/internal/codesources"
	"github.com/context4ai/sourcegraph/internal/contract"
)

type Backend interface {
	Run(context.Context)
	PublishObservations(context.Context)
}
type Settings interface {
	RunRefresh(context.Context, *slog.Logger)
}

type Options struct {
	// Only a static UI fixture may disable Git/index work. Observations and settings still run.
	DisableRepositoryWorkers bool
}
type Runtime struct {
	Logger *slog.Logger
	cancel context.CancelFunc
	done   chan struct{}
}

// Start always starts telemetry (including resource sampling), settings refresh
// and asynchronous access logging. Backend.Run owns automatic/manual jobs,
// scanning, collection and disk accounting. Stop must precede closing DB/engine.
func Start(parent context.Context, backend Backend, settings Settings, logger *slog.Logger, options Options) *Runtime {
	ctx, cancel := context.WithCancel(parent)
	access, _ := asynclog.New(ctx, logger, 4096)
	r := &Runtime{Logger: access, cancel: cancel, done: make(chan struct{})}
	var workers sync.WaitGroup
	start := func(run func()) { workers.Add(1); go func() { defer workers.Done(); run() }() }
	if source, ok := settings.(interface{ CodeSourceOverride() codesources.Override }); ok {
		codesources.UseSettings(source.CodeSourceOverride)
	}
	if source, ok := settings.(interface{ GitHubProxyEnv() []string }); ok {
		if target, ok := backend.(interface{ UseGitHubProxy(func() []string) }); ok {
			target.UseGitHubProxy(source.GitHubProxyEnv)
		}
	}
	if source, ok := settings.(interface{ StorageCapacity() (uint64, bool) }); ok {
		if target, ok := backend.(interface{ UseStorageCapacity(func() (uint64, bool)) }); ok {
			target.UseStorageCapacity(source.StorageCapacity)
		}
	}
	if source, ok := settings.(interface{ ReaderPrepare() contract.ReaderPrepare }); ok {
		if target, ok := backend.(interface {
			UseReaderPrepare(func() contract.ReaderPrepare)
		}); ok {
			target.UseReaderPrepare(source.ReaderPrepare)
		}
	}
	if source, ok := settings.(interface{ GitTimeoutMinutes() int }); ok {
		if target, ok := backend.(interface{ UseGitTimeoutDefault(func() int) }); ok {
			target.UseGitTimeoutDefault(source.GitTimeoutMinutes)
		}
	}
	start(func() { backend.PublishObservations(ctx) })
	start(func() { settings.RunRefresh(ctx, logger) })
	if !options.DisableRepositoryWorkers {
		start(func() { backend.Run(ctx) })
		if pin, ok := backend.(interface {
			PinCodeHosts(context.Context, *slog.Logger)
		}); ok {
			start(func() { pin.PinCodeHosts(ctx, logger) })
		}
	}
	go func() { workers.Wait(); close(r.done) }()
	return r
}
func (r *Runtime) Stop() { r.cancel(); <-r.done }

// StopBy stops background work, waiting at most until deadline; work still
// running then keeps its leases until they expire and is taken over.
func (r *Runtime) StopBy(deadline time.Time) bool {
	r.cancel()
	select {
	case <-r.done:
		return true
	case <-time.After(time.Until(deadline)):
		return false
	}
}

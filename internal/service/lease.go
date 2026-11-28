package service

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
)

func (s *Service) keepLease(ctx context.Context, cancel context.CancelFunc, name string, job control.Job) {
	maintainLease(ctx, cancel, job.LeaseUntil, s.now, 10*time.Second, func(ctx context.Context) (time.Time, error) {
		next, err := control.RenewLease(ctx, s.DB, name, job, s.now())
		if err != nil {
			// JOB_NOT_FOUND: the record is gone, usually because another worker
			// took over after this lease lapsed and finished (an automatic sync
			// without changes is pruned at once). This worker stops either way.
			slog.Warn("task lease renewal failed", "repo", name, "job_id", job.ID, "kind", job.Kind, "fence", job.Fence, "attempt", job.Attempt, "code", jobFailureCode(err))
		}
		return next, err
	})
}

// maintainLease renews a lease until ctx ends; until is on the lease clock
// (now: the database clock estimate when coordinated), so remaining time is
// measured on that clock, not the local one.
func maintainLease(ctx context.Context, cancel context.CancelFunc, until time.Time, now func() time.Time, interval time.Duration, renew func(context.Context) (time.Time, error)) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	expiry := time.NewTimer(until.Sub(now()))
	defer expiry.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-expiry.C:
			cancel()
			return
		case <-tick.C:
			wait := 5 * time.Second
			if left := until.Sub(now()); left < wait {
				wait = left
			}
			budget, stop := context.WithTimeout(ctx, wait)
			next, err := renew(budget)
			stop()
			if err == nil {
				until = next
				if !expiry.Stop() {
					select {
					case <-expiry.C:
					default:
					}
				}
				expiry.Reset(until.Sub(now()))
				continue
			}
			var ce *contract.Error
			lost := errors.As(err, &ce) && (ce.Code == "STALE_WORKER" || ce.Code == "POLICY_CHANGED" || ce.Code == "JOB_NOT_FOUND" || ce.Code == "REPOSITORY_NOT_FOUND")
			if lost || !now().Before(until) {
				cancel()
				return
			}
		}
	}
}

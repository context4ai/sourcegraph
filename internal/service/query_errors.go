package service

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/context4ai/sourcegraph/internal/identity"
	"github.com/context4ai/sourcegraph/internal/querylog"
	"github.com/context4ai/sourcegraph/internal/stagetime"
)

func (s *Service) logQuery(ctx context.Context, repo, op string, start time.Time, input any, err error) {
	s.QueryLogs.Record(ctx, s.boot, identity.Actor(ctx), repo, op, start, input, err)
}

// slowReadLogsPerMinute bounds slow_query lines per instance, so a slow
// storage period cannot flood the service log; skipped lines are counted in
// the next one.
const slowReadLogsPerMinute = 20

var slowReads struct {
	sync.Mutex
	minute     int64
	logged     int
	suppressed int
}

// noteSlowRead logs a successful read that took at least querylog.SlowQuery
// with its steps. Failures are in the query log, which keeps their steps.
func (s *Service) noteSlowRead(ctx context.Context, repo, op string, start time.Time, err error) {
	now := time.Now()
	// From the start of authentication when the transport timed it.
	elapsed := stagetime.Elapsed(ctx, start, now)
	if err != nil || elapsed < querylog.SlowQuery {
		return
	}
	slowReads.Lock()
	if minute := now.Unix() / 60; minute != slowReads.minute {
		slowReads.minute, slowReads.logged = minute, 0
	}
	if slowReads.logged >= slowReadLogsPerMinute {
		slowReads.suppressed++
		slowReads.Unlock()
		return
	}
	slowReads.logged++
	suppressed := slowReads.suppressed
	slowReads.suppressed = 0
	slowReads.Unlock()
	slog.Warn("slow_query", "op", op, "repo", repo, "ms", elapsed.Milliseconds(), "query_ms", now.Sub(start).Milliseconds(), "stages", stagetime.From(ctx).Snapshot(now), "suppressed_before", suppressed)
}

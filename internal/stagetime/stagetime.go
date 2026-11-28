// Package stagetime attributes a request's elapsed time to the steps it ran,
// so a slow or abandoned query shows where its time went.
package stagetime

import (
	"context"
	"sync"
	"time"
)

// MaxStages bounds the distinct step names kept for one request; later names
// add to "other".
const MaxStages = 16

// Stage is the time spent in one named step. Count is how many times the step
// ran (a batch read repeats per item); Final marks the step the request was in
// when the snapshot was taken: for a canceled request, the step it was
// abandoned in.
type Stage struct {
	Name  string `json:"name" bson:"name"`
	MS    int64  `json:"ms" bson:"ms"`
	Count int    `json:"count" bson:"count"`
	Final bool   `json:"final,omitempty" bson:"final,omitempty"`
}

type stage struct {
	name  string
	d     time.Duration
	count int
	final bool
}

// Timer is safe for concurrent use. A nil Timer ignores every call.
type Timer struct {
	mu      sync.Mutex
	start   time.Time
	current string
	since   time.Time
	stages  []stage
}

// New starts a timer whose first step begins at start.
func New(start time.Time, first string) *Timer {
	return &Timer{start: start, current: first, since: start}
}

type key struct{}

// With returns ctx carrying t.
func With(ctx context.Context, t *Timer) context.Context {
	return context.WithValue(ctx, key{}, t)
}

// Continue enters first on ctx's timer when it has one (the transport started
// timing before the query, e.g. to cover authentication) and otherwise
// starts a timer at start.
func Continue(ctx context.Context, start time.Time, first string) context.Context {
	if t := From(ctx); t != nil {
		t.Enter(first)
		return ctx
	}
	return With(ctx, New(start, first))
}

// From returns the timer in ctx, or nil.
func From(ctx context.Context) *Timer {
	t, _ := ctx.Value(key{}).(*Timer)
	return t
}

// Enter ends the current step of ctx's timer and starts name. Without a timer
// it does nothing.
func Enter(ctx context.Context, name string) {
	From(ctx).Enter(name)
}

func (t *Timer) Enter(name string) {
	if t == nil {
		return
	}
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stages = add(t.stages, t.current, now.Sub(t.since), false)
	t.current, t.since = name, now
}

// Elapsed is the time since the timer started, or 0 for a nil timer.
func (t *Timer) Elapsed(now time.Time) time.Duration {
	if t == nil {
		return 0
	}
	return now.Sub(t.start)
}

// Elapsed is the larger of the time since start and the time on ctx's timer,
// which may have started earlier (before authentication).
func Elapsed(ctx context.Context, start, now time.Time) time.Duration {
	return max(now.Sub(start), From(ctx).Elapsed(now))
}

// add accumulates exact durations; milliseconds are taken only in Snapshot,
// so many sub-millisecond steps do not round to zero.
func add(stages []stage, name string, d time.Duration, final bool) []stage {
	if name == "" {
		return stages
	}
	for i := range stages {
		if stages[i].name == name {
			stages[i].d += d
			stages[i].count++
			stages[i].final = stages[i].final || final
			return stages
		}
	}
	if len(stages) >= MaxStages-1 && name != "other" {
		return add(stages, "other", d, final)
	}
	return append(stages, stage{name: name, d: d, count: 1, final: final})
}

// Snapshot returns the steps so far in first-run order, with the current step
// counted up to now and marked final.
func (t *Timer) Snapshot(now time.Time) []Stage {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	stages := add(append([]stage(nil), t.stages...), t.current, now.Sub(t.since), true)
	t.mu.Unlock()
	out := make([]Stage, len(stages))
	for i, s := range stages {
		out[i] = Stage{Name: s.name, MS: s.d.Milliseconds(), Count: s.count, Final: s.final}
	}
	return out
}

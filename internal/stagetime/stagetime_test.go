package stagetime

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestTimerAttributesStepsAndFinalStep(t *testing.T) {
	start := time.Now().Add(-30 * time.Millisecond)
	tm := New(start, "lock_wait")
	ctx := With(context.Background(), tm)
	Enter(ctx, "git_open")
	Enter(ctx, "git_read")
	Enter(ctx, "git_open")
	got := tm.Snapshot(time.Now())
	if len(got) != 3 || got[0].Name != "lock_wait" || got[1].Name != "git_open" || got[2].Name != "git_read" {
		t.Fatalf("stages %+v", got)
	}
	if got[0].MS < 30 || got[0].Count != 1 || got[0].Final {
		t.Fatalf("first step %+v", got[0])
	}
	if got[1].Count != 2 || !got[1].Final || got[2].Final {
		t.Fatalf("repeated and open steps %+v", got)
	}
	// A snapshot does not end the running step.
	if again := tm.Snapshot(time.Now()); again[1].Count != 2 {
		t.Fatalf("snapshot changed the timer: %+v", again)
	}
}

func TestTimerWithoutContextTimerIsNoop(t *testing.T) {
	Enter(context.Background(), "git_open")
	var tm *Timer
	tm.Enter("x")
	if tm.Snapshot(time.Now()) != nil {
		t.Fatal("nil timer returned stages")
	}
}

func TestTimerBoundsNamesAndIsConcurrent(t *testing.T) {
	tm := New(time.Now(), "a")
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tm.Enter(string(rune('a' + i%40)))
		}(i)
	}
	wg.Wait()
	got := tm.Snapshot(time.Now())
	if len(got) > MaxStages {
		t.Fatalf("%d stages kept", len(got))
	}
	total := 0
	for _, s := range got {
		total += s.Count
	}
	if total != 65 {
		t.Fatalf("counted %d steps, want 65", total)
	}
}

func TestShortStepsAccumulateExactly(t *testing.T) {
	tm := New(time.Now(), "a")
	tm.mu.Lock()
	for i := 0; i < 10; i++ {
		tm.stages = add(tm.stages, "git_read", 700*time.Microsecond, false)
	}
	tm.mu.Unlock()
	for _, s := range tm.Snapshot(time.Now()) {
		if s.Name == "git_read" && (s.MS != 7 || s.Count != 10) {
			t.Fatalf("%+v", s)
		}
	}
}

func TestElapsedIncludesTheEarlierTimer(t *testing.T) {
	now := time.Now()
	ctx := With(context.Background(), New(now.Add(-3*time.Second), "auth"))
	if d := Elapsed(ctx, now.Add(-10*time.Millisecond), now); d != 3*time.Second {
		t.Fatalf("elapsed %v", d)
	}
	if d := Elapsed(context.Background(), now.Add(-10*time.Millisecond), now); d != 10*time.Millisecond {
		t.Fatalf("without timer %v", d)
	}
}

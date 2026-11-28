package service

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The lease deadline is on the database clock: a skewed local clock neither
// cancels early nor late.
func TestMaintainLeaseUsesLeaseClock(t *testing.T) {
	skewed := func() time.Time { return time.Now().Add(time.Hour) }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	maintainLease(ctx, cancel, skewed().Add(300*time.Millisecond), skewed, 50*time.Millisecond, func(context.Context) (time.Time, error) {
		return time.Time{}, errors.New("database unreachable")
	})
	if d := time.Since(start); d < 250*time.Millisecond || d > 2*time.Second {
		t.Fatalf("lease ended after %v, want about 300ms", d)
	}
}

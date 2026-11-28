package service

import (
	"context"
	"testing"

	"github.com/context4ai/sourcegraph/internal/identity"
)

func TestLimitSyncInterval(t *testing.T) {
	user := identity.WithActor(context.Background(), "u1")
	admin := identity.WithAdmin(user)
	for _, c := range []struct {
		ctx              context.Context
		minutes, current int
		want             int
		warn             bool
	}{
		{user, 10, 0, 30, true},   // user registering: raised, with a warning
		{user, 10, 60, 30, true},  // user shortening: raised
		{user, 10, 10, 10, false}, // existing shorter interval left unchanged
		{user, 60, 10, 60, false}, // 30 minutes or more: as requested
		{admin, 1, 180, 1, false}, // administrators may go lower
	} {
		m := c.minutes
		w := LimitSyncInterval(c.ctx, &m, c.current)
		if m != c.want || (len(w) > 0) != c.warn {
			t.Errorf("%d (current %d): got %d %v", c.minutes, c.current, m, w)
		}
	}
}

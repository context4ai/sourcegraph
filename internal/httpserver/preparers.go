package httpserver

import (
	"context"
	"time"

	"github.com/context4ai/sourcegraph/internal/identity"
	"github.com/context4ai/sourcegraph/internal/service"
)

// preparerCache decides whether a personal token's MCP session lists prepare.
// Stateless MCP asks on every request; the answer is one indexed query, read
// each time so manager changes apply on every instance at once. Errors fail
// closed to the read-only tool set.
type preparerCache struct{}

func (c *preparerCache) allowed(ctx context.Context, s *service.Service) bool {
	if identity.TokenOwnerAdmin(ctx) {
		return true
	}
	user := identity.UserID(ctx)
	if user == "" || s == nil {
		return false
	}
	lookup, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	allowed, err := s.ManagesAnyRepository(lookup, user)
	return err == nil && allowed
}

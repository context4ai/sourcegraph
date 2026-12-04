package httpserver

import (
	"context"
	"errors"
	"net/http"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/sso"
)

// retrievalRoute reports the requests whose authentication may be reused for
// up to a minute (see sso.AuthorizeAPIKeyForQuery): search, read and browse.
// Website pages, management routes and the API's writes check live.
func retrievalRoute(r *http.Request) bool {
	if r.Method == "GET" {
		switch r.URL.Path {
		case Prefix + "/v1/repo/plugins", Prefix + "/v1/capabilities", Prefix + "/v1/code-sources", Prefix + "/v1/repos", Prefix + "/v1/tags", Prefix + "/v1/repo/catalog", Prefix + "/v1/tag/list", Prefix + "/v1/repo/availability", Prefix + "/v1/repo/refs", Prefix + "/v1/repo/commits":
			return true
		}
	}
	if r.Method == "POST" {
		switch r.URL.Path {
		case Prefix + "/api/search", Prefix + "/v1/repo/resolve", Prefix + "/v1/repo/read", Prefix + "/v1/repo/list", Prefix + "/v1/repo/diff", Prefix + "/v1/repo/blob", Prefix + "/v1/repo/blobs", Prefix + "/v1/repo/scope-availability", Prefix + "/v1/repo/directories":
			return true
		}
	}
	return false
}

type recheckKey struct{}

func withRecheck(ctx context.Context, f func(context.Context) (context.Context, error)) context.Context {
	return context.WithValue(ctx, recheckKey{}, f)
}

// recheck confirms a reused authentication against storage before an action
// that changes something and returns ctx with the identity from that lookup;
// without a reused authentication (live or service) ctx is returned as is.
func recheck(ctx context.Context) (context.Context, error) {
	f, _ := ctx.Value(recheckKey{}).(func(context.Context) (context.Context, error))
	if f == nil {
		return ctx, nil
	}
	next, err := f(ctx)
	if errors.Is(err, sso.ErrNotFound) {
		return ctx, contract.Fail("AUTHENTICATION_REQUIRED", "The token is no longer valid.", 401)
	}
	if err != nil {
		return ctx, contract.Fail("AUTH_STORAGE_UNAVAILABLE", "Authentication storage is unavailable; retry.", 503)
	}
	return next, nil
}

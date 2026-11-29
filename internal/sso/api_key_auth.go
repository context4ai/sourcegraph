package sso

import (
	"context"
	"net/http"
	"time"
)

type APIKeyLookup interface {
	FindAPIKey(context.Context, string) (APIKey, error)
}

// AuthorizeAPIKey authenticates an enabled user. The key acts as its owner:
// it reads and manages what the owner may, including site administration
// while the owner is an administrator.
// It looks the token up on every request, so deletion, disablement and role
// changes apply at once; retrieval requests use AuthorizeAPIKeyForQuery,
// which may reuse a recent lookup. Authentication never writes last-use
// timestamps into the query path.
func (h *Handler) AuthorizeAPIKey(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	raw, ok := bearerAPIKey(r)
	if !ok {
		fail(w, 401, "AUTHENTICATION_REQUIRED")
		return r, false
	}
	g, err := h.confirmAPIKey(r.Context(), digest(raw))
	if err != nil {
		h.authError(w, err)
		return r, false
	}
	return r.WithContext(apiKeyIdentity(r.Context(), g.user, g.key)), true
}

// tokenSession resolves a personal API token to its enabled owner, with the
// owner's current role, for routes that accept a browser session. Those are
// account, settings and management routes: a read-only token is refused
// (ErrTokenReadOnly).
func (h *Handler) tokenSession(r *http.Request) (Session, User, error) {
	raw, ok := bearerAPIKey(r)
	if !ok {
		return Session{}, User{}, ErrNotFound
	}
	g, err := h.confirmAPIKey(r.Context(), digest(raw))
	if err != nil {
		return Session{}, g.user, err
	}
	if g.key.ReadOnly {
		return Session{}, g.user, ErrTokenReadOnly
	}
	expires := time.Time{}
	if g.key.Expires != nil {
		expires = *g.key.Expires
	}
	return Session{ID: "api-key:" + g.key.ID, UserID: g.user.ID, Expires: expires, Token: true, Scoped: g.key.Scope().Restricts()}, g.user, nil
}

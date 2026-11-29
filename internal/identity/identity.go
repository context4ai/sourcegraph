// Package identity carries an authenticated audit actor, never caller headers.
package identity

import (
	"context"
	"strings"
)

type actorKey struct{}

func WithActor(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, actorKey{}, actor)
}
func Actor(ctx context.Context) string {
	if actor, ok := ctx.Value(actorKey{}).(string); ok && actor != "" {
		return actor
	}
	return "pilot" // Existing machine-token receipts retain their namespace.
}

type anonymousKey struct{}

func WithAnonymous(ctx context.Context, actor string) context.Context {
	return context.WithValue(WithActor(ctx, actor), anonymousKey{}, true)
}
func IsAnonymous(ctx context.Context) bool {
	value, _ := ctx.Value(anonymousKey{}).(bool)
	return value
}

// UserID is derived exclusively from an authenticated server-side actor.
func UserID(ctx context.Context) string { return ActorUserID(Actor(ctx)) }

// ActorUserID is the user an actor string names ("sso:<user>" or
// "api-key:<user>:<key>"), empty for the service credential and anonymous callers.
func ActorUserID(actor string) string {
	if strings.HasPrefix(actor, "sso:") {
		return strings.TrimPrefix(actor, "sso:")
	}
	if parts := strings.Split(actor, ":"); len(parts) == 3 && parts[0] == "api-key" {
		return parts[1]
	}
	return ""
}

type adminKey struct{}

// WithAdmin records that the authenticated caller holds site-wide management
// authority: an administrator session or the deployment service credential.
func WithAdmin(ctx context.Context) context.Context {
	return context.WithValue(ctx, adminKey{}, true)
}

// WithoutAdmin removes the administrator markers (WithAdmin and
// WithTokenOwnerAdmin), for an identity rebuilt from a fresh lookup.
func WithoutAdmin(ctx context.Context) context.Context {
	return context.WithValue(context.WithValue(ctx, adminKey{}, false), ownerAdminKey{}, false)
}
func IsAdmin(ctx context.Context) bool {
	value, _ := ctx.Value(adminKey{}).(bool)
	return value
}

// ReadsAllRepositories reports whether repository visibility does not narrow
// the caller: an administrator session, the deployment credential, or
// background work that carries no request identity. Every HTTP request is
// anonymous, a session or a personal token by the time it reaches the service,
// so an empty actor never comes from a caller.
func ReadsAllRepositories(ctx context.Context) bool {
	if sc, ok := TokenScope(ctx); ok && sc.Restricts() {
		return false
	}
	if IsAdmin(ctx) {
		return true
	}
	actor, _ := ctx.Value(actorKey{}).(string)
	return actor == "" && !IsAnonymous(ctx)
}

type ownerAdminKey struct{}

// WithTokenOwnerAdmin records that a personal token's owner is currently an
// administrator. A token acts as its owner, so such a token is also marked with
// WithAdmin and administers the site like the owner's session; this marker lets
// checks tell a token-held admin right from a browser session.
func WithTokenOwnerAdmin(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownerAdminKey{}, true)
}
func TokenOwnerAdmin(ctx context.Context) bool {
	value, _ := ctx.Value(ownerAdminKey{}).(bool)
	return value
}

type scopeKey struct{}

// Scope narrows what a personal token can list, read and manage, after its
// owner's own visibility. The zero value (all tags, public included) does not
// narrow anything, which is how tokens created before scopes behave.
type Scope struct {
	// Tags: empty means every repository; otherwise only repositories carrying
	// at least one of them (compared without case).
	Tags []string
	// ExcludePublic drops public repositories.
	ExcludePublic bool
}

// Restricts reports whether the scope narrows anything.
func (s Scope) Restricts() bool { return len(s.Tags) > 0 || s.ExcludePublic }

// Allows reports whether a repository with this visibility and these tags is in scope.
func (s Scope) Allows(public bool, tags []string) bool {
	if s.ExcludePublic && public {
		return false
	}
	if len(s.Tags) == 0 {
		return true
	}
	for _, want := range s.Tags {
		for _, have := range tags {
			if strings.EqualFold(want, have) {
				return true
			}
		}
	}
	return false
}

// WithScope records the scope of the personal token that authenticated the request.
func WithScope(ctx context.Context, s Scope) context.Context {
	return context.WithValue(ctx, scopeKey{}, s)
}

// TokenScope returns the request's token scope, if a personal token carries one.
func TokenScope(ctx context.Context) (Scope, bool) {
	s, ok := ctx.Value(scopeKey{}).(Scope)
	return s, ok
}

type readOnlyKey struct{}

// WithReadOnlyToken records whether the personal token that authenticated the
// request is read-only (a temporary command-line token): it may retrieve and
// prepare content, nothing else.
func WithReadOnlyToken(ctx context.Context, readOnly bool) context.Context {
	return context.WithValue(ctx, readOnlyKey{}, readOnly)
}

func ReadOnlyToken(ctx context.Context) bool {
	value, _ := ctx.Value(readOnlyKey{}).(bool)
	return value
}

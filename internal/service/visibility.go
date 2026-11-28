package service

import (
	"strings"

	"context"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
)

// visible reports whether the caller may list, search and read r. A public
// repository (public_read true or unset) is visible to
// everyone. A non-public one
// is visible to every signed-in user and every valid personal token, plus the
// deployment credential; anonymous callers never see it. Managing a
// repository is a separate permission (managers and site administrators).
//
// A personal token's scope (tags, public repositories) narrows this further,
// also for administrators' tokens.
func visible(ctx context.Context, r control.Repository) bool {
	if sc, ok := identity.TokenScope(ctx); ok && !sc.Allows(r.AllowsAnonymous(), r.Tags) {
		return false
	}
	if r.AllowsAnonymous() || identity.ReadsAllRepositories(ctx) {
		return true
	}
	return identity.UserID(ctx) != "" && !identity.IsAnonymous(ctx)
}

// Fill a visible page, rather than making hidden rows truncate pagination.
func (s *Service) catalogRows(ctx context.Context, after string) ([]control.Repository, error) {
	if identity.ReadsAllRepositories(ctx) {
		return s.DB.List(ctx, after, 100)
	}
	out := []control.Repository{}
	for {
		rows, err := s.DB.List(ctx, after, 100)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if visible(ctx, r) {
				out = append(out, r)
				if len(out) == 100 {
					return out, nil
				}
			}
		}
		if len(rows) < 100 {
			return out, nil
		}
		after = rows[len(rows)-1].ID
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
}

// Site statistics must not disclose names of repositories the caller cannot
// see, nor whether a guessed name is registered. Callers that do not read every
// repository keep only rows of registered repositories they can see, plus the
// "_overflow" aggregate; anonymous callers get no per-repository rows.
func (s *Service) StatisticsFor(ctx context.Context) any { return s.StatisticsWindowFor(ctx, 0) }

// StatisticsWindowFor returns statistics of all instances over the last
// `minutes` (15 minutes to 31 days) from the shared store; 0, or an
// unavailable store, returns this process's own 24-hour minute buckets.
func (s *Service) StatisticsWindowFor(ctx context.Context, minutes int) any {
	result := s.Statistics().(map[string]any)
	result["granularity_seconds"] = 60
	if minutes > 0 {
		if buckets, step, ok := s.sharedBuckets(ctx, minutes); ok {
			result["buckets"] = buckets
			result["granularity_seconds"] = step
			result["window_minutes"] = minutes
			result["scope"] = "all instances search/read/read_many and remote reads (diff_metadata/blob/blobs/scope_availability/directories); minute buckets up to 24 hours, hour buckets beyond; P95 is a histogram upper bound"
		}
	}
	if identity.ReadsAllRepositories(ctx) {
		return result
	}
	shown := map[string]bool{}
	if !identity.IsAnonymous(ctx) {
		shown = s.visibleNames(ctx)
		shown["_overflow"] = true
	}
	buckets := result["buckets"].([]Bucket)
	for i := range buckets {
		for name := range buckets[i].ByRepo {
			if !shown[name] {
				delete(buckets[i].ByRepo, name)
			}
		}
	}
	result["buckets"] = buckets
	return result
}

// visibleNames returns the registered repositories the caller can see, or an
// empty set when the registry cannot be read completely.
func (s *Service) visibleNames(ctx context.Context) map[string]bool {
	names := map[string]bool{}
	err := s.eachRepository(ctx, func(r control.Repository) error {
		if visible(ctx, r) {
			names[r.Name] = true
		}
		return nil
	})
	if err != nil {
		return map[string]bool{}
	}
	return names
}

// hidden explains why a registered repository is not visible to the caller.
func (s *Service) hidden(ctx context.Context, r control.Repository) error {
	base := strings.TrimSuffix(siteURL(ctx), "/")
	if sc, ok := identity.TokenScope(ctx); ok && !sc.Allows(r.AllowsAnonymous(), r.Tags) {
		return contract.OutsideTokenScope(r.Name, base+"/user-settings#tokens")
	}
	managers := r.EffectiveManagers()
	if len(managers) > maxNamedManagers {
		managers = managers[:maxNamedManagers]
	}
	var names []string
	if s.ManagerNames != nil && len(managers) > 0 {
		names = s.ManagerNames(ctx, managers)
	}
	return contract.SignInRequired(r.Name, base+"/connect", names)
}

// maxNamedManagers bounds the managers named to a caller who cannot see a repository.
const maxNamedManagers = 5

type siteURLKey struct{}

// WithSiteURL records the external address of the site the request came in
// on (origin plus base path), for links in messages.
func WithSiteURL(ctx context.Context, url string) context.Context {
	return context.WithValue(ctx, siteURLKey{}, url)
}

func siteURL(ctx context.Context) string {
	url, _ := ctx.Value(siteURLKey{}).(string)
	return url
}

package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/context4ai/sourcegraph/internal/codesources"
	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
	"github.com/context4ai/sourcegraph/internal/publicsite"
	"github.com/context4ai/sourcegraph/internal/service"
	"github.com/context4ai/sourcegraph/internal/sitesettings"
	"github.com/context4ai/sourcegraph/internal/sso"
)

// repositoryManagementRoute lists the ?repo= management routes a repository
// manager may use on that repository. The site-wide routes stay admin-only.
func repositoryManagementRoute(path string) bool {
	switch path {
	case Prefix + "/api/admin/v1/repo", Prefix + "/api/admin/v1/repo/preview", Prefix + "/api/admin/v1/repo/prepare",
		Prefix + "/api/admin/v1/repo/commit-options", Prefix + "/api/admin/v1/repo/index/preview", Prefix + "/api/admin/v1/repo/index",
		Prefix + "/api/admin/v1/repo/cleanup/preview", Prefix + "/api/admin/v1/repo/cleanup",
		Prefix + "/api/admin/v1/repo/delete/preview", Prefix + "/api/admin/v1/repo/delete",
		Prefix + "/api/admin/v1/repo/jobs/cancel", Prefix + "/api/admin/v1/repo/purge", Prefix + "/api/admin/v1/repo/managers", resumeUpdatesPath, repoQueryErrorsPath:
		return true
	}
	return false
}

// registrationRoute covers registering and its preceding access check.
func registrationRoute(r *http.Request) bool {
	return r.Method == "POST" && (r.URL.Path == Prefix+"/api/admin/v1/repos" || r.URL.Path == Prefix+"/api/admin/v1/repos/access-check")
}

// delegatedRoute is opened to signed-in users at the gate; the handler then
// requires site management, repository management or the registration setting.
func delegatedRoute(r *http.Request) bool {
	return registrationRoute(r) || (repositoryManagementRoute(r.URL.Path) && !publicRead(r))
}

// authorizeDelegated runs after authentication. Site administrators and the
// deployment credential pass; others need the setting (registration) or to be
// a manager of the target repository.
func authorizeDelegated(ctx context.Context, r *http.Request, s *service.Service, settings *sitesettings.Service, repo string) error {
	// A scoped token manages only repositories in its scope, also an administrator's.
	if sc, ok := identity.TokenScope(ctx); ok && sc.Restricts() && !registrationRoute(r) && repo != "" {
		if _, err := s.Repo(ctx, repo); err != nil {
			return err
		}
	}
	if identity.IsAdmin(ctx) {
		return nil
	}
	if r.URL.Path == Prefix+"/api/admin/v1/repo/prepare" {
		// Ordinary readers may reach the route for kind=content (the
		// handler checks the kind); everyone else needs AuthorizePrepare.
		_, err := s.PrepareAccess(ctx, repo, true)
		return err
	}
	user := identity.UserID(ctx)
	if registrationRoute(r) {
		if user != "" && settings.AllowUserRepositories() {
			return nil
		}
		return contract.Fail("REGISTRATION_DISABLED", "Only administrators can register repositories on this site.", 403)
	}
	row, err := s.Repo(ctx, repo)
	if err != nil {
		return err
	}
	if !row.IsManager(user) {
		return contract.Fail("REPOSITORY_MANAGEMENT_DENIED", "Only this repository's managers or a site administrator can manage it.", 403)
	}
	return nil
}

// registrationConflict is the 409 for a taken name, with its registrant.
type registrationConflict struct {
	contract.ErrorResponse
	Creator *sso.Person `json:"creator"`
}

// registrationAccessFailure tells the caller where to bind a code-source token
// when the repository cannot be fetched with the tokens a registration would use.
type registrationAccessFailure struct {
	contract.ErrorResponse
	CodeProvider string `json:"code_provider"`
	SettingsURL  string `json:"settings_url"`
	Guidance     string `json:"guidance"`
}

// accessFailure returns guidance for credential failures of the access check, or nil.
func accessFailure(r *http.Request, browserAuth *sso.Handler, err error, name, provider string) *registrationAccessFailure {
	var ce *contract.Error
	if !errors.As(err, &ce) {
		return nil
	}
	switch ce.Code {
	case "GIT_CREDENTIAL_UNAVAILABLE", "GIT_AUTH_FAILED", "GIT_ACCESS_DENIED", "GIT_REPOSITORY_UNAVAILABLE":
	default:
		return nil
	}
	if provider == "" {
		provider = service.DefaultCodeProvider
	}
	source, _ := codesources.Lookup(provider)
	site := ""
	if browserAuth != nil {
		site = browserAuth.SiteURL(r)
	}
	origin := strings.TrimSuffix(site, publicsite.Base(r))
	out := &registrationAccessFailure{CodeProvider: provider}
	// Without a personal identity (the service credential) only the global token applies.
	if identity.UserID(r.Context()) == "" {
		out.SettingsURL = origin + publicsite.External(r, Prefix+"/settings") + "#code-source-tokens"
		out.Guidance = fmt.Sprintf("%s cannot be fetched with the global %s token. A site administrator should set a global access token that can read it at %s, then register again. Nothing was registered.", name, source.Name, out.SettingsURL)
	} else {
		out.SettingsURL = origin + publicsite.External(r, Prefix+"/user-settings") + "#code-source-tokens"
		out.Guidance = fmt.Sprintf("%s cannot be fetched with your %s token or the global one. Bind a personal access token that can read it at %s, then register again. Nothing was registered.", name, source.Name, out.SettingsURL)
	}
	return out
}

// repositoryView adds who created and manages a repository, and whether the
// caller may manage it. People are shown to signed-in callers only.
type repositoryView struct {
	control.Repository
	CanManage bool         `json:"can_manage"`
	Creator   *sso.Person  `json:"creator,omitempty"`
	Managers  []sso.Person `json:"managers,omitempty"`
	// Warnings: the request succeeded with an adjusted value.
	Warnings []service.Warning `json:"warnings,omitempty"`
	// Sync: how the repository is kept up to date (signed-in callers).
	Sync *service.SyncSummary `json:"sync,omitempty"`
	// ReaderSnapshots: versions ordinary readers prepared, their share and
	// latest release.
	ReaderSnapshots *service.ReaderSnapshots `json:"reader_snapshots,omitempty"`
	// PrepareAudit and Requesters (people by user ID, for jobs' requested_by
	// and the audit) are shown to managers and administrators.
	PrepareAudit []control.PrepareAudit `json:"prepare_audit,omitempty"`
	Requesters   map[string]sso.Person  `json:"requesters,omitempty"`
}

// syncSummary, readerSnapshots and prepareAudit are set by the runtime from
// the service.
var (
	syncSummary     func(context.Context, control.Repository) service.SyncSummary
	readerSnapshots func(control.Repository) service.ReaderSnapshots
	prepareAudit    func(context.Context, string) []control.PrepareAudit
)

func viewRepository(ctx context.Context, row control.Repository, auth *sso.Handler) repositoryView {
	user := identity.UserID(ctx)
	view := repositoryView{Repository: row, CanManage: identity.IsAdmin(ctx) || row.IsManager(user)}
	if readerSnapshots != nil {
		summary := readerSnapshots(row)
		view.ReaderSnapshots = &summary
	}
	if view.CanManage && prepareAudit != nil {
		view.PrepareAudit = prepareAudit(ctx, row.Name)
	}
	if auth == nil || (user == "" && !identity.IsAdmin(ctx)) {
		return view
	}
	if view.CanManage {
		var ids []string
		seen := map[string]bool{}
		note := func(actor string) {
			if id := identity.ActorUserID(actor); id != "" && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		for _, j := range row.Jobs {
			note(j.RequestedBy)
		}
		for _, a := range view.PrepareAudit {
			note(a.Actor)
		}
		if len(ids) > 0 {
			view.Requesters = map[string]sso.Person{}
			for i, p := range auth.People(ctx, ids) {
				view.Requesters[ids[i]] = p
			}
		}
	}
	if syncSummary != nil {
		summary := syncSummary(ctx, row)
		view.Sync = &summary
	}
	if row.CreatorID != "" {
		creator := auth.People(ctx, []string{row.CreatorID})[0]
		view.Creator = &creator
	}
	view.Managers = auth.People(ctx, row.EffectiveManagers())
	return view
}

// catalogRow adds a repository's managers to the catalog for signed-in callers,
// so the list can be filtered by who manages a repository.
type catalogRow struct {
	service.Summary
	Managers []sso.Person `json:"managers,omitempty"`
	// CanManage: the caller may change settings and run maintenance.
	CanManage bool `json:"can_manage"`
}

// catalogPageSize is the number of repositories in one catalog page.
const catalogPageSize = 100

// repoCatalog is one page of GET /v1/repo/catalog: Items as in GET /v1/repos,
// and NextAfter, the cursor of the next page ("" on the last page).
type repoCatalog struct {
	Items     any    `json:"items"`
	NextAfter string `json:"next_after"`
}

type tagList struct {
	Items []service.TagCount `json:"items"`
}

func catalogPage(ctx context.Context, rows []service.Summary, auth *sso.Handler) repoCatalog {
	page := repoCatalog{Items: viewCatalog(ctx, rows, auth)}
	if len(rows) == catalogPageSize {
		page.NextAfter = rows[len(rows)-1].ID
	}
	return page
}

func viewCatalog(ctx context.Context, rows []service.Summary, auth *sso.Handler) any {
	if auth == nil || (identity.UserID(ctx) == "" && !identity.IsAdmin(ctx)) {
		return rows
	}
	people := map[string]sso.Person{}
	out := make([]catalogRow, 0, len(rows))
	for _, row := range rows {
		view := catalogRow{Summary: row, CanManage: identity.IsAdmin(ctx)}
		for _, id := range row.ManagerIDs {
			if id == identity.UserID(ctx) {
				view.CanManage = true
			}
		}
		for _, id := range row.ManagerIDs {
			p, ok := people[id]
			if !ok {
				p = auth.People(ctx, []string{id})[0]
				people[id] = p
			}
			view.Managers = append(view.Managers, p)
		}
		out = append(out, view)
	}
	return out
}

// readerPrepareOn reports whether ordinary readers may prepare content.
func readerPrepareOn(s *service.Service) bool { return s != nil && s.ReaderPrepare().Enabled }

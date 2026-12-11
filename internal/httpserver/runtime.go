package httpserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"time"

	deployment "github.com/context4ai/sourcegraph/config"
	"github.com/context4ai/sourcegraph/internal/codesources"
	"github.com/context4ai/sourcegraph/internal/config"
	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
	"github.com/context4ai/sourcegraph/internal/mcpserver"
	"github.com/context4ai/sourcegraph/internal/publicsite"
	"github.com/context4ai/sourcegraph/internal/querylog"
	"github.com/context4ai/sourcegraph/internal/service"
	"github.com/context4ai/sourcegraph/internal/sitesettings"
	"github.com/context4ai/sourcegraph/internal/sso"
	"github.com/context4ai/sourcegraph/internal/stagetime"
	"github.com/context4ai/sourcegraph/internal/webui"
)

// Runtime uses the configured website policy. Machine credentials remain
// available for automation; account and site administration require SSO.
func Runtime(c config.Config, log *slog.Logger, s *service.Service, token string, auth ...*sso.Handler) http.Handler {
	return runtime(c, log, s, token, nil, nil, auth...)
}
func RuntimeWithSettings(c config.Config, log *slog.Logger, s *service.Service, token string, settings *sitesettings.Service, auth *sso.Handler) http.Handler {
	return runtime(c, log, s, token, settings, nil, auth)
}
func RuntimeWithBootstrap(c config.Config, log *slog.Logger, s *service.Service, token string, settings *sitesettings.Service, bootstrap *sso.Bootstrap) http.Handler {
	return runtime(c, log, s, token, settings, bootstrap)
}
func runtime(c config.Config, log *slog.Logger, s *service.Service, token string, settings *sitesettings.Service, bootstrap *sso.Bootstrap, auth ...*sso.Handler) http.Handler {
	// currentAuth is the browser sign-in in effect (it changes after setup).
	currentAuth := func() *sso.Handler {
		if bootstrap != nil {
			return bootstrap.Current()
		}
		if len(auth) > 0 {
			return auth[0]
		}
		return nil
	}
	if s != nil {
		syncSummary = s.SyncSummary
		readerSnapshots = s.ReaderSnapshotSummary
		prepareAudit = s.PrepareAuditOf
		// Messages to callers who cannot see a repository name its managers.
		s.ManagerNames = func(ctx context.Context, ids []string) []string {
			h := currentAuth()
			if h == nil {
				return nil
			}
			return displayNames(h.People(ctx, ids))
		}
	}
	fallback := foundation(c, log)
	limits := &websiteLimits{}
	proxies := c.TrustedProxies()
	// The deployment's own addresses, which a forwarded request may name.
	siteAddresses := deployment.Load().SiteAddresses()
	mcpserver.ConfigureListener(c.ListenHost, c.Proxied)
	mcpHandler := mcpserver.New(s)
	// Personal-token and anonymous connections list authorize_cli; it needs a
	// personal token that is not itself temporary.
	cli := mcpserver.WithAuthorizeCLI(func(ctx context.Context, client string) (any, error) {
		return authorizeCLI(ctx, currentAuth(), limits, log, c, client)
	})
	// Discovery routing hides prepare from tokens that cannot use it; this guard
	// still checks each call's repository and bounds the rate per token.
	personalPrepare := func(ctx context.Context, repo string, contentOnly bool) (context.Context, error) {
		ctx, err := recheck(ctx)
		if err != nil {
			return ctx, err
		}
		access, err := s.PrepareAccess(ctx, repo, contentOnly)
		if err != nil {
			return ctx, err
		}
		if access == service.PrepareReader {
			// Readers have their own limits; this only bounds bursts.
			return mcpserver.WithPrepareAccess(ctx, access), limits.readerBurst(ctx)
		}
		if !limits.allow(limitActor(ctx), "prepare", 10, 60) {
			return ctx, contract.Fail("RATE_LIMITED", "Retry preparation after one minute.", 429)
		}
		return mcpserver.WithPrepareAccess(ctx, access), nil
	}
	personalMCP := mcpserver.NewWithPrepareAuthorization(s, personalPrepare, cli)
	// A temporary (read-only) token gets the retrieval tools and content
	// preparation only: no management tools, no authorize_cli.
	temporaryMCP := mcpserver.NewWithPrepareAuthorization(s, func(ctx context.Context, repo string, contentOnly bool) (context.Context, error) {
		if !contentOnly {
			return ctx, tokenReadOnly()
		}
		return personalPrepare(ctx, repo, contentOnly)
	})
	temporaryReadMCP := mcpserver.NewReadOnly(s)
	preparers := &preparerCache{}
	readOnlyMCP := mcpserver.NewReadOnly(s, cli)
	// Without a token, prepare is listed only to say how to sign in.
	anonymousMCP := mcpserver.NewSignInToPrepare(s, cli)
	// Authenticated MCP callers also get the management tools, which call
	// this site's own API (self) with the caller's Authorization header.
	var self http.Handler
	managedMCP := mcpserver.NewManaged(s, func(ctx context.Context, repo string, contentOnly bool) (context.Context, error) {
		ctx, err := recheck(ctx)
		if err != nil {
			return ctx, err
		}
		access, err := s.PrepareAccess(ctx, repo, contentOnly)
		if err != nil {
			return ctx, err
		}
		if access == service.PrepareReader {
			// Readers have their own limits; this only bounds bursts.
			return mcpserver.WithPrepareAccess(ctx, access), limits.readerBurst(ctx)
		}
		if !identity.IsAdmin(ctx) && !limits.allow(identity.Actor(ctx), "prepare", 10, 60) {
			return ctx, contract.Fail("RATE_LIMITED", "Retry preparation after one minute.", 429)
		}
		return mcpserver.WithPrepareAccess(ctx, access), nil
	}, func(ctx context.Context, auth, method, path string, query url.Values, body any, headers map[string]string) (int, []byte) {
		if c.ReadOnly && method != "GET" {
			// The freeze wraps the site outside this handler; apply it here too.
			return 503, []byte(`{"Error":"This site is read-only while it moves to its new address; changes are not accepted here.","Meta":{"Code":"SITE_FROZEN","Status":"error"}}`)
		}
		var reader io.Reader = http.NoBody
		if body != nil {
			b, _ := json.Marshal(body)
			reader = bytes.NewReader(b)
		}
		target := "http://internal" + Prefix + path
		if len(query) > 0 {
			target += "?" + query.Encode()
		}
		req, err := http.NewRequestWithContext(ctx, method, target, reader)
		if err != nil {
			return 400, []byte(`{"error":"INVALID_REQUEST"}`)
		}
		req.RemoteAddr = "127.0.0.1:0"
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		self.ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes()
	}, cli)

	expected := sha256.Sum256([]byte(token))
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := c // request-local snapshot; a saved access policy affects the next request.
		if settings != nil {
			c.WebsitePublicRead = settings.PublicRead()
		}
		c.WebsitePublicPrepare = false
		browserAuth := currentAuth()
		if r.URL.Path == cliTokenExchange {
			// Exchanging a code is anonymous; bound how often one client may.
			if !limits.allow(anonymousActor(r, proxies), "cli-exchange", 20, 3000) {
				w.Header().Set("Retry-After", "60")
				writeError(w, "", 429, "RATE_LIMITED", "Too many exchange requests; retry after one minute.")
				return
			}
			cliExchange(w, r, browserAuth, log, c.ReadOnly, clientAddress(r, proxies...))
			return
		}
		if cliLoginRoute(r.URL.Path) {
			// Starting a sign-in is anonymous; bound how often one client may.
			if r.URL.Path == cliLoginStart && !limits.allow(anonymousActor(r, proxies), "cli-login", 10, 3000) {
				w.Header().Set("Retry-After", "60")
				writeError(w, "", 429, "RATE_LIMITED", "Too many sign-in requests; retry after one minute.")
				return
			}
			cliLogin{s: s, auth: browserAuth, requester: clientAddress(r, proxies...)}.serve(w, r)
			return
		}
		if credentialRoute(r.URL.Path) {
			if browserAuth == nil {
				writeError(w, "", 401, "AUTHENTICATION_REQUIRED", "Sign in to manage code-service credentials.")
				return
			}
			// A browser session, or a personal API token acting as its owner.
			global := globalCredentialRoute(r.URL.Path)
			authenticated, ok := browserAuth.Authorize(w, r, global)
			if !ok {
				return
			}
			codeCredentials(w, authenticated, s.Credentials, global)
			return
		}
		if r.URL.Path == sso.SetupPath && bootstrap != nil {
			bootstrap.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == sitesettings.PublicPath || r.URL.Path == sitesettings.AdminPath || strings.HasPrefix(r.URL.Path, sitesettings.AdminPath+"/") {
			if r.URL.Path != sitesettings.PublicPath {
				// An administrator's browser session or personal API token.
				if browserAuth == nil {
					writeError(w, "", 401, "AUTHENTICATION_REQUIRED", "Administrator login is required.")
					return
				}
				var ok bool
				r, ok = browserAuth.Authorize(w, r, true)
				if !ok {
					return
				}
			}
			if r.URL.Path == sitesettings.AdminPath+"/query-errors" {
				queryErrors(w, r, s)
				return
			}
			if r.URL.Path == sitesettings.AdminPath+"/jobs/clear" {
				clearFinishedJobs(w, r, s)
				return
			}
			// The data directory has its own path: "storage" is the capacity settings section.
			if r.URL.Path == sitesettings.AdminPath+"/storage-directory" {
				if r.URL.RawQuery != "" {
					writeError(w, "", 400, "INVALID_QUERY_PARAMETERS", "No query parameters allowed.")
					return
				}
				storageSettings(w, r, s)
				return
			}
			if settings == nil {
				writeError(w, "", 503, "SETTINGS_UNAVAILABLE", "Site settings are not configured.")
				return
			}
			if r.URL.Path == sitesettings.AdminPath+"/"+sitesettings.CodeSourceName && s != nil {
				codeSourceSettings(w, r, s, settings)
				return
			}
			settings.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == Prefix+"/access-policy" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			if r.Method != "GET" {
				w.Header().Set("Allow", "GET")
				writeError(w, "", 405, "METHOD_NOT_ALLOWED", "Use GET.")
			} else {
				writeJSON(w, 200, accessPolicy(c, true, browserAuth != nil, browserAuth != nil && settings.AllowUserRepositories()))
			}
			return
		}
		if strings.HasPrefix(r.URL.Path, sso.Prefix) {
			if browserAuth == nil {
				writeError(w, "", 404, "SSO_DISABLED", "Browser login is not enabled.")
				return
			}
			browserAuth.ServeHTTP(w, r)
			return
		}
		if (r.URL.Path == "/robots.txt" || r.URL.Path == Prefix+"/robots.txt") && (r.Method == "GET" || r.Method == "HEAD") {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Cache-Control", "public, max-age=86400")
			_, _ = io.WriteString(w, RobotsTxt)
			return
		}
		if r.URL.Path == Prefix+"/healthz" {
			fallback.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == Prefix+"/readyz" && r.Method == "GET" {
			if s.Draining() {
				writeError(w, "", 503, "DRAINING", "Instance is stopping.")
				return
			}
			_, e := s.Catalog(r.Context(), "")
			if e != nil {
				writeError(w, "", 503, "CONTROL_STATE_UNAVAILABLE", "Control store unavailable.")
			} else {
				writeJSON(w, 200, map[string]string{"status": "ready", "scope": "authenticated-backend"})
			}
			return
		}
		id := requestID()
		w.Header().Set("X-Request-ID", id)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		defer func() {
			if recover() != nil {
				writeError(w, id, 500, "INTERNAL_ERROR", "Request could not complete.")
			}
		}()
		started := time.Now()
		recorded := &statusWriter{ResponseWriter: w}
		w = recorded
		status := 200
		defer func() {
			log.Info("request", "request_id", id, "route", routeClass(r.URL.Path), "method", r.Method, "status", recorded.status, "duration_ms", time.Since(started).Milliseconds())
		}()
		transport := "http"
		if r.URL.Path == Prefix+"/mcp" {
			transport = "mcp"
		}
		r = r.WithContext(querylog.WithRequest(r.Context(), id, transport))
		if transport == "mcp" || retrievalRoute(r) {
			// Reads report their steps from here, authentication included.
			r = r.WithContext(stagetime.With(r.Context(), stagetime.New(started, "auth")))
		}
		supplied := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		hash := sha256.Sum256([]byte(supplied))
		bearer := len(token) >= 32 && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") && subtle.ConstantTimeCompare(hash[:], expected[:]) == 1
		anonymous := false
		personal := false
		if !bearer && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer sgk_") && browserAuth != nil {
			var ok bool
			if r.URL.Path == Prefix+"/mcp" {
				// Retrieval tools reuse a recent authentication; prepare checks
				// again and management tools call the API, which checks live.
				r, ok = browserAuth.AuthorizeAPIKeyForQuery(w, r)
				if ok {
					auth, header := browserAuth, r.Header.Get("Authorization")
					r = r.WithContext(withRecheck(r.Context(), func(ctx context.Context) (context.Context, error) { return auth.RecheckAPIKey(ctx, header) }))
				}
			} else if retrievalRoute(r) {
				r, ok = browserAuth.AuthorizeAPIKeyForQuery(w, r)
			} else {
				r, ok = browserAuth.AuthorizeAPIKey(w, r)
			}
			if !ok {
				return
			}
			// A temporary token only retrieves and prepares content.
			if identity.ReadOnlyToken(r.Context()) && !readOnlyRoute(r) {
				writeError(w, id, 403, "TOKEN_READ_ONLY", "This temporary token is read-only: it may search, read and prepare content only.")
				return
			}
			// The token acts as its owner: the same gate a session passes.
			if strings.HasPrefix(r.URL.Path, Prefix+"/api/admin/") && !publicRead(r) && !delegatedRoute(r) && !identity.IsAdmin(r.Context()) {
				writeError(w, id, 403, "ACCESS_DENIED", "Administrator permission is required.")
				return
			}
			// Admitted: only now a temporary token's use extends it. HTTP
			// preparation extends after its own permission checks below.
			if !(r.Method == "POST" && r.URL.Path == Prefix+"/api/admin/v1/repo/prepare") {
				browserAuth.TouchAPIKey(r.Context(), r.Header.Get("Authorization"))
			}
			personal = true
		}
		if !bearer && !personal {
			if r.Header.Get("Authorization") != "" {
				writeError(w, id, 401, "AUTHENTICATION_REQUIRED", "The supplied service credential is invalid.")
				return
			}
			public := c.WebsitePublicRead && (publicRead(r) || r.URL.Path == Prefix+"/mcp" || (c.WebsitePublicPrepare && r.Method == "POST" && r.URL.Path == Prefix+"/api/admin/v1/repo/prepare"))
			if public && browserAuth != nil && browserAuth.HasSession(r) && browserAuth.UseSession(w, r) && r.URL.Path != Prefix+"/mcp" {
				var ok bool
				if retrievalRoute(r) {
					r, ok = browserAuth.AuthorizeForQuery(w, r)
				} else {
					r, ok = browserAuth.Authorize(w, r, false)
				}
				if !ok {
					return
				}
			} else if public {
				anonymous = true
				if !limits.allow(anonymousActor(r, proxies), "read", 1200, 3000) {
					w.Header().Set("Retry-After", "60")
					writeError(w, id, 429, "RATE_LIMITED", "Request rate limit reached; retry after one minute.")
					return
				}
				r = r.WithContext(identity.WithAnonymous(r.Context(), anonymousActor(r, proxies)))
			} else if browserAuth != nil && r.URL.Path != Prefix+"/mcp" {
				var ok bool
				if retrievalRoute(r) {
					r, ok = browserAuth.AuthorizeForQuery(w, r)
				} else {
					r, ok = browserAuth.Authorize(w, r, strings.HasPrefix(r.URL.Path, Prefix+"/api/admin/") && !publicRead(r) && !delegatedRoute(r))
				}
				if !ok {
					return
				}
			} else {
				writeError(w, id, 401, "AUTHENTICATION_REQUIRED", "Service access token or browser session is required.")
				return
			}
		}
		if bearer {
			r = r.WithContext(identity.WithAdmin(r.Context()))
		}
		stagetime.Enter(r.Context(), "dispatch")
		{
			// Links in messages point at the site this request came in on.
			site := publicsite.Base(r)
			if browserAuth != nil {
				site = browserAuth.SiteURL(r)
			}
			origin := strings.TrimSuffix(site, publicsite.Base(r))
			api := origin + publicsite.External(r, Prefix)
			cliBase := api
			if ps := publicsite.From(r.Context()); ps.Base != "" {
				// An extra public site is reached on its own origin.
				cliBase = ps.Origin + publicsite.External(r, Prefix)
			}
			r = r.WithContext(withCLIHost(service.WithSiteURL(r.Context(), api), cliHost(r, cliBase, proxies, siteAddresses)))
		}
		if r.URL.Path == Prefix+"/mcp" {
			r.Body = http.MaxBytesReader(w, r.Body, c.MaxBodyBytes)
			if personal && identity.ReadOnlyToken(r.Context()) {
				if readerPrepareOn(s) || preparers.allowed(r.Context(), s) {
					temporaryMCP.ServeHTTP(w, r)
				} else {
					temporaryReadMCP.ServeHTTP(w, r)
				}
			} else if personal && r.URL.Query().Get("tools") != "read" {
				managedMCP.ServeHTTP(w, r)
			} else if personal && (readerPrepareOn(s) || preparers.allowed(r.Context(), s)) {
				personalMCP.ServeHTTP(w, r)
			} else if anonymous && readerPrepareOn(s) {
				anonymousMCP.ServeHTTP(w, r)
			} else if anonymous || personal {
				readOnlyMCP.ServeHTTP(w, r)
			} else {
				mcpHandler.ServeHTTP(w, r)
			}
			return
		}
		if r.URL.RawQuery != "" {
			for k, v := range r.URL.Query() {
				if (k != "repo" && k != "after" && !(k == "revision" && r.URL.Path == Prefix+"/v1/repo/plugins") && !(k == "branch" && r.URL.Path == Prefix+"/api/admin/v1/repo/commit-options") && !((k == "limit" || k == "id") && r.URL.Path == repoQueryErrorsPath) && !(refsParameters[k] && r.URL.Path == Prefix+"/v1/repo/refs") && !(k == "window" && r.URL.Path == Prefix+"/api/admin/v1/statistics") && !(serviceLogParameters[k] && r.URL.Path == serviceLogsPath)) || len(v) != 1 {
					status = 400
					writeError(w, id, status, "INVALID_QUERY_PARAMETERS", "Unexpected or repeated query parameter.")
					return
				}
			}
		}
		repo := r.URL.Query().Get("repo")
		if delegatedRoute(r) {
			if e := authorizeDelegated(r.Context(), r, s, settings, repo); e != nil {
				var ce *contract.Error
				if errors.As(e, &ce) {
					writeError(w, id, ce.HTTPStatus, ce.Code, ce.Message)
				} else {
					writeError(w, id, 503, "CONTROL_STATE_UNAVAILABLE", "Control store unavailable.")
				}
				return
			}
		}
		var result any
		// raw writes a non-JSON success response instead of result.
		var raw func()
		var err error
		var existsCreator *sso.Person
		var accessHelp *registrationAccessFailure
		decode := func(v any) bool {
			b, e := io.ReadAll(http.MaxBytesReader(w, r.Body, c.MaxBodyBytes))
			if e == nil {
				e = contract.DecodeObject(b, v)
			}
			if e != nil {
				err = contract.Fail("INVALID_REQUEST", "Invalid JSON fields or request size.", 400)
				return false
			}
			return true
		}
		method := func(m string) bool {
			if r.Method != m {
				w.Header().Set("Allow", m)
				err = contract.Fail("METHOD_NOT_ALLOWED", "Unsupported method.", 405)
				return false
			}
			return true
		}
		switch r.URL.Path {
		case Prefix + "/readyz":
			if method("GET") {
				_, err = s.Catalog(r.Context(), "")
				result = map[string]any{"status": "ready", "scope": "authenticated-backend"}
			}
		case serviceLogsPath:
			if method("GET") {
				q := r.URL.Query()
				hours, _ := strconv.Atoi(q.Get("hours"))
				limit, _ := strconv.Atoi(q.Get("limit"))
				switch q.Get("category") {
				case "", "service", "access":
					result = s.ServiceLogs(service.ServiceLogQuery{Hours: hours, Level: q.Get("level"), Limit: limit, Msg: q.Get("msg"), Access: q.Get("category") == "access", Contains: q.Get("contains")})
				default:
					err = contract.Fail("INVALID_QUERY_PARAMETERS", "category must be service or access.", 400)
				}
			}
		case Prefix + "/api/admin/v1/statistics":
			if method("GET") {
				window, _ := strconv.Atoi(r.URL.Query().Get("window"))
				if window < 0 || window > 31*1440 {
					window = 0
				}
				result = s.StatisticsWindowFor(r.Context(), window)
				if s.Credentials != nil {
					budget, stop := context.WithTimeout(r.Context(), 3*time.Second)
					result.(map[string]any)["credential_warnings"] = s.Credentials.Warnings(budget)
					stop()
				}
			}
		case Prefix + "/api/admin/v1/cluster":
			if method("GET") {
				result = s.ClusterStatusFor(r.Context())
			}
		case Prefix + "/api/admin/v1/instances":
			if method("GET") {
				result, err = s.InstancesFor(r.Context())
			}
		case Prefix + "/v1/code-sources":
			if method("GET") {
				result = codesources.List()
			}
		case Prefix + "/v1/capabilities":
			if method("GET") {
				operations := []string{"search", "read", "list", "diff", "resolve", "refs", "availability", "commits", "prepare", "diff-metadata", "blob", "blobs", "scope-availability", "directories", "prepare-content"}
				if readerPrepareOn(s) {
					// Ordinary readers may prepare content (reader_prepare setting).
					operations = append(operations, "prepare-content-reader")
				}
				if browserAuth != nil {
					// authorize_cli and POST /auth/cli/exchange (temporary tokens).
					operations = append(operations, "cli-authorization")
				}
				result = map[string]any{"Protocol": "zoekt-single-repo-v1", "Operations": operations, "Authentication": "access-policy", "SearchProfile": "text-no-ctags", "SymbolSearch": false, "ChunkMatches": false}
			}
		case Prefix + "/v1/tags":
			if method("GET") {
				result, err = s.Tags(r.Context())
			}
		case Prefix + "/v1/tag/list":
			// /v1/tags as an object, for contracts that cannot carry a top-level array.
			if method("GET") {
				var tags []service.TagCount
				if tags, err = s.Tags(r.Context()); err == nil {
					if tags == nil {
						tags = []service.TagCount{}
					}
					result = tagList{Items: tags}
				}
			}
		case Prefix + "/v1/repo/catalog":
			// /v1/repos as an object with the next page's cursor.
			if method("GET") {
				var rows []service.Summary
				if rows, err = s.Catalog(r.Context(), r.URL.Query().Get("after")); err == nil {
					result = catalogPage(r.Context(), rows, browserAuth)
				}
			}
		case Prefix + "/v1/tags/rename":
			if method("POST") {
				var q struct {
					From string `json:"from"`
					To   string `json:"to"`
				}
				if decode(&q) {
					var out service.TagRename
					if out, err = s.RenameTag(r.Context(), q.From, q.To); err == nil {
						// Token scopes follow the rename. The new name is unique,
						// so this never widens a scope.
						if browserAuth != nil {
							out.TokensUpdated, err = browserAuth.RenameScopeTag(r.Context(), q.From, out.To, true)
						}
						result = out
					}
				}
			}
		case Prefix + "/v1/repos", Prefix + "/api/admin/v1/repos":
			if r.Method == "GET" {
				var rows []service.Summary
				if rows, err = s.Catalog(r.Context(), r.URL.Query().Get("after")); err == nil {
					result = viewCatalog(r.Context(), rows, browserAuth)
				}
			} else if r.URL.Path == Prefix+"/api/admin/v1/repos" && method("POST") {
				var q registrationRequest
				if decode(&q) {
					var policy control.Policy
					policy, err = registrationPolicy(q, settings)
					if err == nil {
						interval := control.DefaultSyncIntervalMinutes
						if q.SyncIntervalMinutes != nil {
							interval = *q.SyncIntervalMinutes
						}
						warnings := service.LimitSyncInterval(r.Context(), &interval, 0)
						if c.PreferredSite != "" {
							warnings = append(warnings, service.Warning{Code: "SITE_RECOMMENDED", Message: "This site keeps serving, but new repositories are better registered on " + c.PreferredSite + " (distributed service with ample storage)."})
						}
						var row control.Repository
						row, err = s.RegisterWithExtras(r.Context(), q.Name, policy, interval, q.IndexMode, q.PathGroups, q.PublicRead, q.CodeProvider, q.GitTimeoutMinutes, service.RegisterExtras{Tags: q.Tags, ManualUpdates: q.ManualUpdates}, r.Header.Get("Idempotency-Key"))
						accessHelp = accessFailure(r, browserAuth, err, q.Name, q.CodeProvider)
						result = struct {
							control.Repository
							Warnings []service.Warning `json:"warnings,omitempty"`
						}{row, warnings}
						// A taken name names its registrant, so the caller can ask to become a manager.
						var ce *contract.Error
						if row.CreatorID != "" && browserAuth != nil && errors.As(err, &ce) && ce.Code == "REPOSITORY_EXISTS" {
							creator := browserAuth.People(r.Context(), []string{row.CreatorID})[0]
							existsCreator = &creator
						}
					}
					status = 202
				}
			} else {
				err = contract.Fail("METHOD_NOT_ALLOWED", "Use GET.", 405)
			}
		case Prefix + "/api/admin/v1/repos/access-check":
			if method("POST") {
				var q struct {
					Name         string `json:"name"`
					CodeProvider string `json:"code_provider"`
				}
				if decode(&q) {
					if err = s.CheckAccess(r.Context(), q.Name, q.CodeProvider); err == nil {
						result = map[string]any{"name": q.Name, "accessible": true}
					}
					accessHelp = accessFailure(r, browserAuth, err, q.Name, q.CodeProvider)
				}
			}
		case Prefix + "/v1/repo/plugins":
			if r.Method == "GET" {
				result, err = s.DiscoverPlugins(r.Context(), repo, r.URL.Query().Get("revision"))
			} else {
				err = contract.Fail("METHOD_NOT_ALLOWED", "Use GET.", 405)
			}
		case Prefix + "/v1/repo/availability", Prefix + "/v1/repo/commits", Prefix + "/api/admin/v1/repo":
			if r.Method == "GET" {
				var row control.Repository
				row, err = s.Repo(r.Context(), repo)
				w.Header().Set("ETag", `"`+strconv.FormatInt(row.Revision, 10)+`"`)
				result = row
				if (r.URL.Path == Prefix+"/api/admin/v1/repo" || r.URL.Path == Prefix+"/v1/repo/availability") && err == nil {
					result = viewRepository(r.Context(), row, browserAuth)
				}
			} else if r.URL.Path == Prefix+"/api/admin/v1/repo" && method("PATCH") {
				var q service.Update
				if decode(&q) {
					rev, e := strconv.ParseInt(strings.Trim(r.Header.Get("If-Match"), `"`), 10, 64)
					if e != nil {
						err = contract.Fail("PRECONDITION_REQUIRED", "If-Match revision is required.", 428)
					} else {
						warnings := s.LimitUpdate(r.Context(), repo, &q)
						var row control.Repository
						row, err = s.Update(r.Context(), repo, q, rev)
						// The website replaces its repository with this response; keep the
						// caller's permission and people so a manager can keep editing.
						view := viewRepository(r.Context(), row, browserAuth)
						view.Warnings = warnings
						result = view
					}
				}
			} else {
				err = contract.Fail("METHOD_NOT_ALLOWED", "Use GET.", 405)
			}
		case Prefix + "/api/admin/v1/repo/preview":
			if method("POST") {
				var q service.Update
				if decode(&q) {
					warnings := s.LimitUpdate(r.Context(), repo, &q)
					var preview any
					if preview, err = s.Preview(r.Context(), repo, q); err == nil && len(warnings) > 0 {
						preview.(map[string]any)["warnings"] = warnings
					}
					result = preview
				}
			}
		case Prefix + "/api/admin/v1/repo/prepare":
			if method("POST") {
				var q struct {
					Group  string `json:"group"`
					Kind   string `json:"kind"`
					Commit string `json:"commit"`
				}
				if decode(&q) {
					access := service.PrepareManager
					if identity.ReadOnlyToken(r.Context()) && q.Kind != "content" {
						err = tokenReadOnly()
					} else if anonymous {
						err = limits.authorizePrepare(r, c)
					} else {
						access, err = s.PrepareAccess(r.Context(), repo, q.Kind == "content")
					}
					if err == nil && access == service.PrepareReader {
						err = limits.readerBurst(r.Context())
					}
					if err == nil && identity.ReadOnlyToken(r.Context()) {
						if h := currentAuth(); h != nil {
							h.TouchAPIKey(r.Context(), r.Header.Get("Authorization"))
						}
					}
					if err == nil && access == service.PrepareReader {
						result, err = s.ReaderPrepareContent(r.Context(), repo, q.Commit, q.Group, ":content", r.Header.Get("Idempotency-Key"))
					} else if err == nil {
						result, err = s.QueueSelection(r.Context(), repo, q.Kind, q.Commit, q.Group, r.Header.Get("Idempotency-Key"))
					}
					status = 202
				}
			}
		case Prefix + "/api/admin/v1/repo/commit-options", Prefix + "/api/admin/v1/repo/index/preview", Prefix + "/api/admin/v1/repo/index", Prefix + "/api/admin/v1/repo/cleanup/preview", Prefix + "/api/admin/v1/repo/cleanup", Prefix + "/api/admin/v1/repo/delete/preview", Prefix + "/api/admin/v1/repo/delete":
			nextResult, nextErr, nextStatus := repositoryMaintenance(r, s, decode, method)
			result, status = nextResult, nextStatus
			if nextErr != nil {
				err = nextErr
			}
		case Prefix + "/api/admin/v1/repo/jobs/cancel":
			if method("POST") {
				var q struct {
					JobID string `json:"job_id"`
				}
				if decode(&q) {
					result, err = s.CancelJob(r.Context(), repo, q.JobID)
				}
			}
		case Prefix + "/api/admin/v1/repo/managers":
			if method("POST") {
				var q service.ManagerChange
				if decode(&q) {
					rev, e := strconv.ParseInt(strings.Trim(r.Header.Get("If-Match"), `"`), 10, 64)
					if e != nil {
						err = contract.Fail("PRECONDITION_REQUIRED", "If-Match revision is required.", 428)
					} else if browserAuth == nil {
						err = contract.Fail("SSO_DISABLED", "Managers are site users; browser login is not enabled.", 409)
					} else {
						if q.Add != "" {
							if _, e := browserAuth.EnabledPerson(r.Context(), q.Add); e != nil {
								err = contract.Fail("USER_NOT_FOUND", "Choose an existing, enabled user.", 404)
								if !errors.Is(e, sso.ErrUserUnavailable) {
									err = contract.Fail("AUTH_STORAGE_UNAVAILABLE", "User directory unavailable.", 503)
								}
							}
						}
						if err == nil {
							var row control.Repository
							row, err = s.UpdateManagers(r.Context(), repo, q, rev)
							if err == nil {
								w.Header().Set("ETag", `"`+strconv.FormatInt(row.Revision, 10)+`"`)
								result = viewRepository(r.Context(), row, browserAuth)
							}
						}
					}
				}
			}
		case repoQueryErrorsPath:
			if method("GET") {
				if s.QueryLogs == nil {
					err = contract.Fail("ERROR_LOGS_UNAVAILABLE", "Query logs are unavailable.", 503)
				} else if rows, e := s.QueryLogs.Store.Read(r.Context()); e != nil {
					err = contract.Fail("ERROR_LOGS_UNAVAILABLE", "Query logs could not be loaded.", 503)
				} else if id := r.URL.Query().Get("id"); id != "" {
					err = contract.Fail("ERROR_LOG_NOT_FOUND", "Log expired or does not exist.", 404)
					for _, entry := range rows {
						if entry.ID == id && entry.Repository == repo {
							result, err = entry, nil
							break
						}
					}
				} else {
					result, err = queryErrorPage(rows, repo, r.URL.Query().Get("after"), r.URL.Query().Get("limit"))
				}
			}
		case resumeUpdatesPath:
			if method("POST") {
				var row control.Repository
				if row, err = s.ResumeUpdates(r.Context(), repo); err == nil {
					w.Header().Set("ETag", `"`+strconv.FormatInt(row.Revision, 10)+`"`)
					result = viewRepository(r.Context(), row, browserAuth)
				}
			}
		case Prefix + "/api/admin/v1/repo/purge":
			if method("POST") {
				rev, e := strconv.ParseInt(strings.Trim(r.Header.Get("If-Match"), `"`), 10, 64)
				if e != nil {
					err = contract.Fail("PRECONDITION_REQUIRED", "If-Match revision is required.", 428)
				} else {
					err = s.Purge(r.Context(), repo, rev)
					result = map[string]bool{"purged": err == nil}
				}
			}
		case Prefix + "/v1/repo/refs":
			if method("GET") {
				q := r.URL.Query()
				first := 0
				if value := q.Get("first"); value != "" {
					if first, err = strconv.Atoi(value); err != nil {
						err = contract.Fail("INVALID_LIMIT", "Use first between 1 and 100.", 400)
					}
				}
				if err == nil {
					result, err = s.Refs(r.Context(), repo, service.RefsQuery{Kind: q.Get("kind"), Query: q.Get("query"), Author: q.Get("author"), Title: q.Get("title"), Since: q.Get("since"), Until: q.Get("until"), Sort: q.Get("sort"), First: first, After: q.Get("after")})
				}
			}
		case Prefix + "/v1/repo/resolve":
			if method("POST") {
				var q contract.ResolveRequest
				if decode(&q) {
					result, err = s.Resolve(r.Context(), repo, q.Revision)
				}
			}
		case Prefix + "/v1/repo/read":
			if method("POST") {
				var q contract.PluginReadRequest
				if decode(&q) {
					result, err = s.ReadHTTP(r.Context(), repo, q)
				}
			}
		case Prefix + "/v1/repo/list":
			if method("POST") {
				var q contract.ListRequest
				if decode(&q) {
					result, err = s.List(r.Context(), repo, q)
				}
			}
		case Prefix + "/v1/repo/diff":
			if method("POST") {
				var q contract.DiffRequest
				if decode(&q) {
					result, err = s.Diff(r.Context(), repo, q)
				}
			}
		case Prefix + "/v1/repo/blob":
			if method("POST") {
				var q contract.BlobRequest
				if decode(&q) {
					// The read slot covers the bytes until this handler has written them.
					f, release, e := s.RawFile(r.Context(), repo, q, c.MaxBlobBytes)
					defer release()
					if err = e; err == nil {
						raw = func() { writeRawFile(w, f) }
					}
				}
			}
		case Prefix + "/v1/repo/blobs":
			if method("POST") {
				var q contract.BlobsRequest
				if decode(&q) {
					commit, items, release, e := s.RawFiles(r.Context(), repo, q, c.MaxBlobBytes)
					defer release()
					if err = e; err == nil {
						raw = func() { writeRawFrames(w, commit, items) }
					}
				}
			}
		case Prefix + "/v1/repo/scope-availability":
			if method("POST") {
				var q contract.ScopeAvailabilityRequest
				if decode(&q) {
					result, err = s.ScopeAvailability(r.Context(), repo, q)
				}
			}
		case Prefix + "/v1/repo/directories":
			if method("POST") {
				var q contract.DirectoriesRequest
				if decode(&q) {
					result, err = s.Directories(r.Context(), repo, q)
				}
			}
		case Prefix + "/api/search":
			if method("POST") {
				var q contract.SearchRequest
				if decode(&q) {
					result, err = s.Search(r.Context(), repo, q)
				}
			}
		default:
			err = contract.Fail("NOT_FOUND", "Endpoint is not available.", 404)
		}
		if err != nil {
			var ce *contract.Error
			if errors.As(err, &ce) {
				status = ce.HTTPStatus
				if ce.RetryAfterSeconds > 0 {
					w.Header().Set("Retry-After", strconv.Itoa(ce.RetryAfterSeconds))
				}
				if accessHelp != nil {
					accessHelp.ErrorResponse = contract.ErrorResponse{Error: ce.Message, Meta: contract.Meta{Protocol: "zoekt-single-repo-v1", RequestID: id, Status: "error", Code: ce.Code}}
					writeJSON(w, status, accessHelp)
				} else if existsCreator != nil {
					writeJSON(w, status, registrationConflict{ErrorResponse: contract.ErrorResponse{Error: ce.Message, Meta: contract.Meta{Protocol: "zoekt-single-repo-v1", RequestID: id, Status: "error", Code: ce.Code}}, Creator: existsCreator})
				} else if ce.Detail != nil {
					writeJSON(w, status, contract.ErrorResponse{Error: ce.Message, Meta: contract.Meta{Protocol: "zoekt-single-repo-v1", RequestID: id, Status: "error", Code: ce.Code, Retryable: ce.Retryable || status == 503}, Detail: ce.Detail})
				} else {
					writeError(w, id, status, ce.Code, ce.Message)
				}
			} else {
				status = 503
				writeError(w, id, status, "DEPENDENCY_UNAVAILABLE", "Operation could not complete within its budget.")
			}
			return
		}
		if raw != nil {
			raw()
			return
		}
		writeJSON(w, status, result)
	})
	self = h
	var guarded http.Handler = h
	return publicsite.Wrap(c.PublicSites, webui.Wrap(http.TimeoutHandler(guarded, c.RequestTimeout(), `{"Error":"Request deadline exceeded.","Meta":{"Status":"error","Code":"QUERY_DEADLINE_EXCEEDED"}}`)))
}

// displayNames renders people as "Name (email prefix)" for messages.
func displayNames(people []sso.Person) []string {
	out := make([]string, 0, len(people))
	for _, p := range people {
		name := p.Name
		if user, _, ok := strings.Cut(p.Email, "@"); ok && user != "" {
			if name == "" {
				name = user
			} else {
				name += " (" + user + ")"
			}
		}
		if name != "" {
			out = append(out, name)
		}
	}
	return out
}

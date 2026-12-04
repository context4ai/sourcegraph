package mcpserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// API performs one request against this site's own HTTP API with the
// caller's Authorization header, so management tools have exactly the
// website's permissions, validation and responses.
type API func(ctx context.Context, auth, method, path string, query url.Values, body any, headers map[string]string) (status int, response []byte)

type apiCall struct {
	api  API
	auth string
	ctx  context.Context
}

func (c apiCall) do(method, path string, query url.Values, body any, headers map[string]string) (map[string]any, error) {
	status, raw := c.api(c.ctx, c.auth, method, path, query, body, headers)
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil {
		var list []any
		if json.Unmarshal(raw, &list) == nil {
			out = map[string]any{"items": list}
		} else {
			out = map[string]any{"body": string(raw)}
		}
	}
	if status >= 400 {
		return out, apiError{status: status, body: out}
	}
	return out, nil
}

type apiError struct {
	status int
	body   map[string]any
}

func (e apiError) Error() string {
	b, _ := json.Marshal(e.body)
	return fmt.Sprintf("HTTP %d: %s", e.status, b)
}

func newKey() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "mcp-" + hex.EncodeToString(b)
}

func repoQuery(repo string) url.Values { return url.Values{"repo": {repo}} }

// etag formats a JSON revision number for If-Match without exponent notation.
func etag(v any) string {
	if f, ok := v.(float64); ok {
		return `"` + strconv.FormatFloat(f, 'f', -1, 64) + `"`
	}
	return fmt.Sprintf(`"%v"`, v)
}

// addManaged registers a management tool; its result is the API's JSON.
func addManaged[In any](server *mcp.Server, api API, name, description string, call func(apiCall, In) (any, error)) {
	mcp.AddTool(server, &mcp.Tool{Name: name, Description: description, InputSchema: inputSchema[In](name)}, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		auth := ""
		if req != nil && req.Extra != nil && req.Extra.Header != nil {
			auth = req.Extra.Header.Get("Authorization")
		}
		v, err := call(apiCall{api: api, auth: auth, ctx: ctx}, in)
		if err != nil {
			text := err.Error()
			if e, ok := err.(apiError); ok {
				b, _ := json.Marshal(map[string]any{"status": e.status, "error": e.body})
				text = string(b)
			}
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
		}
		b, _ := json.Marshal(v)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}}, nil, nil
	})
}

type whoamiInput struct{}

type registerInput struct {
	Name                string           `json:"name" jsonschema:"Canonical group/name of the repository on the code host, e.g. context4ai/sourcegraph."`
	CodeProvider        string           `json:"code_provider,omitempty" jsonschema:"Code source id from GET /v1/code-sources; omit for the default (GitHub)."`
	PublicRead          *bool            `json:"public_read,omitempty" jsonschema:"true: anyone may search it (L2 public); false/omitted: signed-in users and valid tokens only (L3/L4)."`
	IndexMode           string           `json:"index_mode,omitempty" jsonschema:"full (default) or monorepo (index only path_groups)."`
	PathGroups          []map[string]any `json:"path_groups,omitempty" jsonschema:"Monorepo only: [{name, paths:[dir,...]}]."`
	Branches            []string         `json:"branches,omitempty" jsonschema:"Watched branches (1-8 with default_branch). Omit and set default_branch to follow the default branch."`
	DefaultBranch       *bool            `json:"default_branch,omitempty" jsonschema:"Watch the repository's default branch; defaults to true when branches is empty."`
	RetentionDays       int              `json:"retention_days,omitempty" jsonschema:"Keep versions for N days (1-365); or use retention_count. Omit both for site defaults."`
	RetentionCount      int              `json:"retention_count,omitempty" jsonschema:"Keep the latest N versions (1-4096)."`
	SyncIntervalMinutes int              `json:"sync_interval_minutes,omitempty" jsonschema:"Automatic update interval: 30, 60, 180, 360, 720 or 1440 (administrators may also use 1-10). Below 30 is raised to 30 for others, with a warning."`
	GitTimeoutMinutes   int              `json:"git_timeout_minutes,omitempty" jsonschema:"15, 30, 45 or 60; omit to inherit the site default."`
	Tags                []string         `json:"tags,omitempty" jsonschema:"Labels for filtering the repository list (up to 20, each 1-32 letters, digits, '.', '_' or '-'); everyone who can see the repository sees them."`
	ManualUpdates       bool             `json:"manual_updates,omitempty" jsonschema:"true: no scheduled checks and no push updates; the repository updates only when someone asks (repository_jobs sync). The first sync still runs."`
}

type settingsInput struct {
	Repo    string         `json:"repo" jsonschema:"Canonical group/name."`
	Action  string         `json:"action" jsonschema:"get, update or resume_updates (lift a pause of automatic updates)."`
	Changes map[string]any `json:"changes,omitempty" jsonschema:"update: fields to change, others keep their values. Keys: branches, default_branch, retention_days, retention_count, sync_interval_minutes, manual_updates (true: update only on request), tags (list), git_timeout_minutes, public_read, enabled, pinned_commits, max_storage_bytes, path_groups, index_symlinks, index_generated."`
}

type jobsInput struct {
	Repo   string `json:"repo" jsonschema:"Canonical group/name."`
	Action string `json:"action" jsonschema:"list, cancel, retry or index. retry re-queues kind (sync or index) at commit/group; index prepares an observed commit of branch."`
	JobID  string `json:"job_id,omitempty" jsonschema:"cancel: the job to stop."`
	Kind   string `json:"kind,omitempty" jsonschema:"retry: sync or index."`
	Commit string `json:"commit,omitempty" jsonschema:"retry/index: full 40-character SHA (index requires it)."`
	Group  string `json:"group,omitempty" jsonschema:"retry: monorepo path group; omit for all."`
	Branch string `json:"branch,omitempty" jsonschema:"index: watched branch the commit belongs to."`
}

type personalInput struct {
	Action    string `json:"action" jsonschema:"tokens_list, token_create, token_delete, credentials_get, credential_set, credential_clear."`
	Name      string `json:"name,omitempty" jsonschema:"token_create: token name."`
	ExpiresAt string `json:"expires_at,omitempty" jsonschema:"token_create/credential_set: RFC 3339 expiry; omit for none (tokens) or unknown (credentials)."`
	ID        string `json:"id,omitempty" jsonschema:"token_delete: token id."`
	Kind      string `json:"kind,omitempty" jsonschema:"credential_set/clear: credential kind from credentials_get, e.g. github."`
	Token     string `json:"token,omitempty" jsonschema:"credential_set: the code-host personal access token."`
}

type siteSettingsInput struct {
	Action  string         `json:"action" jsonschema:"get or update (site administrators)."`
	Section string         `json:"section,omitempty" jsonschema:"update: repository_defaults, access, code_source or reader_prepare."`
	Values  map[string]any `json:"values,omitempty" jsonschema:"update: the section's values to change; others keep their values."`
}

type siteAdminInput struct {
	Action       string `json:"action" jsonschema:"users_list, user_role, global_credentials_get, global_credential_set, global_credential_clear, query_errors, query_error, clear_jobs, cluster, instances, statistics, logs (site administrators)."`
	Query        string `json:"query,omitempty" jsonschema:"users_list: name/email filter."`
	UserID       string `json:"user_id,omitempty" jsonschema:"user_role: target user id."`
	Role         string `json:"role,omitempty" jsonschema:"user_role: admin or user."`
	Kind         string `json:"kind,omitempty" jsonschema:"global_credential_*: credential kind."`
	Token        string `json:"token,omitempty" jsonschema:"global_credential_set: token value."`
	ID           string `json:"id,omitempty" jsonschema:"query_error: entry id."`
	After        string `json:"after,omitempty" jsonschema:"Pagination cursor where supported."`
	Repo         string `json:"repo,omitempty" jsonschema:"query_errors: only errors of this repository."`
	Limit        int    `json:"limit,omitempty" jsonschema:"query_errors: entries per page (1-100, default 50); logs: newest lines returned (1-5000, default 500)."`
	Hours        int    `json:"hours,omitempty" jsonschema:"logs: window in hours (1-336, default 24)."`
	Level        string `json:"level,omitempty" jsonschema:"logs: lowest level: warn (default), error or info."`
	Msg          string `json:"msg,omitempty" jsonschema:"logs: only lines whose message contains this text."`
	Contains     string `json:"contains,omitempty" jsonschema:"logs: only lines containing this text anywhere, e.g. a request id."`
	Access       bool   `json:"access,omitempty" jsonschema:"logs: read the request log (one line per request: route, method, status, duration) instead of the service log."`
	ClearSuccess bool   `json:"success,omitempty" jsonschema:"clear_jobs: remove finished successful jobs."`
	ClearFailed  bool   `json:"failed,omitempty" jsonschema:"clear_jobs: remove finished failed jobs."`
	Window       int    `json:"window,omitempty" jsonschema:"statistics: minutes (15-44640)."`
}

// registerManagement adds the tools that change things; they exist only on
// servers handed to authenticated callers.
func registerManagement(server *mcp.Server, api API) {
	addManaged(server, api, "whoami", "Who the configured token acts as: user, role and permissions.", func(c apiCall, _ whoamiInput) (any, error) {
		return c.do("GET", "/auth/me", nil, nil, nil)
	})
	addManaged(server, api, "repository_register", "Register a repository (as the website's Register). When the repository cannot be fetched, the answer names where to bind an access token. warnings explain adjusted values.", func(c apiCall, in registerInput) (any, error) {
		body := map[string]any{"name": in.Name}
		if in.CodeProvider != "" {
			body["code_provider"] = in.CodeProvider
		}
		if in.PublicRead != nil {
			body["public_read"] = *in.PublicRead
		}
		if in.IndexMode != "" {
			body["index_mode"] = in.IndexMode
		}
		if len(in.PathGroups) > 0 {
			body["path_groups"] = in.PathGroups
		}
		policy := map[string]any{"branches": append([]string{}, in.Branches...)}
		if in.DefaultBranch != nil {
			policy["default_branch"] = *in.DefaultBranch
		} else if len(in.Branches) == 0 {
			policy["default_branch"] = true
		}
		if in.RetentionDays > 0 {
			policy["days"] = in.RetentionDays
		}
		if in.RetentionCount > 0 {
			policy["count"] = in.RetentionCount
		}
		body["policy"] = policy
		if in.SyncIntervalMinutes > 0 {
			body["sync_interval_minutes"] = in.SyncIntervalMinutes
		}
		if in.GitTimeoutMinutes > 0 {
			body["git_timeout_minutes"] = in.GitTimeoutMinutes
		}
		if len(in.Tags) > 0 {
			body["tags"] = in.Tags
		}
		if in.ManualUpdates {
			body["manual_updates"] = true
		}
		return c.do("POST", "/api/admin/v1/repos", nil, body, map[string]string{"Idempotency-Key": newKey()})
	})
	addManaged(server, api, "repository_settings", "Read or change a repository's settings exactly like its Settings tab: update previews the impact and saves in one call; the result includes the impact preview and any warnings.", func(c apiCall, in settingsInput) (any, error) {
		current, err := c.do("GET", "/api/admin/v1/repo", repoQuery(in.Repo), nil, nil)
		if err != nil || in.Action == "get" {
			return current, err
		}
		if in.Action == "resume_updates" {
			return c.do("POST", "/api/admin/v1/repo/resume-updates", repoQuery(in.Repo), map[string]any{}, nil)
		}
		if in.Action != "update" {
			return nil, fmt.Errorf("action must be get, update or resume_updates")
		}
		body, err := SettingsUpdate(current, in.Changes)
		if err != nil {
			return nil, err
		}
		preview, err := c.do("POST", "/api/admin/v1/repo/preview", repoQuery(in.Repo), body, nil)
		if err != nil {
			return nil, err
		}
		body["preview"] = preview["preview"]
		saved, err := c.do("PATCH", "/api/admin/v1/repo", repoQuery(in.Repo), body, map[string]string{"If-Match": etag(preview["revision"])})
		if err != nil {
			return nil, err
		}
		return map[string]any{"impact": preview, "saved": saved}, nil
	})
	addManaged(server, api, "repository_jobs", "List a repository's jobs (with the preparation audit for managers), cancel one, retry (re-queue sync or index), or index an observed commit of a watched branch, as on its Jobs tab. Repository managers and administrators.", func(c apiCall, in jobsInput) (any, error) {
		q := repoQuery(in.Repo)
		switch in.Action {
		case "list":
			row, err := c.do("GET", "/v1/repo/availability", q, nil, nil)
			if err != nil {
				return nil, err
			}
			out := map[string]any{"jobs": row["jobs"], "job_failures": row["job_failures"], "sync_checks": row["sync_checks"]}
			if audit, ok := row["prepare_audit"]; ok {
				// Preparation requests, for managers and administrators.
				out["prepare_audit"] = audit
			}
			return out, nil
		case "cancel":
			return c.do("POST", "/api/admin/v1/repo/jobs/cancel", q, map[string]any{"job_id": in.JobID}, nil)
		case "retry":
			kind := in.Kind
			if kind == "" {
				kind = "sync"
			}
			body := map[string]any{"kind": kind, "commit": in.Commit}
			if in.Group != "" {
				body["group"] = in.Group
			}
			return c.do("POST", "/api/admin/v1/repo/prepare", q, body, map[string]string{"Idempotency-Key": newKey()})
		case "index":
			preview, err := c.do("POST", "/api/admin/v1/repo/index/preview", q, map[string]any{"branch": in.Branch, "commit": in.Commit}, nil)
			if err != nil {
				return nil, err
			}
			return c.do("POST", "/api/admin/v1/repo/index", q, map[string]any{"branch": in.Branch, "commit": in.Commit, "preview": preview["preview"]}, map[string]string{"If-Match": etag(preview["revision"]), "Idempotency-Key": newKey()})
		}
		return nil, fmt.Errorf("action must be list, cancel, retry or index")
	})
	addManaged(server, api, "personal_settings", "The token owner's own settings, as in User settings: API tokens, code-host credentials (PAT).", func(c apiCall, in personalInput) (any, error) {
		switch in.Action {
		case "tokens_list":
			return c.do("GET", "/auth/api-keys", url.Values{"limit": {"100"}}, nil, nil)
		case "token_create":
			body := map[string]any{"name": in.Name}
			if in.ExpiresAt != "" {
				body["expires_at"] = in.ExpiresAt
			}
			return c.do("POST", "/auth/api-keys", nil, body, nil)
		case "token_delete":
			return c.do("DELETE", "/auth/api-keys/"+url.PathEscape(in.ID), nil, nil, nil)
		case "credentials_get":
			return c.do("GET", "/auth/code-credentials", nil, nil, nil)
		case "credential_set", "credential_clear":
			return setCredential(c, "/auth/code-credentials", in.Kind, in.Token, in.ExpiresAt, in.Action == "credential_clear")
		}
		return nil, fmt.Errorf("unknown action")
	})
	addManaged(server, api, "site_settings", "Site settings (administrators), as on the Settings page: repository_defaults, access (public_read, allow_user_repositories), code_source and reader_prepare (ordinary readers' content preparation: enabled, limits, share, retention days).", func(c apiCall, in siteSettingsInput) (any, error) {
		all, err := c.do("GET", "/api/admin/settings", nil, nil, nil)
		if err != nil || in.Action == "get" {
			return all, err
		}
		sections, _ := all["sections"].(map[string]any)
		section, _ := sections[in.Section].(map[string]any)
		if section == nil {
			return nil, fmt.Errorf("unknown section %q", in.Section)
		}
		values, _ := section["values"].(map[string]any)
		merged := map[string]any{}
		for k, v := range values {
			merged[k] = v
		}
		for k, v := range in.Values {
			merged[k] = v
		}
		return c.do("PATCH", "/api/admin/settings/"+url.PathEscape(in.Section), nil, map[string]any{"revision": section["revision"], "values": merged}, nil)
	})
	addManaged(server, api, "site_admin", "Site administration (administrators), as on the Users, Settings and Status pages: users and roles, site-wide code credentials, query errors, clearing finished jobs, cluster status and service logs of all instances.", func(c apiCall, in siteAdminInput) (any, error) {
		switch in.Action {
		case "users_list":
			q := url.Values{"limit": {"100"}}
			if in.Query != "" {
				q.Set("q", in.Query)
			}
			if in.After != "" {
				q.Set("cursor", in.After)
			}
			return c.do("GET", "/auth/admin/users", q, nil, nil)
		case "user_role":
			expected := "user"
			if in.Role == "user" {
				expected = "admin"
			}
			return c.do("PATCH", "/auth/admin/users/"+url.PathEscape(in.UserID)+"/role", nil, map[string]any{"role": in.Role, "expected_role": expected}, nil)
		case "global_credentials_get":
			return c.do("GET", "/api/admin/settings/code-credentials", nil, nil, nil)
		case "global_credential_set", "global_credential_clear":
			return setCredential(c, "/api/admin/settings/code-credentials", in.Kind, in.Token, "", in.Action == "global_credential_clear")
		case "query_errors":
			q := url.Values{}
			if in.After != "" {
				q.Set("after", in.After)
			}
			if in.Repo != "" {
				q.Set("repo", in.Repo)
			}
			if in.Limit > 0 {
				q.Set("limit", strconv.Itoa(in.Limit))
			}
			return c.do("GET", "/api/admin/settings/query-errors", q, nil, nil)
		case "query_error":
			return c.do("GET", "/api/admin/settings/query-errors", url.Values{"id": {in.ID}}, nil, nil)
		case "clear_jobs":
			return c.do("POST", "/api/admin/settings/jobs/clear", nil, map[string]any{"confirm": "CLEAR_FINISHED_JOBS", "success": in.ClearSuccess, "failed": in.ClearFailed}, nil)
		case "cluster":
			return c.do("GET", "/api/admin/v1/cluster", nil, nil, nil)
		case "instances":
			return c.do("GET", "/api/admin/v1/instances", nil, nil, nil)
		case "statistics":
			q := url.Values{}
			if in.Window > 0 {
				q.Set("window", fmt.Sprint(in.Window))
			}
			return c.do("GET", "/api/admin/v1/statistics", q, nil, nil)
		case "logs":
			q := url.Values{}
			if in.Hours > 0 {
				q.Set("hours", strconv.Itoa(in.Hours))
			}
			if in.Level != "" {
				q.Set("level", in.Level)
			}
			if in.Limit > 0 {
				q.Set("limit", strconv.Itoa(in.Limit))
			}
			if in.Msg != "" {
				q.Set("msg", in.Msg)
			}
			if in.Contains != "" {
				q.Set("contains", in.Contains)
			}
			if in.Access {
				q.Set("category", "access")
			}
			return c.do("GET", "/api/admin/v1/logs", q, nil, nil)
		}
		return nil, fmt.Errorf("unknown action")
	})
}

// setCredential reads the credential's revision first, as the settings page does.
func setCredential(c apiCall, path, kind, token, expires string, clear bool) (any, error) {
	all, err := c.do("GET", path, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	current, _ := all[kind].(map[string]any)
	if current == nil {
		return nil, fmt.Errorf("unknown credential kind %q", kind)
	}
	body := map[string]any{"kind": kind, "revision": current["revision"], "clear": clear}
	if !clear {
		body["token"] = token
		if expires != "" {
			body["expires_at"] = expires
		}
	}
	return c.do("PUT", path, nil, body, nil)
}

// SettingsUpdate builds the complete settings body (the API takes the full
// state) from the current repository and the requested changes. The CLI
// uses the same field names.
func SettingsUpdate(current map[string]any, changes map[string]any) (map[string]any, error) {
	policy, _ := current["policy"].(map[string]any)
	if policy == nil {
		policy = map[string]any{}
	}
	p := map[string]any{"branches": policy["branches"], "default_branch": policy["default_branch"] == true, "days": policy["days"], "count": policy["count"]}
	if p["branches"] == nil {
		p["branches"] = []any{}
	}
	body := map[string]any{"enabled": current["enabled"] == true, "deleted": false}
	for _, k := range []string{"pinned_commits", "max_storage_bytes", "git_timeout_minutes", "public_read", "path_groups", "sync_interval_minutes", "index_symlinks", "index_generated"} {
		if v, ok := current[k]; ok && v != nil {
			body[k] = v
		}
	}
	// 0 means "unset": the default storage budget (1 TiB), or no recorded
	// interval (older repositories); the API rejects 0, so leave them unchanged.
	for _, k := range []string{"max_storage_bytes", "sync_interval_minutes"} {
		if n, ok := body[k].(float64); ok && n == 0 {
			delete(body, k)
		}
	}
	if _, ok := body["index_symlinks"]; !ok {
		body["index_symlinks"] = true
	}
	if _, ok := body["index_generated"]; !ok {
		body["index_generated"] = false
	}
	for k, v := range changes {
		switch k {
		case "branches", "default_branch":
			p[k] = v
		case "retention_days":
			p["days"], p["count"] = v, 0
		case "retention_count":
			p["count"], p["days"] = v, 0
		case "enabled", "pinned_commits", "max_storage_bytes", "git_timeout_minutes", "public_read", "path_groups", "sync_interval_minutes", "index_symlinks", "index_generated", "manual_updates", "tags":
			body[k] = v
		default:
			return nil, fmt.Errorf("unknown setting %q", k)
		}
	}
	body["policy"] = p
	if body["path_groups"] == nil {
		delete(body, "path_groups")
	}
	return body, nil
}

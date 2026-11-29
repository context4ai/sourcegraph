// Package sitesettings owns non-secret, runtime website configuration.
// HTTP authorization belongs to the host; settings never grant management rights.
package sitesettings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/context4ai/sourcegraph/internal/codesources"
	"github.com/context4ai/sourcegraph/internal/contract"
)

const (
	RepositoryDefaultsName = "repository_defaults"
	AccessName             = "access"
	CodeSourceName         = "code_source"
	AppearanceName         = "appearance"
	GitHubProxyName        = "github_proxy"
	StorageName            = "storage"
	ReaderPrepareName      = "reader_prepare"
	Collection             = "sourcegraph_site_settings"
	// JSON consumers must be able to round-trip revisions exactly.
	maxRevision int64 = 9007199254740991
)

var (
	ErrConflict    = errors.New("site settings revision conflict")
	ErrUnavailable = errors.New("site settings storage unavailable")
)

type RepositoryDefaults struct {
	GitTimeoutMinutes int    `json:"git_timeout_minutes"`
	RetentionMode     string `json:"retention_mode"`
	RetentionDays     int    `json:"retention_days"`
	RetentionCount    int    `json:"retention_count"`
}
type Access struct {
	PublicRead           bool   `json:"public_read"`
	AllowRegistration    bool   `json:"allow_registration"`
	RegistrationNoticeZH string `json:"registration_notice_zh"`
	RegistrationNoticeEN string `json:"registration_notice_en"`
	// AllowUserRepositories lets any signed-in user register repositories and
	// manage those they create. Absent in older records, which keeps it off.
	AllowUserRepositories bool `json:"allow_user_repositories"`
}

// CodeSource holds website values for the editable code source; empty fields inherit defaults.
type CodeSource struct {
	Name     string `json:"name"`
	Host     string `json:"host"`
	Username string `json:"username"`
}

// Appearance: the site name shown in the page header; empty shows "Sourcegraph".
type Appearance struct {
	SiteName string `json:"site_name"`
}
type AppearanceSection struct {
	Metadata
	Values Appearance `json:"values"`
}

// GitHubProxy: proxy environment for Git commands of GitHub repositories
// (sites that cannot reach GitHub directly). Off by default.
type GitHubProxy struct {
	Enabled bool   `json:"enabled"`
	Env     string `json:"env"`
}

// Storage: the capacity allocated to this service on its shared storage. The
// file system may report a far larger nominal size (network storage), so the
// allocation is configured; it bounds the global write guard and is shown on
// the operations page.
type Storage struct {
	CapacityGiB int64 `json:"capacity_gib"`
}

// DefaultStorageCapacityGiB is the allocation when none is configured (10 T).
const DefaultStorageCapacityGiB = 10000

type StorageSection struct {
	Metadata
	Values Storage `json:"values"`
}

// ReaderPrepareSection: content preparation by ordinary readers (see
// contract.ReaderPrepare). Absent records use contract.DefaultReaderPrepare.
type ReaderPrepareSection struct {
	Metadata
	Values contract.ReaderPrepare `json:"values"`
}

type GitHubProxySection struct {
	Metadata
	Values GitHubProxy `json:"values"`
}

// DefaultGitHubProxyEnv is the proxy filled in before an administrator sets
// one: none.
const DefaultGitHubProxyEnv = ""

var proxyKeys = map[string]bool{"http_proxy": true, "https_proxy": true, "all_proxy": true, "no_proxy": true}

// ParseProxyEnv reads KEY=VALUE lines (an optional "export " prefix, blank
// lines and # comments allowed) and returns the environment for Git, each key
// in lower and upper case.
func ParseProxyEnv(text string) ([]string, error) {
	var env []string
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if len(text) > 4096 || len(lines) > 20 {
		return nil, errors.New("at most 20 lines and 4096 characters")
	}
	for n, line := range lines {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "export "))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key, value = strings.ToLower(strings.TrimSpace(key)), strings.Trim(strings.TrimSpace(value), `"'`)
		if !ok || !proxyKeys[key] || value == "" || strings.ContainsAny(value, " \t") {
			return nil, fmt.Errorf("line %d: use http_proxy, https_proxy, all_proxy or no_proxy=VALUE", n+1)
		}
		if key != "no_proxy" {
			u, err := url.Parse(value)
			if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "socks5" && u.Scheme != "socks5h") {
				return nil, fmt.Errorf("line %d: %s must be an http, https or socks5 URL", n+1, key)
			}
		}
		env = append(env, key+"="+value, strings.ToUpper(key)+"="+value)
	}
	return env, nil
}

type Metadata struct {
	Revision  int64     `json:"revision"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by"`
}
type RepositorySection struct {
	Metadata
	Values RepositoryDefaults `json:"values"`
}
type AccessSection struct {
	Metadata
	Values Access `json:"values"`
}
type CodeSourceSection struct {
	Metadata
	Values CodeSource `json:"values"`
}
type Snapshot struct {
	RepositoryDefaults RepositorySection    `json:"repository_defaults"`
	Access             AccessSection        `json:"access"`
	CodeSource         CodeSourceSection    `json:"code_source"`
	Appearance         AppearanceSection    `json:"appearance"`
	GitHubProxy        GitHubProxySection   `json:"github_proxy"`
	Storage            StorageSection       `json:"storage"`
	ReaderPrepare      ReaderPrepareSection `json:"reader_prepare"`
}

// Record is one CAS-protected section. Values contain validated JSON scalars only.
// Mongo stores them as an object so operators can inspect the actual settings.
type Record struct {
	Name      string         `json:"-" bson:"_id"`
	Revision  int64          `json:"revision" bson:"revision"`
	Values    map[string]any `json:"values" bson:"values"`
	UpdatedAt time.Time      `json:"updated_at" bson:"updated_at"`
	UpdatedBy string         `json:"updated_by" bson:"updated_by"`
}

type Store interface {
	// Ensure inserts only absent records. Existing settings always win over seeds.
	Ensure(context.Context, Record) error
	Load(context.Context) ([]Record, error)
	Replace(context.Context, Record, int64) error
}

func validSection(section string) bool {
	return section == RepositoryDefaultsName || section == AccessName || section == CodeSourceName || section == AppearanceName || section == GitHubProxyName || section == StorageName || section == ReaderPrepareName
}

func decodeValues(section string, data []byte) (map[string]any, error) {
	switch section {
	case RepositoryDefaultsName:
		v := RepositoryDefaults{GitTimeoutMinutes: 15}
		if contract.DecodeObject(data, &v) != nil || (v.RetentionMode != "days" && v.RetentionMode != "count") || v.RetentionDays < 1 || v.RetentionDays > 365 || v.RetentionCount < 1 || v.RetentionCount > 4096 {
			return nil, contract.Fail("INVALID_SETTINGS", "Use retention_mode days or count, retention_days 1..365 and retention_count 1..4096; all fields are required.", 400)
		}
		if v.GitTimeoutMinutes != 15 && v.GitTimeoutMinutes != 30 && v.GitTimeoutMinutes != 45 && v.GitTimeoutMinutes != 60 {
			return nil, contract.Fail("INVALID_SETTINGS", "Git timeout must be 15, 30, 45 or 60 minutes.", 400)
		}
		return map[string]any{"git_timeout_minutes": v.GitTimeoutMinutes, "retention_mode": v.RetentionMode, "retention_days": v.RetentionDays, "retention_count": v.RetentionCount}, nil
	case AccessName:
		var input struct {
			PublicRead            *bool  `json:"public_read"`
			AllowRegistration     bool   `json:"allow_registration"`
			RegistrationNoticeZH  string `json:"registration_notice_zh"`
			RegistrationNoticeEN  string `json:"registration_notice_en"`
			AllowUserRepositories bool   `json:"allow_user_repositories"`
		}
		if contract.DecodeObject(data, &input) != nil || input.PublicRead == nil || len(input.RegistrationNoticeZH) > 4096 || len(input.RegistrationNoticeEN) > 4096 {
			return nil, contract.Fail("INVALID_SETTINGS", "Provide public_read, allow_registration and notices of at most 4096 bytes.", 400)
		}
		if input.RegistrationNoticeZH == "" {
			input.RegistrationNoticeZH = DefaultNoticeZH
		}
		if input.RegistrationNoticeEN == "" {
			input.RegistrationNoticeEN = DefaultNoticeEN
		}
		return map[string]any{"public_read": *input.PublicRead, "allow_registration": input.AllowRegistration, "registration_notice_zh": input.RegistrationNoticeZH, "registration_notice_en": input.RegistrationNoticeEN, "allow_user_repositories": input.AllowUserRepositories}, nil
	case CodeSourceName:
		var v CodeSource
		if contract.DecodeObject(data, &v) != nil {
			return nil, contract.Fail("INVALID_SETTINGS", "Provide name, host and username as strings.", 400)
		}
		if err := codesources.ValidateSettings(codesources.Override{Name: v.Name, Host: v.Host, Username: v.Username}); err != nil {
			return nil, err
		}
		host, _ := codesources.NormalizeHost(v.Host)
		return map[string]any{"name": v.Name, "host": host, "username": v.Username}, nil
	case AppearanceName:
		var v Appearance
		if contract.DecodeObject(data, &v) != nil || len([]rune(strings.TrimSpace(v.SiteName))) > 40 {
			return nil, contract.Fail("INVALID_SETTINGS", "Provide site_name as a string of at most 40 characters (empty shows Sourcegraph).", 400)
		}
		return map[string]any{"site_name": strings.TrimSpace(v.SiteName)}, nil
	case GitHubProxyName:
		var input struct {
			Enabled *bool   `json:"enabled"`
			Env     *string `json:"env"`
		}
		if contract.DecodeObject(data, &input) != nil || input.Enabled == nil || input.Env == nil {
			return nil, contract.Fail("INVALID_SETTINGS", "Provide enabled (boolean) and env (proxy lines).", 400)
		}
		env := strings.TrimSpace(*input.Env)
		if _, err := ParseProxyEnv(env); err != nil {
			return nil, contract.Fail("INVALID_SETTINGS", "Proxy lines: "+err.Error()+".", 400)
		}
		if *input.Enabled && env == "" {
			return nil, contract.Fail("INVALID_SETTINGS", "Enter the proxy lines before enabling the proxy.", 400)
		}
		return map[string]any{"enabled": *input.Enabled, "env": env}, nil
	case StorageName:
		var input struct {
			CapacityGiB *int64 `json:"capacity_gib"`
		}
		if contract.DecodeObject(data, &input) != nil || input.CapacityGiB == nil || *input.CapacityGiB < 1 || *input.CapacityGiB > 1<<30 {
			return nil, contract.Fail("INVALID_SETTINGS", "Provide capacity_gib as a whole number of GiB, at least 1.", 400)
		}
		return map[string]any{"capacity_gib": *input.CapacityGiB}, nil
	case ReaderPrepareName:
		var input struct {
			Enabled           *bool `json:"enabled"`
			UserPerHour       *int  `json:"user_per_hour"`
			UserActive        *int  `json:"user_active"`
			RepositoryPerHour *int  `json:"repository_per_hour"`
			RepositoryActive  *int  `json:"repository_active"`
			Snapshots         *int  `json:"snapshots"`
			RetentionDays     *int  `json:"retention_days"`
		}
		in := func(v *int, low, high int) bool { return v != nil && *v >= low && *v <= high }
		if contract.DecodeObject(data, &input) != nil || input.Enabled == nil || !in(input.UserPerHour, 1, 1000) || !in(input.UserActive, 1, 100) || !in(input.RepositoryPerHour, 1, 1000) || !in(input.RepositoryActive, 1, 100) || !in(input.Snapshots, 1, 500) || !in(input.RetentionDays, 1, 30) {
			return nil, contract.Fail("INVALID_SETTINGS", "Provide enabled (boolean), user_per_hour and repository_per_hour 1..1000, user_active and repository_active 1..100, snapshots 1..500 and retention_days 1..30; all fields are required.", 400)
		}
		return map[string]any{"enabled": *input.Enabled, "user_per_hour": *input.UserPerHour, "user_active": *input.UserActive, "repository_per_hour": *input.RepositoryPerHour, "repository_active": *input.RepositoryActive, "snapshots": *input.Snapshots, "retention_days": *input.RetentionDays}, nil
	default:
		return nil, contract.Fail("SETTINGS_SECTION_NOT_FOUND", "Unknown settings section.", 404)
	}
}

func assign(out *Snapshot, section string, meta Metadata, values map[string]any) {
	switch section {
	case RepositoryDefaultsName:
		out.RepositoryDefaults = RepositorySection{Metadata: meta, Values: RepositoryDefaults{values["git_timeout_minutes"].(int), values["retention_mode"].(string), values["retention_days"].(int), values["retention_count"].(int)}}
	case AccessName:
		out.Access = AccessSection{Metadata: meta, Values: Access{PublicRead: values["public_read"].(bool), AllowRegistration: values["allow_registration"].(bool), RegistrationNoticeZH: values["registration_notice_zh"].(string), RegistrationNoticeEN: values["registration_notice_en"].(string), AllowUserRepositories: values["allow_user_repositories"].(bool)}}
	case CodeSourceName:
		out.CodeSource = CodeSourceSection{Metadata: meta, Values: CodeSource{values["name"].(string), values["host"].(string), values["username"].(string)}}
	case AppearanceName:
		out.Appearance = AppearanceSection{Metadata: meta, Values: Appearance{values["site_name"].(string)}}
	case GitHubProxyName:
		out.GitHubProxy = GitHubProxySection{Metadata: meta, Values: GitHubProxy{values["enabled"].(bool), values["env"].(string)}}
	case StorageName:
		out.Storage = StorageSection{Metadata: meta, Values: Storage{values["capacity_gib"].(int64)}}
	case ReaderPrepareName:
		out.ReaderPrepare = ReaderPrepareSection{Metadata: meta, Values: contract.ReaderPrepare{Enabled: values["enabled"].(bool), UserPerHour: values["user_per_hour"].(int), UserActive: values["user_active"].(int), RepositoryPerHour: values["repository_per_hour"].(int), RepositoryActive: values["repository_active"].(int), Snapshots: values["snapshots"].(int), RetentionDays: values["retention_days"].(int)}}
	}
}

func snapshot(records []Record) (Snapshot, error) {
	var out Snapshot
	seen := map[string]bool{}
	for _, r := range records {
		if !validSection(r.Name) || seen[r.Name] || r.Revision < 1 || r.Revision > maxRevision || r.UpdatedAt.IsZero() || r.UpdatedBy == "" {
			return out, errors.New("invalid site settings record")
		}
		seen[r.Name] = true
		raw, err := json.Marshal(r.Values)
		if err != nil {
			return out, errors.New("invalid site settings values")
		}
		values, err := decodeValues(r.Name, raw)
		if err != nil {
			return out, errors.New("invalid persisted site settings")
		}
		assign(&out, r.Name, Metadata{r.Revision, r.UpdatedAt, r.UpdatedBy}, values)
	}
	// The three original sections are required; later ones are optional so a
	// database written before they existed still loads (defaults).
	if !seen[GitHubProxyName] {
		out.GitHubProxy.Values = GitHubProxy{Enabled: false, Env: DefaultGitHubProxyEnv}
	}
	if !seen[StorageName] {
		out.Storage.Values = Storage{CapacityGiB: DefaultStorageCapacityGiB}
	}
	if !seen[ReaderPrepareName] {
		out.ReaderPrepare.Values = contract.DefaultReaderPrepare
	}
	if !seen[RepositoryDefaultsName] || !seen[AccessName] || !seen[CodeSourceName] {
		return out, errors.New("site settings sections are incomplete")
	}
	return out, nil
}

const DefaultNoticeZH = "当前站点为演示，关闭其他用户注册，请访问 GitHub 项目了解更多。"
const DefaultNoticeEN = "This site is a demo. Registration is closed to other users. Visit the GitHub project to learn more."

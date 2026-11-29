package sitesettings

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/context4ai/sourcegraph/internal/codesources"
	"github.com/context4ai/sourcegraph/internal/contract"
)

type Service struct {
	store   Store
	mu      sync.Mutex
	current atomic.Pointer[Snapshot]
	// loaded is when current was last read from the database. Several
	// instances share the settings, so each use reads them again unless they
	// were read within readInterval (one request uses them several times).
	loaded    atomic.Int64
	reloading sync.Mutex
}

const readInterval = time.Second

// New loads a complete validated snapshot before exposing the service. The seed
// affects absent documents only; a failed initial load fails initialization.
func New(ctx context.Context, store Store, publicReadSeed bool) (*Service, error) {
	if store == nil {
		return nil, errors.New("site settings store is required")
	}
	s := &Service{store: store}
	now := time.Now().UTC()
	records := []Record{
		{Name: RepositoryDefaultsName, Revision: 1, Values: map[string]any{"git_timeout_minutes": 15, "retention_mode": "days", "retention_days": 30, "retention_count": 20}, UpdatedAt: now, UpdatedBy: "system:bootstrap"},
		{Name: AccessName, Revision: 1, Values: map[string]any{"public_read": publicReadSeed, "allow_registration": false, "registration_notice_zh": DefaultNoticeZH, "registration_notice_en": DefaultNoticeEN, "allow_user_repositories": false}, UpdatedAt: now, UpdatedBy: "system:bootstrap"},
		{Name: CodeSourceName, Revision: 1, Values: map[string]any{"name": "", "host": "", "username": ""}, UpdatedAt: now, UpdatedBy: "system:bootstrap"},
		{Name: AppearanceName, Revision: 1, Values: map[string]any{"site_name": ""}, UpdatedAt: now, UpdatedBy: "system:bootstrap"},
		{Name: GitHubProxyName, Revision: 1, Values: map[string]any{"enabled": false, "env": DefaultGitHubProxyEnv}, UpdatedAt: now, UpdatedBy: "system:bootstrap"},
		{Name: StorageName, Revision: 1, Values: map[string]any{"capacity_gib": int64(DefaultStorageCapacityGiB)}, UpdatedAt: now, UpdatedBy: "system:bootstrap"},
		{Name: ReaderPrepareName, Revision: 1, Values: readerPrepareValues(contract.DefaultReaderPrepare), UpdatedAt: now, UpdatedBy: "system:bootstrap"},
	}
	for _, r := range records {
		if err := store.Ensure(ctx, r); err != nil {
			return nil, errors.New("site settings initialization failed")
		}
	}
	if err := s.Refresh(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// Snapshot returns a value copy; callers cannot mutate the cached policy.
// It reads the database again when the copy is older than readInterval; if
// the database is unavailable the last copy read is used.
func (s *Service) Snapshot() Snapshot {
	if time.Since(time.Unix(0, s.loaded.Load())) > readInterval && s.reloading.TryLock() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = s.Refresh(ctx)
		cancel()
		s.reloading.Unlock()
	}
	if v := s.current.Load(); v != nil {
		return *v
	}
	return Snapshot{}
}
func (s *Service) GitTimeoutMinutes() int {
	return s.Snapshot().RepositoryDefaults.Values.GitTimeoutMinutes
}

// GitHubProxyEnv is the proxy environment for GitHub Git commands, or nil when off.
func (s *Service) GitHubProxyEnv() []string {
	v := s.Snapshot().GitHubProxy.Values
	if !v.Enabled {
		return nil
	}
	env, err := ParseProxyEnv(v.Env)
	if err != nil {
		return nil
	}
	return env
}

// StorageCapacity is the storage allocated to this service, and whether an
// administrator set it (false: the default).
func (s *Service) StorageCapacity() (uint64, bool) {
	section := s.Snapshot().Storage
	gib := section.Values.CapacityGiB
	if gib < 1 {
		gib = DefaultStorageCapacityGiB
	}
	return uint64(gib) << 30, section.Revision > 1
}

// ReaderPrepare is the current bound on content preparation by ordinary readers.
func (s *Service) ReaderPrepare() contract.ReaderPrepare {
	if s == nil {
		return contract.ReaderPrepare{}
	}
	return s.Snapshot().ReaderPrepare.Values
}

func readerPrepareValues(v contract.ReaderPrepare) map[string]any {
	return map[string]any{"enabled": v.Enabled, "user_per_hour": v.UserPerHour, "user_active": v.UserActive, "repository_per_hour": v.RepositoryPerHour, "repository_active": v.RepositoryActive, "snapshots": v.Snapshots, "retention_days": v.RetentionDays}
}

func (s *Service) PublicRead() bool { return s.Snapshot().Access.Values.PublicRead }

// AllowUserRepositories reports whether ordinary signed-in users may register repositories.
func (s *Service) AllowUserRepositories() bool {
	return s != nil && s.Snapshot().Access.Values.AllowUserRepositories
}

// CodeSourceOverride exposes the website layer of the editable code source.
func (s *Service) CodeSourceOverride() codesources.Override {
	v := s.Snapshot().CodeSource.Values
	return codesources.Override{Name: v.Name, Host: v.Host, Username: v.Username}
}

// Refresh never replaces a valid cache with an error, corrupt record or older
// revision. Query authorization reads the atomic cache without database I/O.
func (s *Service) Refresh(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.store.Load(ctx)
	if err != nil {
		return errors.New("site settings refresh failed")
	}
	next, err := snapshot(rows)
	if err != nil {
		return err
	}
	if old := s.current.Load(); old != nil && (next.RepositoryDefaults.Revision < old.RepositoryDefaults.Revision || next.Access.Revision < old.Access.Revision || next.CodeSource.Revision < old.CodeSource.Revision) {
		return errors.New("site settings revision moved backwards")
	}
	s.current.Store(&next)
	s.loaded.Store(time.Now().UnixNano())
	return nil
}

// cached is the last copy without reading the database (callers holding mu).
func (s *Service) cached() Snapshot {
	if v := s.current.Load(); v != nil {
		return *v
	}
	return Snapshot{}
}

func (s *Service) RunRefresh(ctx context.Context, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			budget, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := s.Refresh(budget)
			cancel()
			if err != nil && ctx.Err() == nil {
				log.Warn("site settings refresh failed; retaining last known configuration")
			}
		}
	}
}

// Update uses the caller's exact revision. A conflicting or uncertain write must
// be reloaded by the caller; no automatic retry can overwrite another admin.
func (s *Service) Update(ctx context.Context, section string, revision int64, data []byte, actor string) (Record, error) {
	if !validSection(section) {
		return Record{}, contract.Fail("SETTINGS_SECTION_NOT_FOUND", "Unknown settings section.", 404)
	}
	if revision < 1 || revision >= maxRevision {
		return Record{}, contract.Fail("INVALID_SETTINGS_REVISION", "Provide the current positive settings revision.", 400)
	}
	if strings.TrimSpace(actor) == "" || len(actor) > 512 {
		return Record{}, contract.Fail("SETTINGS_ACTOR_REQUIRED", "An authenticated administrator actor is required.", 403)
	}
	values, err := decodeValues(section, data)
	if err != nil {
		return Record{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.cached()
	if section == RepositoryDefaultsName {
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(data, &fields) // decodeValues has already validated the object.
		if _, present := fields["git_timeout_minutes"]; !present {
			values["git_timeout_minutes"] = next.RepositoryDefaults.Values.GitTimeoutMinutes
		}
	}
	if next.Access.Revision == 0 || next.RepositoryDefaults.Revision == 0 || next.CodeSource.Revision == 0 {
		return Record{}, contract.Fail("SETTINGS_UNAVAILABLE", "Site settings are not initialized.", 503)
	}
	knownRevision := next.Access.Revision
	switch section {
	case RepositoryDefaultsName:
		knownRevision = next.RepositoryDefaults.Revision
	case CodeSourceName:
		knownRevision = next.CodeSource.Revision
	case AppearanceName:
		knownRevision = next.Appearance.Revision
	case GitHubProxyName:
		knownRevision = next.GitHubProxy.Revision
	case StorageName:
		knownRevision = next.Storage.Revision
	case ReaderPrepareName:
		knownRevision = next.ReaderPrepare.Revision
	}
	if revision < knownRevision {
		return Record{}, contract.Fail("SETTINGS_REVISION_CONFLICT", "Settings changed; reload this section before saving.", 412)
	}
	r := Record{Name: section, Revision: revision + 1, Values: values, UpdatedAt: time.Now().UTC(), UpdatedBy: actor}
	if err = s.store.Replace(ctx, r, revision); err != nil {
		if errors.Is(err, ErrConflict) {
			return Record{}, contract.Fail("SETTINGS_REVISION_CONFLICT", "Settings changed; reload this section and review your values before saving again.", 412)
		}
		return Record{}, contract.Fail("SETTINGS_UNAVAILABLE", "Save result could not be confirmed. Reload settings before retrying.", 503)
	}
	assign(&next, section, Metadata{r.Revision, r.UpdatedAt, r.UpdatedBy}, values)
	s.current.Store(&next)
	return r, nil
}

// Package service is the common execution boundary for HTTP, MCP and workers.
package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/context4ai/sourcegraph/internal/codecredentials"
	"github.com/context4ai/sourcegraph/internal/codesources"
	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/gitstore"
	"github.com/context4ai/sourcegraph/internal/identity"
	"github.com/context4ai/sourcegraph/internal/indexer"
	"github.com/context4ai/sourcegraph/internal/querylog"
	"github.com/context4ai/sourcegraph/internal/sqlstore"
	"github.com/context4ai/sourcegraph/internal/unindexed"
	"github.com/context4ai/sourcegraph/internal/wasmplugin"
	"github.com/context4ai/sourcegraph/internal/zoektclient"
	"go.mongodb.org/mongo-driver/mongo"
)

type Store interface {
	control.Store
	NextGeneration(context.Context) (uint32, error)
}
type Service struct {
	// ManagerNames turns user IDs into display names ("Name (email prefix)")
	// for messages; nil names nobody.
	ManagerNames      func(context.Context, []string) []string
	gitTimeoutDefault func() int
	githubProxy       func() []string
	linkManifests     linkManifestCache
	// readerStats is the Git store whose reader pool Statistics reports;
	// it is read without s.mu.
	readerStats atomic.Pointer[gitstore.Store]
	// raw bounds concurrent raw reads (context_read.go).
	raw             chan struct{}
	rawOnce         sync.Once
	Plugins         *wasmplugin.Host
	pluginSnapshots sync.RWMutex
	pluginCache     pluginCacheState
	QueryLogs       *querylog.Log
	Credentials     *codecredentials.Manager
	// AccessCheck replaces the remote probe of CheckAccess in tests.
	AccessCheck      func(ctx context.Context, name, provider string) error
	diskWake         chan struct{}
	diskWakeOnce     sync.Once
	storage          storageSlot
	collection       collectionState
	metrics          Metrics
	preparation      sync.RWMutex
	repositoryWorkMu sync.Mutex
	repositoryWork   map[string]bool
	jobCancels       map[string]context.CancelFunc
	// Frozen: the site is read-only for a migration; credentials are not renewed.
	Frozen bool
	// MemoryLimitBytes is the memory an instance is sized for, shown on the
	// status page (0: the container's cgroup limit when there is one).
	MemoryLimitBytes    uint64
	DB                  Store
	Git                 *gitstore.Store
	Engine              *zoektclient.Client
	Builder             indexer.Builder
	Root, Helper, Token string
	MinFree             uint64
	mu                  sync.RWMutex
	refState            refManager
	gitReclaimRunning   atomic.Bool
	boot                string
	lock                *os.File
	instance            string
	localScratch        string
	// unindexed admits unindexed searches; unindexedScan replaces the
	// isolated scan in tests.
	unindexed unindexedGate
	// storageCapacity reads the configured storage allocation; storageSummary
	// is the leader's latest cluster-wide storage summary.
	storageCapacity func() (uint64, bool)
	storageSummary  atomic.Pointer[StorageSummary]
	// Hybrid search: its gate, cache and in-flight change computations.
	hybridOnce, hybridOnce2, hybridOnce3 sync.Once
	hybridSlots                          chan struct{}
	hybridLRU                            *hybridLRU
	hybridCalls                          *hybridGroup
	unindexedScan                        func(context.Context, unindexed.Request) (unindexed.Result, error)
	// fixedStorage: the data root is fixed by deployment and shared; the
	// storage-switching API and per-host storage identity are disabled.
	fixedStorage  bool
	authority     Authority
	files         *metricsFiles
	draining      atomic.Bool
	clusterStatus func() any
	workCancels   map[string][]context.CancelFunc
	interrupted   map[string]bool
	// readerPrepare reads the reader preparation setting; readerLimit counts
	// each user's reader tasks; Serving reports how many instances share the
	// traffic (nil: one).
	readerPrepare func() contract.ReaderPrepare
	readerLimit   readerRate
	Serving       func() int
}

// Options select how the service shares its data root.
type Options struct {
	// Instance names this process on a data root shared by several Pods
	// (normally the Pod name). Empty keeps the single-host behaviour: an
	// exclusive instance.lock and startup cleanup of the whole root's scratch.
	Instance string
	// LocalScratch is a local-disk directory for scratch that never needs to
	// be shared (ref catalog downloads). Defaults under the data root.
	LocalScratch string
}

func New(db Store, root, helper, token string) (*Service, error) {
	return NewWithOptions(db, root, helper, token, Options{})
}

// NewWithOptions on a shared root never takes the root lock and only removes
// this instance's own scratch: other Pods' stages may be live.
func NewWithOptions(db Store, root, helper, token string, o Options) (*Service, error) {
	g, e := gitstore.New(root)
	if e != nil {
		return nil, e
	}
	var c *zoektclient.Client
	if o.Instance != "" {
		// Shared root: search in-process, opening generations by manifest path.
		c = zoektclient.NewLocal(root)
	} else if c, e = zoektclient.New("http://127.0.0.1:6070"); e != nil {
		return nil, e
	}
	var f *os.File
	boot := ownerID(o.Instance)
	stageRoot := root
	localScratch := filepath.Join(root, "refcache")
	if o.Instance == "" {
		fd, e := syscall.Open(filepath.Join(root, "instance.lock"), syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW, 0600)
		if e != nil {
			c.Close()
			return nil, e
		}
		f = os.NewFile(uintptr(fd), "instance.lock")
		if e = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
			f.Close()
			c.Close()
			return nil, errors.New("data directory already has a preparation owner")
		}
	} else {
		if !validInstanceName(o.Instance) {
			c.Close()
			return nil, errors.New("invalid instance name")
		}
		// Scratch is per process start: a Pod restarted in place gets a new
		// directory, and the leader removes the old one when its member expires.
		stageRoot = filepath.Join(root, "instances", scratchDir(boot))
		_ = os.RemoveAll(filepath.Join(root, "instances", o.Instance)) // per-Pod layout of earlier builds
		localScratch = filepath.Join(os.TempDir(), "sourcegraph-"+o.Instance)
		if o.LocalScratch != "" {
			localScratch = o.LocalScratch
		}
	}
	closeAll := func() {
		if f != nil {
			f.Close()
		}
		c.Close()
	}
	// Index stages and ref downloads of a stopped process are scratch. On a
	// shared root only this instance's directories are cleared.
	stages, err := filepath.Glob(filepath.Join(stageRoot, ".index-stage-*"))
	if err == nil {
		for _, stage := range stages {
			if err = os.RemoveAll(stage); err != nil {
				break
			}
		}
	}
	if err == nil {
		err = os.RemoveAll(filepath.Join(localScratch, "tmp"))
	}
	if err == nil && stageRoot != root {
		err = os.MkdirAll(stageRoot, 0755)
	}
	if err != nil {
		closeAll()
		return nil, err
	}
	var credentialStore codecredentials.Store = &codecredentials.FileStore{Path: filepath.Join(root, "code-credentials.json")}
	if mongoDB, ok := db.(interface{ AuthDatabase() *mongo.Database }); ok {
		credentialStore = codecredentials.MongoStore{Collection: mongoDB.AuthDatabase().Collection("sourcegraph_code_credentials")}
	}
	if sqlDB, ok := db.(interface{ DocumentDB() *sqlstore.DB }); ok {
		credentialStore = codecredentials.SQLStore{DB: sqlDB.DocumentDB()}
	}
	credentials, err := codecredentials.New(root, credentialStore)
	if err != nil {
		closeAll()
		return nil, err
	}
	var logStore querylog.Store = &querylog.FileStore{Path: filepath.Join(root, "query-errors.json")}
	if mongoDB, ok := db.(interface{ AuthDatabase() *mongo.Database }); ok {
		logStore = querylog.MongoStore{Collection: mongoDB.AuthDatabase().Collection("sourcegraph_query_errors")}
	}
	if sqlDB, ok := db.(interface{ DocumentDB() *sqlstore.DB }); ok {
		logStore = querylog.SQLStore{DB: sqlDB.DocumentDB()}
	}
	pluginConfig, err := wasmplugin.FromEnv()
	if err != nil {
		closeAll()
		return nil, err
	}
	// The reader pool starts last: no error path above leaves it running.
	g = withReaderPool(g)
	svc := &Service{Plugins: wasmplugin.New(pluginConfig), QueryLogs: querylog.New(logStore), Credentials: credentials, metrics: Metrics{queue: make(chan observation, 4096)}, DB: db, Git: g, Engine: c, Builder: indexer.Builder{Root: root, StageRoot: stageRoot, MinFree: 10 << 30}, Root: root, Helper: helper, Token: token, MinFree: 10 << 30, boot: boot, lock: f, instance: o.Instance, localScratch: localScratch, fixedStorage: o.Instance != ""}
	svc.readerStats.Store(g)
	return svc, nil
}

// validInstanceName accepts Pod names: they become one path element.
func validInstanceName(name string) bool {
	if name == "" || len(name) > 128 || name == "." || name == ".." {
		return false
	}
	for _, c := range name {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// Instance is the shared-root instance name; empty on a single host.
func (s *Service) Instance() string { return s.instance }

func (s *Service) Close() {
	s.refState.close()
	if s.Git != nil {
		s.Git.CloseReaders()
	}
	if s.Plugins != nil {
		s.Plugins.Close()
	}
	if s.storage.previousLock != nil {
		s.storage.previousLock.Close()
	}
	if s.storage.lock != nil {
		s.storage.lock.Close()
	}
	s.Engine.Close()
	if s.lock != nil {
		s.lock.Close()
	}
}
func digest(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func requestKey(actor, key string) (string, error) {
	if len(key) < 8 || len(key) > 128 || strings.ContainsAny(key, "\r\n\x00") {
		return "", contract.Fail("INVALID_IDEMPOTENCY_KEY", "Supply an idempotency key of 8..128 characters.", 400)
	}
	return digest([]string{actor, key}), nil
}
func (s *Service) Register(ctx context.Context, name string, p control.Policy, key string) (control.Repository, error) {
	return s.RegisterWithInterval(ctx, name, p, control.DefaultSyncIntervalMinutes, key)
}

func (s *Service) RegisterWithInterval(ctx context.Context, name string, p control.Policy, interval int, key string) (control.Repository, error) {
	return s.RegisterWithOptions(ctx, name, p, interval, "full", nil, key)
}

func (s *Service) RegisterWithOptions(ctx context.Context, name string, p control.Policy, interval int, mode string, groups []control.PathGroup, key string) (control.Repository, error) {
	return s.RegisterWithVisibility(ctx, name, p, interval, mode, groups, nil, key)
}

func (s *Service) RegisterWithVisibility(ctx context.Context, name string, p control.Policy, interval int, mode string, groups []control.PathGroup, publicRead *bool, key string) (control.Repository, error) {
	return s.RegisterWithProvider(ctx, name, p, interval, mode, groups, publicRead, defaultCodeProvider, key)
}

func (s *Service) RegisterWithProvider(ctx context.Context, name string, p control.Policy, interval int, mode string, groups []control.PathGroup, publicRead *bool, provider, key string) (control.Repository, error) {
	return s.RegisterWithGitTimeout(ctx, name, p, interval, mode, groups, publicRead, provider, 0, key)
}

func (s *Service) RegisterWithGitTimeout(ctx context.Context, name string, p control.Policy, interval int, mode string, groups []control.PathGroup, publicRead *bool, provider string, timeout int, key string) (control.Repository, error) {
	return s.RegisterWithExtras(ctx, name, p, interval, mode, groups, publicRead, provider, timeout, RegisterExtras{}, key)
}

// RegisterExtras are registration choices beyond the policy and index layout.
type RegisterExtras struct {
	Tags          []string
	ManualUpdates bool
}

func (s *Service) RegisterWithExtras(ctx context.Context, name string, p control.Policy, interval int, mode string, groups []control.PathGroup, publicRead *bool, provider string, timeout int, extras RegisterExtras, key string) (control.Repository, error) {
	tags, tagErr := control.NormalizeTags(extras.Tags)
	if tagErr != nil {
		return control.Repository{}, tagErr
	}
	tags = s.canonicalTags(ctx, tags, name)
	if err := control.ValidateGitTimeout(timeout); err != nil {
		return control.Repository{}, err
	}
	if provider == "" {
		provider = defaultCodeProvider
	}
	source, known := codesources.Lookup(provider)
	if !known {
		return control.Repository{}, contract.Fail("INVALID_CODE_PROVIDER", "Choose one of the configured code sources.", 400)
	}
	if source.Host == "" {
		return control.Repository{}, contract.Fail("CODE_SOURCE_NOT_CONFIGURED", "Configure this code source's host before registering repositories.", 409)
	}
	mode, groups, configErr := control.NormalizeIndexConfig(mode, groups)
	if configErr != nil {
		return control.Repository{}, configErr
	}
	if e := control.ValidateSyncInterval(interval); e != nil {
		return control.Repository{}, e
	}
	registrationDigest := digest(struct {
		Policy              control.Policy
		SyncIntervalMinutes int
	}{p, interval})
	if mode != control.IndexModeFull {
		registrationDigest = digest([]any{p, interval, mode, groups})
	}
	if publicRead != nil && !*publicRead {
		registrationDigest = digest([]any{registrationDigest, false})
	}
	if provider != defaultCodeProvider {
		registrationDigest = digest([]any{registrationDigest, provider})
	}
	if timeout != 0 {
		registrationDigest = digest([]any{registrationDigest, timeout})
	}
	if len(tags) > 0 || extras.ManualUpdates {
		registrationDigest = digest([]any{registrationDigest, tags, extras.ManualUpdates})
	}
	if e := gitstore.ValidateRepo(name); e != nil {
		return control.Repository{}, e
	}
	if e := p.Validate(); e != nil {
		return control.Repository{}, e
	}
	k, e := requestKey(identity.Actor(ctx)+":register", key)
	if e != nil {
		return control.Repository{}, e
	}
	// A new name must be fetchable with the tokens its registration will use.
	if e := s.CheckRegistrationAccess(ctx, name, provider); e != nil {
		return control.Repository{}, e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, e := s.DB.Get(ctx, name); e == nil {
		for _, r := range existing.Receipts {
			if r.Key == k && (r.Digest == registrationDigest || (timeout == 0 && existing.GitTimeoutMinutes == 0 && (publicRead == nil || *publicRead) && mode == control.IndexModeFull && existing.EffectiveIndexMode() == mode && interval == control.DefaultSyncIntervalMinutes && existing.SyncInterval() == interval && r.Digest == digest(p))) {
				return projectRepository(s.markStorage(existing)), nil
			}
		}
		return existing, contract.Fail("REPOSITORY_EXISTS", "Repository already exists; read its revision before updating.", 409)
	} else {
		var ce *contract.Error
		if !errors.As(e, &ce) || ce.Code != "REPOSITORY_NOT_FOUND" {
			return control.Repository{}, e
		}
	}
	// Without an explicit choice a repository is public (PublicRead nil).
	r := control.Repository{GitTimeoutMinutes: timeout, CodeProvider: provider, CodeHost: source.Host, CreatorID: identity.UserID(ctx), PublicRead: publicRead, IndexMode: mode, PathGroups: groups, ID: control.ID(name), Name: name, Revision: 1, PolicyRevision: 1, Enabled: true, Policy: p, SyncIntervalMinutes: interval, ManualUpdates: extras.ManualUpdates, Tags: tags, Updated: time.Now().UTC(), Heads: map[string]string{}, Versions: []control.Version{}}
	for _, group := range r.WorkGroups() {
		groupKey := k
		if group != "" {
			groupKey = digest([]string{k, group})
		}
		_, e = r.QueueScoped("sync", "", group, groupKey, registrationDigest, identity.Actor(ctx), control.SourceManual, r.Updated)
		if e != nil {
			return r, e
		}
	}
	// The registration receipt is independent of group jobs and preserves request replay.
	if mode == control.IndexModeMonorepo {
		r.Receipts = append(r.Receipts, control.Receipt{Key: k, Digest: registrationDigest, JobID: r.Jobs[0].ID, Expires: r.Updated.Add(24 * time.Hour)})
	}
	e = s.DB.Create(ctx, r)
	return projectRepository(s.markStorage(r)), e
}
func (s *Service) Queue(ctx context.Context, name, kind, commit, key string) (control.Job, error) {
	return s.QueueGroup(ctx, name, kind, commit, "", key)
}

type Summary struct {
	CodeProvider string `json:"code_provider"`
	// ManualUpdates: updated only on request (no schedule).
	ManualUpdates            bool                  `json:"manual_updates,omitempty"`
	Tags                     []string              `json:"tags,omitempty"`
	UpdatesPaused            *control.UpdatesPause `json:"updates_paused,omitempty"`
	NextSyncAt               *time.Time            `json:"next_sync_at,omitempty"`
	DiskUsage                *control.DiskUsage    `json:"disk_usage,omitempty"`
	PublicRead               bool                  `json:"public_read"`
	DefaultBranch            string                `json:"default_branch,omitempty"`
	IndexMode                string                `json:"index_mode"`
	PathGroups               []control.PathGroup   `json:"path_groups,omitempty"`
	LastIndexedAt            time.Time             `json:"last_indexed_at,omitempty,omitzero"`
	LastIndexDurationSeconds float64               `json:"last_index_duration_seconds,omitempty"`
	SyncIntervalMinutes      int                   `json:"sync_interval_minutes"`
	StorageMissing           bool                  `json:"storage_missing"`
	ID                       string                `json:"repo_id"`
	Name                     string                `json:"name"`
	Enabled                  bool                  `json:"enabled"`
	Deleted                  bool                  `json:"deleted"`
	Policy                   control.Policy        `json:"policy"`
	Heads                    map[string]string     `json:"heads"`
	VersionCount             int                   `json:"version_count"`
	IndexedCount             int                   `json:"published_index_count"`
	ObservedAt               time.Time             `json:"observed_at"`
	// ManagerIDs feeds the signed-in catalog view; people are resolved there.
	ManagerIDs []string `json:"-"`
}

func (s *Service) Catalog(ctx context.Context, after string) ([]Summary, error) {
	rows, e := s.catalogRows(ctx, after)
	if e != nil {
		return nil, e
	}
	out := []Summary{}
	for _, r := range rows {
		r = projectRepository(s.markStorage(r))
		n := 0
		for _, v := range r.Versions {
			if v.Generation != 0 {
				n++
			}
		}
		out = append(out, Summary{CodeProvider: r.CodeProvider, ManualUpdates: r.ManualUpdates, Tags: r.Tags, UpdatesPaused: r.UpdatesPaused, NextSyncAt: s.nextSyncTime(r), DiskUsage: r.DiskUsage, PublicRead: r.AllowsAnonymous(), DefaultBranch: r.DefaultBranch, IndexMode: r.EffectiveIndexMode(), PathGroups: r.PathGroups, LastIndexedAt: r.LastIndexedAt, LastIndexDurationSeconds: r.LastIndexDurationSeconds, SyncIntervalMinutes: r.SyncInterval(), StorageMissing: r.StorageMissing, ID: r.ID, Name: r.Name, Enabled: r.Enabled, Deleted: r.Deleted, Policy: r.Policy, Heads: r.Heads, VersionCount: len(r.Versions), IndexedCount: n, ObservedAt: r.ObservedAt, ManagerIDs: r.EffectiveManagers()})
	}
	return out, nil
}

func (s *Service) Repo(ctx context.Context, name string) (control.Repository, error) {
	if e := gitstore.ValidateRepo(name); e != nil {
		return control.Repository{}, e
	}
	r, e := s.DB.Get(ctx, name)
	if e == nil && !visible(ctx, r) {
		return control.Repository{}, s.hidden(ctx, r)
	}
	if e == nil && !identity.IsAdmin(ctx) && !r.IsManager(identity.UserID(ctx)) {
		// Who requested a task is shown to managers and administrators only.
		r.Jobs = append([]control.Job(nil), r.Jobs...)
		for i := range r.Jobs {
			r.Jobs[i].RequestedBy = ""
		}
	}
	return projectRepository(s.markStorage(r)), e
}

// noteReadyHeads refreshes v.ReadyHeads for the branches v monitors; run it
// whenever v's heads, indexes, versions or policy change.
func noteReadyHeads(v *control.Repository) {
	monitored := map[string]bool{}
	for _, b := range monitoredBranches(*v) {
		monitored[b] = true
	}
	v.NoteReadyHeads(time.Now().UTC(), monitored)
}

// notReadyHere reports refusals that another, fully indexed commit can avoid:
// the commit's index or content is not built, or not loaded in this instance yet.
func notReadyHere(err error) bool {
	var ce *contract.Error
	if !errors.As(err, &ce) {
		return false
	}
	switch ce.Code {
	case "INDEX_NOT_READY", "SCOPE_NOT_READY", "CONTENT_NOT_READY":
		return true
	}
	return false
}

// readyFallbacks lists, newest first, the ready heads of the branch v was
// resolved from that can stand in for v, each marked Served. A request for an
// exact commit (v.Branch empty) has none.
func readyFallbacks(r control.Repository, v control.Version) []control.Version {
	if v.Branch == "" {
		return nil
	}
	out := []control.Version{}
	for _, sha := range r.ReadyHeads[v.Branch].Candidates(time.Now().UTC()) {
		rv, ok := r.Version(sha)
		if sha == v.Commit || !ok || rv.Generation == 0 {
			continue
		}
		rv.Branch = v.Branch
		rv.Served = &contract.ServedHead{Branch: v.Branch, Latest: v.Commit, Served: sha, Note: "Branch " + v.Branch + " is at " + v.Commit + ", which cannot be answered here yet (still indexing or loading); answered from its newest indexed head " + sha + "."}
		out = append(out, rv)
	}
	return out
}

// withReadyFallback runs at v, the commit the request resolved to. When that
// fails only because v is not ready in this instance and the request named a
// branch, it runs again at the branch's ready heads. The newest head always
// answers when it can. If no ready head can answer either (for example a file
// added by the newest head), the newest head's own refusal is returned, so
// callers learn to wait rather than that the content does not exist.
func withReadyFallback(r control.Repository, v control.Version, run func(control.Version) error) error {
	return withReadyFallbackIf(r, v, notReadyHere, run)
}

func withReadyFallbackIf(r control.Repository, v control.Version, retry func(error) bool, run func(control.Version) error) error {
	err := run(v)
	if err == nil || !retry(err) {
		return err
	}
	for _, fallback := range readyFallbacks(r, v) {
		e := run(fallback)
		if e == nil {
			return nil
		}
		if !notReadyHere(e) {
			break
		}
	}
	return err
}

// readyFor returns v, or for a branch request whose newest head is not ready
// for these paths, the newest ready head that is. Requests that report per-path
// failures (read-many, plugin discovery) use it to switch as a whole.
func readyFor(base control.Repository, v control.Version, check func(control.Version) error) control.Version {
	if v.Branch == "" || !notReadyHere(check(v)) {
		return v
	}
	for _, fallback := range readyFallbacks(base, v) {
		if check(fallback) == nil {
			return fallback
		}
	}
	return v
}

// unreadyGroup reports whether a path group has no complete, visible index at
// commit; its link paths (which may extend registered paths) are then unknown.
func unreadyGroup(r control.Repository, commit string) bool {
	if r.EffectiveIndexMode() != control.IndexModeMonorepo {
		return false
	}
	for _, g := range r.PathGroups {
		v, ok := r.ScopedVersion(g.Name, commit)
		if !ok || v.Generation == 0 || v.LinkUnavailable {
			return true
		}
	}
	return false
}

// contentReady checks that commit can serve these paths here: each path's
// group is indexed with a visible manifest. A path outside the registered
// paths counts as not ready while some group's link paths are still unknown.
func (s *Service) contentReady(r control.Repository, commit string, paths []string) error {
	for _, p := range paths {
		scope, err := readScope(r, commit, p)
		switch {
		case err != nil && notReadyHere(err):
			return err
		case err != nil && errorCode(err) == "PATH_NOT_REGISTERED" && unreadyGroup(r, commit):
			return contract.Fail("CONTENT_NOT_READY", "Path may be a link of a path group not indexed at this commit yet.", 409)
		case err == nil && scope.version.LinkUnavailable:
			return contract.Fail("INDEX_NOT_READY", "Snapshot link manifest is unavailable.", 409)
		}
	}
	return nil
}

func eligible(r control.Repository, revision string) (control.Version, error) {
	if r.StorageMissing {
		return control.Version{}, contract.Fail("REPOSITORY_STORAGE_MISSING", "Storage directory changed; synchronize the repository and rebuild its index. Synchronize and rebuild local files and indexes.", 409)
	}
	if !r.Enabled || r.Deleted {
		return control.Version{}, contract.Fail("REPOSITORY_DISABLED", "Repository is disabled.", 403)
	}
	if revision == "" && r.Policy.DefaultBranch {
		if r.DefaultBranch == "" {
			return control.Version{}, contract.Fail("DEFAULT_BRANCH_NOT_OBSERVED", "Synchronize the repository to discover its default branch.", 409)
		}
		revision = r.DefaultBranch
	}
	if revision == "" {
		var candidates []string
		for _, branch := range r.Policy.Branches {
			if branch == "master" || branch == "main" {
				candidates = append(candidates, branch)
			}
		}
		// A single monitored branch is the default, as for index selection.
		if len(candidates) == 0 && len(r.Policy.Branches) == 1 {
			candidates = r.Policy.Branches
		}
		if len(candidates) != 1 {
			return control.Version{}, contract.Fail("DEFAULT_BRANCH_UNDETERMINED", "Specify revision; cannot uniquely identify master/main among configured branches: "+strings.Join(r.Policy.Branches, ", ")+". Inspect availability for observed heads.", 409)
		}
		revision = candidates[0]
		if r.Heads[revision] == "" {
			return control.Version{}, contract.Fail("DEFAULT_BRANCH_NOT_OBSERVED", "Default branch "+revision+" has no synchronized head yet; inspect availability or request sync.", 409)
		}
	}
	branch := strings.TrimPrefix(revision, "refs/heads/")
	sha, observed := r.Heads[branch]
	monitored := false
	for _, name := range monitoredBranches(r) {
		monitored = monitored || branch == name
	}
	// Branch identity takes precedence over SHA shape, including a monitored
	// hexadecimal branch whose first synchronization has not completed yet.
	if observed || monitored {
		if sha == "" {
			return control.Version{}, contract.Fail("BRANCH_NOT_OBSERVED", "The monitored branch has no synchronized head; inspect availability for its observed state.", 409)
		}
		v, ok := r.Version(sha)
		if !ok {
			return v, contract.Fail("REVISION_NOT_ELIGIBLE", "The observed branch head is outside the current retention window; inspect availability without substituting another commit.", 404)
		}
		// Named a branch: operations may fall back to its ready head.
		v.Branch = branch
		return v, nil
	}
	if prepareSHA.MatchString(revision) {
		v, ok := r.Version(revision)
		if !ok {
			return v, contract.Fail("REVISION_NOT_ELIGIBLE", "This SHA is not in this repository's currently observed versions. Verify the repository and original full SHA together, then check monitored branches, synchronization and retention. Do not guess or substitute another commit.", 404)
		}
		return v, nil
	}
	// refs/heads/ explicitly names a branch, even when its short name is hex.
	if revision == branch && len(revision) < 40 && isHexRevision(revision) {
		return control.Version{}, contract.Fail("SHORT_SHA_UNSUPPORTED", "Abbreviated commit SHAs are not supported; obtain the original full 40-character lowercase SHA from trusted source metadata. Do not guess or switch branches.", 400)
	}
	if (revision == branch && isHexRevision(revision)) || gitstore.ValidateRevision(revision) != nil || (strings.HasPrefix(revision, "refs/") && revision == branch) {
		return control.Version{}, contract.Fail("INVALID_REVISION", "Use a monitored branch or a full 40-character lowercase commit SHA; resolve also accepts other branch and tag names. HEAD, revision expressions, other ref namespaces and names with unsupported characters are rejected.", 400)
	}
	return control.Version{}, contract.Fail("BRANCH_NOT_MONITORED", "The requested branch is not monitored; inspect availability for configured branches without substituting a different baseline.", 404)
}

func isHexRevision(revision string) bool {
	if revision == "" {
		return false
	}
	for _, c := range revision {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// scratchDir is the scratch directory name of a process start (owner ID).
func scratchDir(owner string) string { return strings.ReplaceAll(owner, "/", "_") }

// ownerID names this process in job leases and coordination records: the Pod
// name plus a per-start suffix on a shared root.
func ownerID(instance string) string {
	if instance == "" {
		return control.NewID()
	}
	return instance + "/" + control.NewID()[:12]
}

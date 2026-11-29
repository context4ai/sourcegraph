// Package control owns durable repository policy and preparation intent.
package control

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/gitstore"
)

type Policy struct {
	DefaultBranch bool     `json:"default_branch,omitempty" bson:"default_branch,omitempty"`
	Branches      []string `json:"branches" bson:"branches"`
	Days          int      `json:"days" bson:"days"`
	Count         int      `json:"count" bson:"count"`
}

func (p Policy) Validate() error {
	slots := len(p.Branches)
	if p.DefaultBranch {
		slots++
	}
	if slots < 1 || slots > 8 {
		return contract.Fail("INVALID_POLICY", "Choose 1..8 exact branches.", 400)
	}
	seen := map[string]bool{}
	for _, b := range p.Branches {
		if gitstore.ValidateRevision(b) != nil || strings.HasPrefix(b, "refs/") || b == "snapshot" || seen[b] {
			return contract.Fail("INVALID_POLICY", "Branches must be unique short names.", 400)
		}
		seen[b] = true
	}
	if p.Days < 0 || p.Days > 365 || p.Count < 0 || p.Count > 4096 || (p.Days == 0) == (p.Count == 0) {
		return contract.Fail("INVALID_POLICY", "Use days 1..365 or count 1..4096.", 400)
	}
	return nil
}

type Version struct {
	ObservedAt      time.Time              `json:"observed_at,omitempty" bson:"observed_at,omitempty"`
	LinkUnavailable bool                   `json:"-" bson:"-"`
	LinkFormat      int                    `json:"-" bson:"link_format,omitempty"`
	Links           *gitstore.LinkSnapshot `json:"-" bson:"-"`
	Indexed         bool                   `json:"indexed" bson:"-"`
	Commit          string                 `json:"commit" bson:"commit"`
	Time            time.Time              `json:"committer_time" bson:"committer_time"`
	Generation      uint32                 `json:"-" bson:"generation"`
	Files           int                    `json:"files" bson:"files"`
	Shards          int                    `json:"shards" bson:"shards"`
	// ContentReady is set once a path group's file contents at this commit are
	// present locally (hydrated before indexing), so it can be read without an
	// index. Records from before the field use Generation instead.
	ContentReady bool `json:"-" bson:"content_ready,omitempty"`
	// IndexedAt is when the version's index was published (zero for records
	// from before the field, and for versions without an index).
	IndexedAt time.Time `json:"-" bson:"indexed_at,omitempty"`
	// Served is set when a branch request resolved to this version instead of
	// the branch's newest head, which is not indexed yet. Never stored.
	Served *contract.ServedHead `json:"-" bson:"-"`
	// Branch is the branch a request named when it resolved to this version
	// (empty for an exact commit). Never stored.
	Branch string `json:"-" bson:"-"`
	// PreparedBy is PreparedByReader for a version an ordinary reader's
	// content preparation added: it has its own quota and retention, and the
	// mark is removed once synchronization observes the commit or a manager
	// prepares it. ReaderAt is the last reader request that prepared or
	// reused it.
	PreparedBy string    `json:"prepared_by,omitempty" bson:"prepared_by,omitempty"`
	ReaderAt   time.Time `json:"-" bson:"reader_at,omitempty"`
}

// PreparedByReader marks a version added by a reader's content preparation.
const PreparedByReader = "reader"

// IsReader reports whether v is a reader-prepared version.
func (v Version) IsReader() bool { return v.PreparedBy == PreparedByReader }

const (
	SourceManual    = "manual"
	SourceAutomatic = "automatic"
	// DefaultSyncIntervalMinutes applies to new registrations.
	DefaultSyncIntervalMinutes = 180
	// legacySyncIntervalMinutes keeps records saved before the interval was
	// stored (zero) on the interval they always had.
	legacySyncIntervalMinutes = 5
	// ManualCooldown is the least time between two manual requests that queue
	// new work on one repository. Joining queued or running work is not paced.
	ManualCooldown = 30 * time.Second
	// maxReceipts bounds idempotency receipts; the oldest is dropped first.
	maxReceipts = 256
)

// Tag limits: per repository and per tag (in characters).
const (
	MaxTags      = 20
	MaxTagLength = 32
)

var tagPattern = regexp.MustCompile(`^[\p{L}\p{N}._-]+$`)

// NormalizeTags trims, validates and de-duplicates tags (case-insensitively,
// keeping the first spelling) in their given order.
func NormalizeTags(in []string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, tag := range in {
		tag = strings.TrimSpace(tag)
		if tag == "" {
			continue
		}
		if utf8.RuneCountInString(tag) > MaxTagLength || !tagPattern.MatchString(tag) {
			return nil, contract.Fail("INVALID_TAG", fmt.Sprintf("Tags are 1-%d letters, digits, '.', '_' or '-' (no spaces or commas): %q.", MaxTagLength, tag), 400)
		}
		key := strings.ToLower(tag)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, tag)
	}
	if len(out) > MaxTags {
		return nil, contract.Fail("TOO_MANY_TAGS", fmt.Sprintf("A repository has at most %d tags.", MaxTags), 400)
	}
	return out, nil
}

func ValidateSyncInterval(minutes int) error {
	switch minutes {
	case 1, 3, 5, 10, 30, 60, 180, 360, 720, 1440:
		return nil
	default:
		return contract.Fail("INVALID_SYNC_INTERVAL", "Choose a sync interval of 1, 3, 5, 10, 30, 60, 180, 360, 720 or 1440 minutes.", 400)
	}
}

type Job struct {
	RecoveryReason    string    `json:"recovery_reason,omitempty" bson:"recovery_reason,omitempty"`
	NoChanges         bool      `json:"no_changes,omitempty" bson:"no_changes,omitempty"`
	RequestedRevision string    `json:"requested_revision,omitempty" bson:"requested_revision,omitempty"`
	Group             string    `json:"group,omitempty" bson:"group,omitempty"`
	StartedAt         time.Time `json:"started_at,omitempty,omitzero" bson:"started_at,omitempty"`
	DurationSeconds   float64   `json:"duration_seconds,omitempty" bson:"duration_seconds,omitempty"`
	// PeakMemoryBytes is the largest resident memory of the job's child
	// processes (indexer worker, Git fetch / pack), 0 when none was measured.
	PeakMemoryBytes int64 `json:"peak_memory_bytes,omitempty" bson:"peak_memory_bytes,omitempty"`
	// NotBefore delays claiming a queued job (pushes in quick succession are
	// collected into one synchronization).
	NotBefore                time.Time `json:"not_before,omitempty,omitzero" bson:"not_before,omitempty"`
	LastIndexDurationSeconds float64   `json:"last_index_duration_seconds,omitempty" bson:"last_index_duration_seconds,omitempty"`
	LastIndexedAt            time.Time `json:"last_indexed_at,omitempty,omitzero" bson:"last_indexed_at,omitempty"`
	IndexTimingNote          string    `json:"index_timing_note,omitempty" bson:"index_timing_note,omitempty"`
	Source                   string    `json:"source" bson:"source"`
	PolicyRevision           int64     `json:"policy_revision" bson:"policy_revision"`
	ID                       string    `json:"job_id" bson:"id"`
	Kind                     string    `json:"kind" bson:"kind"`
	Commit                   string    `json:"commit,omitempty" bson:"commit"`
	// ContentOnly: a prepare job that makes the commit readable (fetched,
	// path-group contents downloaded) without building its index.
	ContentOnly bool `json:"content_only,omitempty" bson:"content_only,omitempty"`
	// RequestedBy is the actor that queued manual work (a user and token ID,
	// never a token value). Origin is OriginReader for an ordinary reader's
	// content preparation.
	RequestedBy string    `json:"requested_by,omitempty" bson:"requested_by,omitempty"`
	Origin      string    `json:"origin,omitempty" bson:"origin,omitempty"`
	State       string    `json:"state" bson:"state"`
	Stage       string    `json:"stage" bson:"stage"`
	Error       string    `json:"error,omitempty" bson:"error"`
	Owner       string    `json:"-" bson:"owner"`
	Fence       int64     `json:"-" bson:"fence"`
	Attempt     int       `json:"attempt" bson:"attempt"`
	LeaseUntil  time.Time `json:"-" bson:"lease_until"`
	// TakeoverFrom names the owner of work that was still marked running when
	// this job was claimed: that writer may still be running, so the job first
	// moves the repository to a new Git directory generation.
	TakeoverFrom string    `json:"-" bson:"takeover_from,omitempty"`
	Created      time.Time `json:"created_at" bson:"created_at"`
	Updated      time.Time `json:"updated_at" bson:"updated_at"`
}
type RetiredGitDir struct {
	Epoch   int       `bson:"epoch"`
	Retired time.Time `bson:"retired_at"`
}
type Receipt struct {
	Key     string    `bson:"key"`
	Digest  string    `bson:"digest"`
	JobID   string    `bson:"job_id"`
	Expires time.Time `bson:"expires"`
}

// UpdatesPause records why updates stopped and, for renames and moves, the
// new path.
type UpdatesPause struct {
	Reason   string    `json:"reason" bson:"reason"`
	NewPath  string    `json:"new_path,omitempty" bson:"new_path,omitempty"`
	At       time.Time `json:"at" bson:"at"`
	Delivery string    `json:"delivery,omitempty" bson:"delivery,omitempty"`
}

type Audit struct {
	Actor  string    `bson:"actor"`
	Action string    `bson:"action"`
	At     time.Time `bson:"at"`
}
type DiskUsage struct {
	Bytes int64 `json:"bytes" bson:"bytes"`
	// The parts of Bytes: Git data current snapshots use, Git data waiting for
	// its retire delay (replaced packs, retired directory generations), index
	// generations of retained versions, and index generations no version
	// references (removed by the next collection round). Zero in samples taken
	// before the split was recorded.
	GitBytes          int64     `json:"git_bytes" bson:"git_bytes,omitempty"`
	GitPendingBytes   int64     `json:"git_pending_bytes" bson:"git_pending_bytes,omitempty"`
	IndexBytes        int64     `json:"index_bytes" bson:"index_bytes,omitempty"`
	IndexPendingBytes int64     `json:"index_pending_bytes" bson:"index_pending_bytes,omitempty"`
	SampledAt         time.Time `json:"sampled_at" bson:"sampled_at"`
	StorageID         string    `json:"-" bson:"storage_id"`
}

type Repository struct {
	// ManualQueuedAt is when the last manual request queued new work; it paces
	// manual preparation per repository (see ManualCooldown).
	ManualQueuedAt  time.Time `json:"-" bson:"manual_queued_at,omitempty"`
	SnapshotStorage bool      `json:"snapshot_storage" bson:"snapshot_storage,omitempty"`
	// ReadyHeads: per branch, the newest head whose index is complete (every
	// path group in monorepo mode). Branch requests that cannot be answered
	// from the newest head fall back to it.
	ReadyHeads      map[string]ReadyHead `json:"ready_heads,omitempty" bson:"ready_heads,omitempty"`
	PinnedCommits   []string             `json:"pinned_commits" bson:"pinned_commits,omitempty"`
	MaxStorageBytes int64                `json:"max_storage_bytes" bson:"max_storage_bytes,omitempty"`
	SyncChecks      map[string]SyncCheck `json:"sync_checks,omitempty" bson:"sync_checks,omitempty"`
	CodeProvider    string               `json:"code_provider,omitempty" bson:"code_provider,omitempty"`
	// CodeHost pins the HTTPS origin chosen at registration; later source changes affect new repositories only.
	CodeHost string `json:"code_host,omitempty" bson:"code_host,omitempty"`
	// UpdatesPaused stops scheduled updates. Existing indexes stay searchable;
	// a manager can resume updates.
	UpdatesPaused *UpdatesPause `json:"updates_paused,omitempty" bson:"updates_paused,omitempty"`
	CreatorID     string        `json:"created_by,omitempty" bson:"created_by,omitempty"`
	// Managers lists user IDs that may manage this repository besides site
	// administrators. Records saved before managers existed have ManagersSet
	// false and fall back to their creator; once the list is edited it is kept
	// as stored, even when empty.
	Managers                 []string              `json:"-" bson:"managers,omitempty"`
	ManagersSet              bool                  `json:"-" bson:"managers_set,omitempty"`
	LeaseRevision            int64                 `json:"-" bson:"lease_revision,omitempty"`
	DiskUsage                *DiskUsage            `json:"disk_usage,omitempty" bson:"disk_usage,omitempty"`
	DiskUsagePending         bool                  `json:"-" bson:"disk_usage_pending,omitempty"`
	PublicRead               *bool                 `json:"public_read,omitempty" bson:"public_read,omitempty"`
	DefaultBranch            string                `json:"default_branch,omitempty" bson:"default_branch,omitempty"`
	IndexMode                string                `json:"index_mode" bson:"index_mode,omitempty"`
	PathGroups               []PathGroup           `json:"path_groups,omitempty" bson:"path_groups,omitempty"`
	Scopes                   map[string]ScopeState `json:"scopes,omitempty" bson:"scopes,omitempty"`
	LastIndexedAt            time.Time             `json:"last_indexed_at,omitempty,omitzero" bson:"last_indexed_at,omitempty"`
	LastIndexDurationSeconds float64               `json:"last_index_duration_seconds,omitempty" bson:"last_index_duration_seconds,omitempty"`
	GitTimeoutMinutes        int                   `json:"git_timeout_minutes" bson:"git_timeout_minutes"`
	SyncIntervalMinutes      int                   `json:"sync_interval_minutes" bson:"sync_interval_minutes"`
	// ManualUpdates: no scheduled checks; the repository updates only when
	// someone asks. The interval is kept for when automatic updates are
	// turned back on.
	ManualUpdates bool `json:"manual_updates,omitempty" bson:"manual_updates,omitempty"`
	// Tags label the repository for people (list filters); every reader sees them.
	Tags []string `json:"tags,omitempty" bson:"tags,omitempty"`
	// IndexGenerated is false by default: minified JS/CSS and source maps are
	// left out of the text index from the next build on.
	IndexSymlinks  *bool  `json:"index_symlinks,omitempty" bson:"index_symlinks,omitempty"`
	IndexGenerated bool   `json:"index_generated" bson:"index_generated,omitempty"`
	StorageID      string `json:"-" bson:"storage_id,omitempty"`
	// GitEpoch selects the Git directory generation (gitstore.RepositoryDirAt).
	GitEpoch int `json:"-" bson:"git_epoch,omitempty"`
	// GitWriter is the instance (boot ID) doing background Git maintenance
	// outside a job; set before and cleared after. The next job of another
	// instance treats it like an unconfirmed running job and isolates Git.
	GitWriter string `json:"-" bson:"git_writer,omitempty"`
	// RetiredGitDirs are earlier generations kept for readers until removal.
	RetiredGitDirs []RetiredGitDir   `json:"-" bson:"retired_git_dirs,omitempty"`
	StorageMissing bool              `json:"storage_missing,omitempty" bson:"-"`
	ID             string            `json:"repo_id" bson:"_id"`
	Name           string            `json:"name" bson:"name"`
	Revision       int64             `json:"revision" bson:"revision"`
	PolicyRevision int64             `json:"policy_revision" bson:"policy_revision"`
	Enabled        bool              `json:"enabled" bson:"enabled"`
	Deleted        bool              `json:"deleted" bson:"deleted"`
	Policy         Policy            `json:"policy" bson:"policy"`
	Heads          map[string]string `json:"heads" bson:"heads"`
	Versions       []Version         `json:"versions" bson:"versions"`
	JobFailures    []JobFailure      `json:"job_failures,omitempty" bson:"job_failures,omitempty"`
	Jobs           []Job             `json:"jobs" bson:"jobs"`
	Receipts       []Receipt         `json:"-" bson:"receipts"`
	Audit          []Audit           `json:"-" bson:"audit"`
	Updated        time.Time         `json:"updated_at" bson:"updated_at"`
	ObservedAt     time.Time         `json:"observed_at" bson:"observed_at"`
	// ReaderRequests are when reader preparations queued new tasks within the
	// last hour (the repository's reader rate).
	ReaderRequests []time.Time `json:"-" bson:"reader_requests,omitempty"`
	// FetchFailures remembers commits a reader task could not fetch, for an hour.
	FetchFailures []FetchFailure `json:"-" bson:"fetch_failures,omitempty"`
	// PrepareAudit records preparation requests (see PrepareAudit).
	PrepareAudit []PrepareAudit `json:"-" bson:"prepare_audit,omitempty"`
	// ReaderEviction is the latest release of reader-prepared versions.
	ReaderEviction *ReaderEviction `json:"-" bson:"reader_eviction,omitempty"`
}

// MaxManagers bounds the per-repository manager list stored in one document.
const MaxManagers = 50

// EffectiveManagers returns the user IDs allowed to manage this repository in
// addition to site administrators.
func (r Repository) EffectiveManagers() []string {
	if r.ManagersSet {
		return append([]string(nil), r.Managers...)
	}
	if r.CreatorID != "" {
		return []string{r.CreatorID}
	}
	return nil
}

func (r Repository) IsManager(userID string) bool {
	if userID == "" {
		return false
	}
	for _, id := range r.EffectiveManagers() {
		if id == userID {
			return true
		}
	}
	return false
}

func ID(name string) string { h := sha256.Sum256([]byte(name)); return hex.EncodeToString(h[:]) }
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
func (r *Repository) Version(sha string) (Version, bool) {
	for _, v := range r.Versions {
		if v.Commit == sha {
			return v, true
		}
	}
	return Version{}, false
}
func (r *Repository) SyncInterval() int {
	if r.SyncIntervalMinutes == 0 {
		return legacySyncIntervalMinutes
	}
	return r.SyncIntervalMinutes
}

// Missing source predates separate workers and remains recoverable as manual.
func (j Job) EffectiveSource() string {
	if j.Source == "" {
		return SourceManual
	}
	return j.Source
}

func (r *Repository) Queue(kind, commit, key, digest, actor string, now time.Time) (Job, error) {
	return r.QueueSource(kind, commit, key, digest, actor, SourceManual, now)
}

func (r *Repository) QueueSource(kind, commit, key, digest, actor, source string, now time.Time) (Job, error) {
	return r.QueueScoped(kind, commit, "", key, digest, actor, source, now)
}

// QueueScoped queues scheduler and worker follow-up work; it is never paced.
func (r *Repository) QueueScoped(kind, commit, group, key, digest, actor, source string, now time.Time) (Job, error) {
	return r.queue(kind, commit, group, key, digest, actor, source, now, false)
}

// QueueAfterPush queues a sync for a pushed change. It joins a queued sync of
// the group but not a running one: that one may have fetched before the push,
// so a new sync runs after it.
func (r *Repository) QueueAfterPush(group, key, actor string, now time.Time) (Job, error) {
	for i := range r.Jobs {
		j := &r.Jobs[i]
		if j.Group == group && j.Kind == "sync" && j.State == "queued" {
			// A queued sync fetches after this push anyway; only automatic
			// ones wait for further pushes (manual work is never delayed).
			if j.EffectiveSource() == SourceAutomatic {
				j.NotBefore = pushDelay(j.Created, now)
			}
			return *j, nil
		}
	}
	j, err := r.queueNew("sync", "", group, key, "", actor, SourceAutomatic, now, false, false, false)
	if err != nil {
		return j, err
	}
	for i := range r.Jobs {
		if r.Jobs[i].ID == j.ID {
			r.Jobs[i].NotBefore = pushDelay(now, now)
			return r.Jobs[i], nil
		}
	}
	return j, nil
}

// PushDebounce is how long a synchronization queued by a push waits for
// further pushes; MaxPushDelay bounds the wait from the first push.
const (
	PushDebounce = 15 * time.Second
	MaxPushDelay = time.Minute
)

func pushDelay(created, now time.Time) time.Time {
	at := now.Add(PushDebounce)
	if limit := created.Add(MaxPushDelay); at.After(limit) {
		at = limit
	}
	return at
}

// QueueRequested queues work a caller asked for through the website, HTTP or
// MCP. New work is paced per repository by ManualCooldown; joining queued or
// running identical work is not.
func (r *Repository) QueueRequested(kind, commit, group, key, digest, actor string, now time.Time) (Job, error) {
	return r.queue(kind, commit, group, key, digest, actor, SourceManual, now, true)
}

func (r *Repository) queue(kind, commit, group, key, digest, actor, source string, now time.Time, paced bool) (Job, error) {
	return r.queueNew(kind, commit, group, key, digest, actor, source, now, paced, true, false)
}

// QueueContentRequested queues a content-only prepare of revision (see
// Job.ContentOnly). It joins live prepare work for the same revision, which
// makes the content readable too; a full prepare never joins a content-only
// job.
func (r *Repository) QueueContentRequested(revision, group, key, digest, actor string, now time.Time) (Job, error) {
	return r.queueNew("prepare", revision, group, key, digest, actor, SourceManual, now, true, true, true)
}

func (r *Repository) queueNew(kind, commit, group, key, digest, actor, source string, now time.Time, paced, joinRunning, contentOnly bool) (Job, error) {
	if _, ok := r.GroupPaths(group); !ok && !(kind == "prepare" && group == "") {
		return Job{}, contract.Fail("INVALID_PATH_GROUP", "Choose a registered path group.", 400)
	}
	if group != "" {
		h := sha256.Sum256([]byte(group + "\x00" + digest))
		digest = hex.EncodeToString(h[:])
	}
	if !r.Enabled || r.Deleted {
		return Job{}, contract.Fail("REPOSITORY_DISABLED", "Repository is not enabled.", 403)
	}
	r.Prune(now)
	live := r.Receipts[:0]
	for _, v := range r.Receipts {
		if now.Before(v.Expires) {
			live = append(live, v)
		}
	}
	r.Receipts = live
	for _, v := range live {
		if v.Key == key {
			if v.Digest != digest {
				return Job{}, contract.Fail("IDEMPOTENCY_CONFLICT", "Key was used for a different request.", 409)
			}
			for i := range r.Jobs {
				j := &r.Jobs[i]
				if j.ID == v.JobID {
					j.promoteQueuedManual(source, now)
					return *j, nil
				}
			}
			return Job{}, contract.Fail("JOB_HISTORY_CLEARED", "Task history was cleared; use a new idempotency key for a new operation.", 409)
		}
	}
	for i := range r.Jobs {
		j := &r.Jobs[i]
		// A manager's request never joins a reader task, which has the reader
		// limits and retention; readers may join managers' work.
		if j.Group == group && j.Kind == kind && j.Origin != OriginReader && (!j.ContentOnly || contentOnly) && ((kind == "prepare" && j.RequestedRevision == commit) || (kind != "prepare" && j.Commit == commit)) && (j.State == "queued" || (joinRunning && j.State == "running")) {
			// Joining live work never adds queue pressure or blocks other callers.
			j.promoteQueuedManual(source, now)
			if source != SourceAutomatic {
				r.addReceipt(Receipt{key, digest, j.ID, now.Add(24 * time.Hour)})
			}
			return *j, nil
		}
	}
	if len(r.Jobs) >= 256 {
		return Job{}, contract.Fail("QUEUE_FULL", "Repository operation history is at its bounded capacity.", 503)
	}
	// One manual request may queue several groups at the same instant; a later
	// request must wait out the cooldown unless it joined live work above.
	if paced && !r.ManualQueuedAt.IsZero() && !now.Equal(r.ManualQueuedAt) {
		if wait := ManualCooldown - now.Sub(r.ManualQueuedAt); wait > 0 {
			seconds := int((wait + time.Second - 1) / time.Second)
			return Job{}, contract.FailRetryAfter("RATE_LIMITED", fmt.Sprintf("This repository accepted a manual preparation less than %d seconds ago; retry after %d seconds or poll availability.", int(ManualCooldown/time.Second), seconds), 429, seconds)
		}
	}
	active := 0
	for _, j := range r.Jobs {
		if j.State == "queued" || j.State == "running" {
			active++
		}
	}
	if active >= r.MaxActiveJobs() {
		return Job{}, contract.Fail("QUEUE_FULL", "Repository preparation queue is full.", 503)
	}
	j := Job{Group: group, LastIndexDurationSeconds: r.Scope(group).LastIndexDurationSeconds, LastIndexedAt: r.Scope(group).LastIndexedAt, IndexTimingNote: IndexTimingNote(r.Scope(group)), PolicyRevision: r.PolicyRevision, Source: source, ID: NewID(), Kind: kind, Commit: commit, State: "queued", Stage: "queued", Created: now, Updated: now}
	if source != SourceAutomatic {
		j.RequestedBy = actor
	}
	if kind == "prepare" {
		j.RequestedRevision = commit
		j.Commit = ""
		j.ContentOnly = contentOnly
	}
	r.Jobs = append(r.Jobs, j)
	if paced {
		r.ManualQueuedAt = now
	}
	if source != SourceAutomatic {
		r.addReceipt(Receipt{key, digest, j.ID, now.Add(24 * time.Hour)})
	}
	r.AddAudit(actor, kind, now)
	return j, nil
}

// AddAudit records an action, keeping the latest 256.
func (r *Repository) AddAudit(actor, action string, now time.Time) {
	r.Audit = append(r.Audit, Audit{actor, action, now})
	if len(r.Audit) > 256 {
		r.Audit = r.Audit[len(r.Audit)-256:]
	}
}

// A manual request may take over queued automatic intent without creating a
// second task. Running work retains its owner, fence and executor source.
// addReceipt keeps the newest receipts. A dropped receipt only means that a very
// old key replays as a new request; it never blocks other callers.
func (r *Repository) addReceipt(v Receipt) {
	if len(r.Receipts) >= maxReceipts {
		r.Receipts = append(r.Receipts[:0], r.Receipts[len(r.Receipts)-maxReceipts+1:]...)
	}
	r.Receipts = append(r.Receipts, v)
}

func (j *Job) promoteQueuedManual(source string, now time.Time) {
	if source == SourceManual && j.State == "queued" && j.EffectiveSource() == SourceAutomatic {
		j.Source = SourceManual
		j.Updated = now
	}
}

// Existing records were public before per-repository visibility was introduced.
func (r Repository) AllowsAnonymous() bool { return r.PublicRead == nil || *r.PublicRead }

// IndexedEverywhere reports whether sha has a published index in the whole
// repository, or in every path group in monorepo mode.
func (r Repository) IndexedEverywhere(sha string) bool {
	if r.EffectiveIndexMode() != IndexModeMonorepo {
		v, ok := r.Version(sha)
		return ok && v.Generation != 0
	}
	if len(r.PathGroups) == 0 {
		return false
	}
	for _, g := range r.PathGroups {
		v, ok := r.ScopedVersion(g.Name, sha)
		if !ok || v.Generation == 0 {
			return false
		}
	}
	return true
}

// ReadyGrace is how long the previous ready head stays usable after a newer
// head became ready, while other instances still load the newer index.
const ReadyGrace = 10 * time.Minute

// ReadyHead is a branch's newest fully indexed head, and the one before it
// during ReadyGrace.
type ReadyHead struct {
	Commit        string    `json:"commit" bson:"commit"`
	Previous      string    `json:"previous,omitempty" bson:"previous,omitempty"`
	PreviousUntil time.Time `json:"previous_until,omitzero" bson:"previous_until,omitempty"`
}

// Candidates lists the ready commits usable at now, newest first.
func (h ReadyHead) Candidates(now time.Time) []string {
	out := []string{}
	if h.Commit != "" {
		out = append(out, h.Commit)
	}
	if h.Previous != "" && now.Before(h.PreviousUntil) {
		out = append(out, h.Previous)
	}
	return out
}

// ReadyCommits lists every ready commit usable at now, for retention.
func (r Repository) ReadyCommits(now time.Time) []string {
	out := []string{}
	for _, h := range r.ReadyHeads {
		out = append(out, h.Candidates(now)...)
	}
	return out
}

// BranchHeads returns each branch's newest head: the head of the most recently
// observed scope, as the repository view projects it.
func (r Repository) BranchHeads() map[string]string {
	if r.EffectiveIndexMode() != IndexModeMonorepo {
		out := map[string]string{}
		for b, sha := range r.Heads {
			out[b] = sha
		}
		return out
	}
	out, observed := map[string]string{}, map[string]time.Time{}
	for _, g := range r.PathGroups {
		scope := r.Scopes[g.Name]
		for b, sha := range scope.Heads {
			if at, ok := observed[b]; !ok || scope.ObservedAt.After(at) {
				out[b], observed[b] = sha, scope.ObservedAt
			}
		}
	}
	return out
}

// NoteReadyHeads keeps ReadyHeads current: a branch's newest head becomes
// ready once fully indexed, the head it replaces stays usable for ReadyGrace,
// and entries for branches that are no longer monitored or synchronized, or
// whose index is gone, are dropped. Callers run it whenever heads or indexes
// change.
func (r *Repository) NoteReadyHeads(now time.Time, monitored map[string]bool) {
	current := r.BranchHeads()
	for b, h := range r.ReadyHeads {
		if sha := current[b]; sha == "" || !monitored[b] {
			delete(r.ReadyHeads, b)
			continue
		}
		if h.Previous != "" && (!now.Before(h.PreviousUntil) || !r.IndexedEverywhere(h.Previous)) {
			h.Previous, h.PreviousUntil = "", time.Time{}
		}
		if h.Commit != "" && !r.IndexedEverywhere(h.Commit) {
			// Its index is gone: a previous head still usable takes its place.
			h.Commit, h.Previous, h.PreviousUntil = h.Previous, "", time.Time{}
		}
		if h.Commit == "" {
			delete(r.ReadyHeads, b)
			continue
		}
		r.ReadyHeads[b] = h
	}
	for b, sha := range current {
		if !monitored[b] || sha == "" {
			continue
		}
		h := r.ReadyHeads[b]
		if sha != h.Commit && r.IndexedEverywhere(sha) {
			if h.Commit != "" {
				h.Previous, h.PreviousUntil = h.Commit, now.Add(ReadyGrace)
			}
			h.Commit = sha
		}
		if h.Commit == "" {
			continue
		}
		if r.ReadyHeads == nil {
			r.ReadyHeads = map[string]ReadyHead{}
		}
		r.ReadyHeads[b] = h
	}
}

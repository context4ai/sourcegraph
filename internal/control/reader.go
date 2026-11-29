package control

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/identity"
)

// OriginReader marks a content preparation queued by an ordinary reader.
const OriginReader = "reader"

// Reader preparation bounds that are not settings.
const (
	// ReaderWindow is the period of the reader rates.
	ReaderWindow = time.Hour
	// ReaderBusyRetry is the Retry-After of a reader concurrency limit.
	ReaderBusyRetry = 30 * time.Second
	// ReaderProtection keeps a reader-prepared version from being replaced
	// by another reader's request for this long after its last request.
	ReaderProtection = time.Hour
	// FetchFailureTTL and maxFetchFailures bound the failed-fetch memory.
	FetchFailureTTL  = time.Hour
	maxFetchFailures = 256
	maxPrepareAudit  = 256
)

// MaxAttempts is how many times a job may be claimed: a reader task is tried
// once, other work is recovered up to three times.
func (j Job) MaxAttempts() int {
	if j.Origin == OriginReader {
		return 1
	}
	return 3
}

// FetchFailure is a commit a reader task could not fetch and its error code.
type FetchFailure struct {
	Commit string    `bson:"commit"`
	Code   string    `bson:"code"`
	At     time.Time `bson:"at"`
}

// PrepareAudit records one preparation request: who asked (actor: user and
// token ID, never a token value), for which group and commit, the mode
// ("full" or "content"), the caller's origin ("reader" or "manager") and the
// result: accepted, joined, ready, limited or rejected (Code says why).
type PrepareAudit struct {
	Actor  string    `json:"actor" bson:"actor"`
	Mode   string    `json:"mode" bson:"mode"`
	Origin string    `json:"origin" bson:"origin"`
	Group  string    `json:"group,omitempty" bson:"group,omitempty"`
	Commit string    `json:"commit,omitempty" bson:"commit,omitempty"`
	Result string    `json:"result" bson:"result"`
	Code   string    `json:"code,omitempty" bson:"code,omitempty"`
	At     time.Time `json:"at" bson:"at"`
}

// ReaderEviction describes the latest release of reader-prepared versions:
// how many, and why (quota, storage, full or expired).
type ReaderEviction struct {
	At       time.Time `json:"at" bson:"at"`
	Versions int       `json:"versions" bson:"versions"`
	Reason   string    `json:"reason" bson:"reason"`
}

// AddPrepareAudit records a preparation request, keeping the latest 256.
func (r *Repository) AddPrepareAudit(a PrepareAudit) {
	r.PrepareAudit = append(r.PrepareAudit, a)
	if len(r.PrepareAudit) > maxPrepareAudit {
		r.PrepareAudit = append([]PrepareAudit(nil), r.PrepareAudit[len(r.PrepareAudit)-maxPrepareAudit:]...)
	}
}

// NoteReaderEviction records that n reader-prepared versions were released.
func (r *Repository) NoteReaderEviction(n int, reason string, now time.Time) {
	if n > 0 {
		r.ReaderEviction = &ReaderEviction{At: now, Versions: n, Reason: reason}
	}
}

// RecordFetchFailure remembers that a reader task could not fetch sha.
func (r *Repository) RecordFetchFailure(sha, code string, now time.Time) {
	kept := r.FetchFailures[:0]
	for _, f := range r.FetchFailures {
		if f.Commit != sha && now.Sub(f.At) < FetchFailureTTL {
			kept = append(kept, f)
		}
	}
	kept = append(kept, FetchFailure{Commit: sha, Code: code, At: now})
	if len(kept) > maxFetchFailures {
		kept = kept[len(kept)-maxFetchFailures:]
	}
	r.FetchFailures = append([]FetchFailure(nil), kept...)
}

// FetchFailed returns the remembered failure of sha within FetchFailureTTL.
func (r Repository) FetchFailed(sha string, now time.Time) (FetchFailure, bool) {
	for _, f := range r.FetchFailures {
		if f.Commit == sha && now.Sub(f.At) < FetchFailureTTL {
			return f, true
		}
	}
	return FetchFailure{}, false
}

// ReaderLimits are the bounds of one reader request, from the site setting
// and the caller's state outside this repository.
type ReaderLimits struct {
	RepositoryPerHour, RepositoryActive, UserActive int
	// UserActiveElsewhere counts the user's queued and running reader tasks
	// in other repositories.
	UserActiveElsewhere int
	// UserRetryAfter is positive when the user's hourly rate is used up.
	UserRetryAfter time.Duration
	// Room refuses when the reader share of a group cannot take the commit.
	Room func() error
}

// Reader request results.
const (
	ReaderAccepted = "accepted"
	ReaderJoined   = "joined"
	ReaderReady    = "ready"
	ReaderLimited  = "limited"
	ReaderRejected = "rejected"
	// ReaderFetchFailed is a rejection by a remembered failed fetch; it uses
	// the user's hourly rate.
	ReaderFetchFailed = "fetch_failed"
)

// ReaderLimit is the refusal of a reader request over a limit; scope is
// "user" or "repository".
func ReaderLimit(scope, message string, wait time.Duration) error {
	seconds := int((wait + time.Second - 1) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	return &contract.Error{Code: "RATE_LIMITED", Message: fmt.Sprintf("%s Retry after %d seconds.", message, seconds), HTTPStatus: 429, Retryable: true, RetryAfterSeconds: seconds, Detail: map[string]string{"scope": scope}}
}

func readerDigest(group, digest string) string {
	if group == "" {
		return digest
	}
	h := sha256.Sum256([]byte(group + "\x00" + digest))
	return hex.EncodeToString(h[:])
}

// ReaderReplay finds, without changing r, the job a retried idempotency key
// names (replayed) or live prepare work of sha in group a new key would join.
func (r Repository) ReaderReplay(sha, group, key, digest string, now time.Time) (job Job, replayed, live bool, err error) {
	digest = readerDigest(group, digest)
	for _, v := range r.Receipts {
		if v.Key != key || !now.Before(v.Expires) {
			continue
		}
		if v.Digest != digest {
			return Job{}, false, false, contract.Fail("IDEMPOTENCY_CONFLICT", "Key was used for a different request.", 409)
		}
		for _, j := range r.Jobs {
			if j.ID == v.JobID {
				return j, true, false, nil
			}
		}
		return Job{}, false, false, contract.Fail("JOB_HISTORY_CLEARED", "Task history was cleared; use a new idempotency key for a new operation.", 409)
	}
	for _, j := range r.Jobs {
		if j.Kind == "prepare" && j.Group == group && j.RequestedRevision == sha && (j.State == "queued" || j.State == "running") {
			return j, false, true, nil
		}
	}
	return Job{}, false, false, nil
}

// QueueReaderContent queues an ordinary reader's content-only preparation of
// sha (a full SHA) in group. A retried idempotency key or live prepare work
// for the same commit and group is joined (ReaderJoined) without counting
// against any limit. Otherwise, in this order: the user's hourly rate, a
// failed fetch of sha within the hour (ReaderFetchFailed, its code), the
// group shares (limits.Room), the user's and the repository's concurrency,
// the repository's hourly rate and the shared queue capacity. New work never
// changes or waits for ManualQueuedAt.
func (r *Repository) QueueReaderContent(sha, group, key, digest, actor string, now time.Time, limits ReaderLimits) (Job, string, error) {
	if _, ok := r.GroupPaths(group); !ok && group != "" {
		return Job{}, ReaderRejected, contract.Fail("INVALID_PATH_GROUP", "Choose a registered path group.", 400)
	}
	if !r.Enabled || r.Deleted {
		return Job{}, ReaderRejected, contract.Fail("REPOSITORY_DISABLED", "Repository is not enabled.", 403)
	}
	r.Prune(now)
	j, replayed, live, err := r.ReaderReplay(sha, group, key, digest, now)
	if err != nil {
		return Job{}, ReaderRejected, err
	}
	digest = readerDigest(group, digest)
	if replayed {
		return j, ReaderJoined, nil
	}
	if live {
		r.addReceipt(Receipt{key, digest, j.ID, now.Add(24 * time.Hour)})
		return j, ReaderJoined, nil
	}
	if limits.UserRetryAfter > 0 {
		return Job{}, ReaderLimited, ReaderLimit("user", "You reached the hourly limit of reader preparations.", limits.UserRetryAfter)
	}
	if failure, ok := r.FetchFailed(sha, now); ok {
		return Job{}, ReaderFetchFailed, FetchFailedError(failure)
	}
	if limits.Room != nil {
		if err := limits.Room(); err != nil {
			return Job{}, ReaderRejected, err
		}
	}
	user := identity.ActorUserID(actor)
	userActive, repoActive, active := limits.UserActiveElsewhere, 0, 0
	for _, j := range r.Jobs {
		if j.State != "queued" && j.State != "running" {
			continue
		}
		active++
		if j.Origin == OriginReader {
			repoActive++
			if identity.ActorUserID(j.RequestedBy) == user {
				userActive++
			}
		}
	}
	if userActive >= limits.UserActive {
		return Job{}, ReaderLimited, ReaderLimit("user", fmt.Sprintf("You have %d reader preparations queued or running.", userActive), ReaderBusyRetry)
	}
	recent := r.ReaderRequests[:0]
	for _, at := range r.ReaderRequests {
		if now.Sub(at) < ReaderWindow {
			recent = append(recent, at)
		}
	}
	r.ReaderRequests = append([]time.Time(nil), recent...)
	if len(recent) >= limits.RepositoryPerHour {
		return Job{}, ReaderLimited, ReaderLimit("repository", "This repository reached its hourly limit of reader preparations.", recent[len(recent)-limits.RepositoryPerHour].Add(ReaderWindow).Sub(now))
	}
	if repoActive >= limits.RepositoryActive {
		return Job{}, ReaderLimited, ReaderLimit("repository", fmt.Sprintf("This repository has %d reader preparations queued or running.", repoActive), ReaderBusyRetry)
	}
	if len(r.Jobs) >= 256 {
		return Job{}, ReaderRejected, contract.Fail("QUEUE_FULL", "Repository operation history is at its bounded capacity.", 503)
	}
	if active >= r.MaxActiveJobs() {
		return Job{}, ReaderRejected, contract.Fail("QUEUE_FULL", "Repository preparation queue is full.", 503)
	}
	scope := r.Scope(group)
	j = Job{Group: group, LastIndexDurationSeconds: scope.LastIndexDurationSeconds, LastIndexedAt: scope.LastIndexedAt, IndexTimingNote: IndexTimingNote(scope), PolicyRevision: r.PolicyRevision, Source: SourceManual, ID: NewID(), Kind: "prepare", RequestedRevision: sha, ContentOnly: true, RequestedBy: actor, Origin: OriginReader, State: "queued", Stage: "queued", Created: now, Updated: now}
	r.Jobs = append(r.Jobs, j)
	r.ReaderRequests = append(r.ReaderRequests, now)
	r.addReceipt(Receipt{key, digest, j.ID, now.Add(24 * time.Hour)})
	r.AddAudit(actor, "prepare", now)
	return j, ReaderAccepted, nil
}

// FetchFailedError answers a reader request for a commit whose fetch failed
// within FetchFailureTTL, with that failure's code.
func FetchFailedError(f FetchFailure) error {
	return contract.Fail(f.Code, "Fetching this commit failed less than an hour ago ("+f.Code+"); it is not fetched again before then. Check the SHA against the code host.", 503)
}

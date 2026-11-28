package service

import (
	"context"
	"fmt"
	"time"

	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
)

type Update struct {
	PinnedCommits       *[]string            `json:"pinned_commits,omitempty"`
	MaxStorageBytes     *int64               `json:"max_storage_bytes,omitempty"`
	GitTimeoutMinutes   *int                 `json:"git_timeout_minutes,omitempty"`
	PublicRead          *bool                `json:"public_read,omitempty"`
	PathGroups          *[]control.PathGroup `json:"path_groups,omitempty"`
	SyncIntervalMinutes *int                 `json:"sync_interval_minutes,omitempty"`
	ManualUpdates       *bool                `json:"manual_updates,omitempty"`
	Tags                *[]string            `json:"tags,omitempty"`
	IndexSymlinks       *bool                `json:"index_symlinks,omitempty"`
	IndexGenerated      *bool                `json:"index_generated,omitempty"`
	Policy              control.Policy       `json:"policy"`
	Enabled             bool                 `json:"enabled"`
	Deleted             bool                 `json:"deleted"`
	Preview             string               `json:"preview"`
}

func validateUpdate(u Update) error {
	if u.MaxStorageBytes != nil && (*u.MaxStorageBytes < 1<<30 || *u.MaxStorageBytes > 10<<40) {
		return contract.Fail("INVALID_STORAGE_BUDGET", "Choose a repository budget between 1 GiB and 10 TiB.", 400)
	}
	if u.PinnedCommits != nil {
		if len(*u.PinnedCommits) > 4096 {
			return contract.Fail("PIN_LIMIT", "At most 4096 pinned snapshots are supported.", 400)
		}
		for _, sha := range *u.PinnedCommits {
			if !prepareSHA.MatchString(sha) {
				return contract.Fail("INVALID_REVISION", "Pins must be full lowercase commit SHAs.", 400)
			}
		}
	}
	if err := u.Policy.Validate(); err != nil {
		return err
	}
	if u.GitTimeoutMinutes != nil {
		if err := control.ValidateGitTimeout(*u.GitTimeoutMinutes); err != nil {
			return err
		}
	}
	if u.Tags != nil {
		if _, err := control.NormalizeTags(*u.Tags); err != nil {
			return err
		}
	}
	if u.SyncIntervalMinutes != nil {
		return control.ValidateSyncInterval(*u.SyncIntervalMinutes)
	}
	return nil
}

func preview(r control.Repository, u Update) string {
	u.Preview = ""
	return digest(struct {
		Revision       int64
		PolicyRevision int64
		Update         Update
	}{r.Revision, r.PolicyRevision, u})
}
func (s *Service) Preview(ctx context.Context, name string, u Update) (any, error) {
	if e := validateUpdate(u); e != nil {
		return nil, e
	}
	r, e := s.Repo(ctx, name)
	if e != nil {
		return nil, e
	}
	groups := r.PathGroups
	if u.PathGroups != nil {
		groups = *u.PathGroups
	}
	_, _, e = control.NormalizeIndexConfig(r.EffectiveIndexMode(), groups)
	if e != nil {
		return nil, e
	}
	interval := r.SyncInterval()
	if u.SyncIntervalMinutes != nil {
		interval = *u.SyncIntervalMinutes
	}
	return map[string]any{"sync_interval_minutes": interval, "revision": r.Revision, "preview": preview(r, u), "retained_versions": len(r.Versions), "note": "Retention applies after each successful synchronization and preparation; branch heads, pinned snapshots and snapshots of active jobs remain available. Released Git objects are reclaimed in the background."}, nil
}
func (s *Service) Update(ctx context.Context, name string, u Update, revision int64) (control.Repository, error) {
	if e := validateUpdate(u); e != nil {
		return control.Repository{}, e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, e := s.DB.Get(ctx, name)
	if e != nil {
		return r, e
	}
	if r.Deleted && (!u.Deleted || u.Enabled) {
		return r, contract.Fail("REPOSITORY_DELETED", "Finish permanent deletion before registering this repository again.", 409)
	}
	if r.Revision != revision || u.Preview != preview(r, u) {
		return r, contract.Fail("REVISION_CONFLICT", "Policy preview expired; reload and preview again.", 412)
	}
	oldPolicy := r.Policy
	groups := r.PathGroups
	if u.PathGroups != nil {
		groups = *u.PathGroups
	}
	_, groups, e = control.NormalizeIndexConfig(r.EffectiveIndexMode(), groups)
	if e != nil {
		return r, e
	}
	groupsChanged := digest(groups) != digest(r.PathGroups)
	r.PathGroups = groups
	r.Revision++
	policyChanged := digest(u.Policy) != digest(oldPolicy) || groupsChanged
	revokesWork := policyChanged || r.Enabled != u.Enabled || r.Deleted != u.Deleted
	if revokesWork {
		r.PolicyRevision++
	}
	intervalChanged := u.SyncIntervalMinutes != nil && *u.SyncIntervalMinutes != r.SyncInterval()
	if u.SyncIntervalMinutes != nil {
		r.SyncIntervalMinutes = *u.SyncIntervalMinutes
	}
	if u.GitTimeoutMinutes != nil {
		r.GitTimeoutMinutes = *u.GitTimeoutMinutes
	}
	if u.ManualUpdates != nil {
		r.ManualUpdates = *u.ManualUpdates
	}
	if u.Tags != nil {
		r.Tags, _ = control.NormalizeTags(*u.Tags)
		r.Tags = s.canonicalTags(ctx, r.Tags, r.Name)
	}
	if u.PublicRead != nil {
		value := *u.PublicRead
		r.PublicRead = &value
	}
	// Applies from the next index build; published generations stay searchable.
	if u.IndexSymlinks != nil {
		value := *u.IndexSymlinks
		r.IndexSymlinks = &value
	}
	if u.IndexGenerated != nil {
		r.IndexGenerated = *u.IndexGenerated
	}
	if u.PinnedCommits != nil {
		r.PinnedCommits = append([]string(nil), (*u.PinnedCommits)...)
	}
	if u.MaxStorageBytes != nil {
		r.MaxStorageBytes = *u.MaxStorageBytes
	}
	r.Policy = u.Policy
	// Branches no longer monitored need no fallback (and release their versions).
	noteReadyHeads(&r)
	r.Enabled = u.Enabled
	r.Deleted = u.Deleted
	r.Updated = time.Now().UTC()
	for i := range r.Jobs {
		if intervalChanged && r.Jobs[i].Kind == "sync" && r.Jobs[i].State == "queued" && r.Jobs[i].EffectiveSource() == control.SourceAutomatic {
			r.Jobs[i].State = "cancelled"
			r.Jobs[i].Error = "SYNC_INTERVAL_CHANGED"
			r.Jobs[i].Updated = r.Updated
		}
		if revokesWork && (r.Jobs[i].State == "queued" || r.Jobs[i].State == "running") {
			r.Jobs[i].State = "cancelled"
			r.Jobs[i].Updated = r.Updated
			r.Jobs[i].Error = "POLICY_CHANGED"
		}
	}
	// Path changes invalidate the indexed scope; retention changes take effect
	// at the next synchronization or preparation while already published
	// snapshots remain available.
	indexed := recordGenerations(r)
	if groupsChanged {
		r.DefaultBranch = ""
		r.ObservedAt = time.Time{}
		r.Heads = map[string]string{}
		r.ReadyHeads = nil
		r.Versions = nil
		r.Scopes = nil
		r.LastIndexedAt = time.Time{}
		r.LastIndexDurationSeconds = 0
	}
	r.Audit = append(r.Audit, control.Audit{Actor: identity.Actor(ctx), Action: "policy", At: r.Updated})
	if len(r.Audit) > 256 {
		r.Audit = r.Audit[len(r.Audit)-256:]
	}
	// Indexes the path change released are touched before the change is
	// saved, as every release does (see mutateReleasing).
	released, e := s.touchReleased(indexed, r)
	if e != nil {
		return control.Repository{}, e
	}
	if e = s.DB.Replace(ctx, r, revision); e == nil {
		s.retireGenerations(released)
	}
	return projectRepository(s.markStorage(r)), e
}

// MinUserSyncIntervalMinutes is the shortest automatic update interval a
// caller without site administration may choose; administrators may go lower.
const MinUserSyncIntervalMinutes = 30

// Warning accompanies a request that succeeded with an adjusted value.
type Warning struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// LimitSyncInterval raises an interval below MinUserSyncIntervalMinutes to it
// for callers that are not administrators, and says so. current is the
// repository's interval (0 for a new registration); keeping an existing
// shorter interval unchanged is allowed.
func LimitSyncInterval(ctx context.Context, minutes *int, current int) []Warning {
	if minutes == nil || *minutes >= MinUserSyncIntervalMinutes || identity.IsAdmin(ctx) || identity.TokenOwnerAdmin(ctx) || *minutes == current {
		return nil
	}
	requested := *minutes
	*minutes = MinUserSyncIntervalMinutes
	return []Warning{{Code: "SYNC_INTERVAL_RAISED", Message: fmt.Sprintf("Only administrators can update a repository more often than every %d minutes; the interval was set to %d minutes instead of %d.", MinUserSyncIntervalMinutes, MinUserSyncIntervalMinutes, requested)}}
}

// LimitUpdate applies LimitSyncInterval to a settings change of a registered
// repository.
func (s *Service) LimitUpdate(ctx context.Context, name string, u *Update) []Warning {
	if u.SyncIntervalMinutes == nil {
		return nil
	}
	current := 0
	if r, err := s.Repo(ctx, name); err == nil {
		current = r.SyncInterval()
	}
	return LimitSyncInterval(ctx, u.SyncIntervalMinutes, current)
}

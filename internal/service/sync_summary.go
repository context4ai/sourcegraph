package service

import (
	"context"
	"errors"
	"time"

	"github.com/context4ai/sourcegraph/internal/codecredentials"
	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
)

func notFound(err error) bool {
	var ce *contract.Error
	return errors.As(err, &ce) && ce.HTTPStatus == 404
}

// ResumeUpdates clears a pause of a repository's automatic updates.
func (s *Service) ResumeUpdates(ctx context.Context, name string) (control.Repository, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return control.Mutate(ctx, s.DB, name, func(r *control.Repository) error {
		if r.UpdatesPaused == nil {
			return contract.Fail("UPDATES_NOT_PAUSED", "Updates of this repository are not paused.", 409)
		}
		r.UpdatesPaused = nil
		r.AddAudit(identity.Actor(ctx), "resume-updates", time.Now().UTC())
		return nil
	})
}

// SyncSummary explains how a repository is kept up to date: the credentials
// tried in order (no tokens) and the effective mode.
type SyncSummary struct {
	// Mode: schedule (checks every IntervalMinutes), manual (only on request)
	// or paused.
	Mode            string       `json:"mode"`
	IntervalMinutes int          `json:"interval_minutes"`
	NextCheckAt     *time.Time   `json:"next_check_at,omitempty"`
	LastCheckAt     *time.Time   `json:"last_check_at,omitempty"`
	Credentials     []SyncSource `json:"credentials"`
	// CredentialError: no usable credential (code).
	CredentialError string `json:"credential_error,omitempty"`
}
type SyncSource struct {
	Source string `json:"source"` // pat, anonymous
	// Owner: registrant, site, or a user id (another person's credential).
	Owner string `json:"owner"`
}

func (s *Service) SyncSummary(ctx context.Context, r control.Repository) SyncSummary {
	out := SyncSummary{IntervalMinutes: r.SyncInterval(), Credentials: []SyncSource{}}
	switch {
	case r.UpdatesPaused != nil || !r.Enabled || r.Deleted:
		out.Mode = "paused"
	case r.ManualUpdates:
		out.Mode = "manual"
	default:
		out.Mode = "schedule"
	}
	out.NextCheckAt = s.nextSyncTime(r)
	for _, g := range r.WorkGroups() {
		if c, ok := r.SyncChecks[g]; ok && !c.StartedAt.IsZero() && (out.LastCheckAt == nil || c.StartedAt.After(*out.LastCheckAt)) {
			at := c.StartedAt
			out.LastCheckAt = &at
		}
	}
	if s.Credentials == nil {
		return out
	}
	candidates, err := s.Credentials.CandidatesFor(ctx, r.CreatorID, r.CodeProvider, codecredentials.Policy{})
	if err != nil {
		var ce *contract.Error
		out.CredentialError = "CREDENTIAL_UNAVAILABLE"
		if errors.As(err, &ce) {
			out.CredentialError = ce.Code
		}
		return out
	}
	for _, c := range candidates {
		source, owner := c.Describe()
		switch owner {
		case codecredentials.Global:
			owner = "site"
		case r.CreatorID:
			owner = "registrant"
		}
		out.Credentials = append(out.Credentials, SyncSource{source, owner})
	}
	return out
}

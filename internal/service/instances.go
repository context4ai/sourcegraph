package service

import (
	"context"
	"time"

	"github.com/context4ai/sourcegraph/internal/cluster"
	"github.com/context4ai/sourcegraph/internal/contract"
	"github.com/context4ai/sourcegraph/internal/control"
	"github.com/context4ai/sourcegraph/internal/identity"
	"go.mongodb.org/mongo-driver/bson"
)

func (s *Service) Instances(ctx context.Context) (any, error) {
	db, ok := s.DB.(interface {
		RecentObservations(context.Context, time.Time, int) ([]control.Observation, error)
	})
	if !ok {
		return nil, contract.Fail("OBSERVATIONS_UNAVAILABLE", "Instance observations are not configured.", 503)
	}
	now := time.Now().UTC()
	ctx, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	rows, e := db.RecentObservations(ctx, now.Add(-5*time.Minute), 101)
	if e != nil {
		return nil, contract.Fail("OBSERVATIONS_UNAVAILABLE", "Could not read instance observations within the budget.", 503)
	}
	truncated := len(rows) > 100
	if truncated {
		rows = rows[:100]
	}
	return map[string]any{"instances": rows, "truncated": truncated, "sampled_at": now, "stale_after_seconds": 180, "scope": "heartbeats within five minutes; per-process search/read/read_many and remote reads (diff_metadata/blob/blobs/scope_availability/directories) traffic, not repository ownership or routing guarantees"}, nil
}

// InstancesFor is Instances as the caller may see it. Everyone reads the
// instance list; per-repository traffic stays with administrators because it
// can name repositories the caller cannot read.
func (s *Service) InstancesFor(ctx context.Context) (any, error) {
	v, err := s.Instances(ctx)
	if err != nil || identity.IsAdmin(ctx) {
		return v, err
	}
	view := map[string]any{}
	for k, x := range v.(map[string]any) {
		view[k] = x
	}
	rows := view["instances"].([]control.Observation)
	public := make([]control.Observation, len(rows))
	for i, o := range rows {
		payload := bson.M{}
		for k, x := range o.Payload {
			if k != "repo_requests_60m" {
				payload[k] = x
			}
		}
		o.Payload = payload
		public[i] = o
	}
	view["instances"] = public
	return view, nil
}

// ClusterStatusFor is ClusterStatus as the caller may see it: members'
// internal coordination addresses are for administrators only.
func (s *Service) ClusterStatusFor(ctx context.Context) any {
	v := s.ClusterStatus()
	st, ok := v.(cluster.Status)
	if !ok || identity.IsAdmin(ctx) {
		return v
	}
	st.Members = append([]cluster.Member(nil), st.Members...)
	for i := range st.Members {
		st.Members[i].Address = ""
	}
	return st
}
